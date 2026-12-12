package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

// touchReplay rechecks cached grants without renewing them. A scoped allow must
// survive current claim policy, including after the repository opts out.
type touchReplay struct {
	scoped    bool
	stale     bool
	action    string
	conflicts []map[string]any
	repos     map[string]*replayRepository
}

type replayRepository struct {
	policy, action, scope string
	claims                []claim
}

func (t *transaction) replayPlainTouch(e execution, cached map[string]any) (map[string]any, error) {
	if cached["action"] != "allow" {
		return cached, nil
	}
	promised, recorded := cached["worktree_key"].(string)
	if !recorded {
		promised = e.WorktreeKey
	}
	replay := touchReplay{repos: make(map[string]*replayRepository)}
	for _, path := range cached["granted"].([]any) {
		if err := t.checkTouchReplay(e, e.Repo, path.(string), promised, recorded, true, &replay); err != nil {
			return nil, err
		}
	}
	for _, path := range cached["ignored"].([]any) {
		if err := t.checkTouchReplay(e, e.Repo, path.(string), promised, recorded, false, &replay); err != nil {
			return nil, err
		}
	}
	return replay.result(e, cached)
}

func (t *transaction) replayGroupedTouch(e execution, cached map[string]any) (map[string]any, error) {
	if cached["action"] != "allow" {
		return cached, nil
	}
	replay := touchReplay{repos: make(map[string]*replayRepository)}
	for _, g := range cached["granted"].([]any) {
		grant := g.(map[string]any)
		repo := grant["repository_id"].(string)
		// A merge moves an existing fence's row, including revoked rows used
		// to find rotated fences after recovery. The recorded checkout key is
		// immutable even when a later touch adopts or clears that row's key.
		if err := t.row("SELECT repository_id FROM Claim WHERE fence=? AND execution_id=?", grant["fence"], e.ID).Scan(&repo); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		// Older grouped grants made no promise about worktree identity. They
		// can still rely on a live repo-wide claim, but never on a later key.
		key, _ := grant["worktree_key"].(string)
		if err := t.checkTouchReplay(e, repo, grant["path"].(string), key, grant["claim_scope"] == "worktree", true, &replay); err != nil {
			return nil, err
		}
	}
	for _, g := range cached["ignored"].([]any) {
		path := g.(map[string]any)
		key, _ := path["worktree_key"].(string)
		if err := t.checkTouchReplay(e, path["repository_id"].(string), path["path"].(string), key, path["claim_scope"] == "worktree", false, &replay); err != nil {
			return nil, err
		}
	}
	return replay.result(e, cached)
}

// checkTouchReplay records whether the session still holds the path. For a
// scoped replay it also finds current overlaps that were previously exempt or
// took the path after the original claim was revoked.
func (t *transaction) checkTouchReplay(e execution, repo, path, promised string, formerlyScoped, needsClaim bool, replay *touchReplay) error {
	p := replay.repos[repo]
	if p == nil {
		p = &replayRepository{}
		err := t.row("SELECT case_policy,conflict_action,auto_claim_scope FROM Repository WHERE id=?", repo).Scan(&p.policy, &p.action, &p.scope)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		replay.repos[repo] = p
	}
	key := pathKey(path, p.policy)
	if needsClaim {
		var held int
		err := t.row("SELECT COUNT(*) FROM Claim WHERE execution_id=? AND repository_id=? AND (path_key=? OR (kind='prefix' AND (path_key='' OR substr(?,1,length(path_key)+1)=path_key||'/'))) AND revoked_ms IS NULL AND boot_epoch=? AND (?<>'worktree' OR origin='explicit' OR COALESCE(worktree_key,'')=?)", e.ID, repo, key, key, t.s.epoch, p.scope, promised).Scan(&held)
		if err != nil {
			return err
		}
		replay.stale = replay.stale || held == 0
	}
	if p.scope != "worktree" && !formerlyScoped {
		return nil
	}
	replay.scoped = true
	if p.claims == nil {
		var err error
		p.claims, err = t.claimRows(repo)
		if err != nil {
			return err
		}
	}
	for _, c := range p.claims {
		if !overlaps(key, "exact", c.Key, c.Kind) {
			continue
		}
		skip, _, err := t.shellClaim(e.ID, p.scope, promised, c)
		if err != nil {
			return err
		}
		if skip {
			continue
		}
		conflict, err := t.conflict(c)
		if err != nil {
			return err
		}
		conflict["path"] = path
		replay.conflicts = append(replay.conflicts, conflict)
		replay.action = stricter(replay.action, p.action)
	}
	return nil
}

func (r touchReplay) result(e execution, cached map[string]any) (map[string]any, error) {
	if !r.stale && len(r.conflicts) == 0 {
		return cached, nil
	}
	const staleMessage = "Iris: this edit's previous grant no longer covers the path. Start a new tool call to request a claim."
	if !r.scoped {
		return nil, fail("lost", "cached touch no longer owns the path; use a new tool call")
	}
	message, action := staleMessage, "deny"
	if len(r.conflicts) > 0 {
		action = r.action
		if action == "ask" && e.Client != "claude" {
			action = "deny"
		}
		message = claimConflictText(r.conflicts[0], "") + " Message them with the send tool, or ask the human to help resolve the claim."
	}
	cached["action"], cached["message"], cached["conflicts"] = action, message, r.conflicts
	cached["granted"] = []any{}
	delete(cached, "advisories")
	return cached, nil
}

// isKeyReused recognizes a collision, not a transport or storage failure.
func isKeyReused(err error) bool {
	var refusal *Error
	return errors.As(err, &refusal) && refusal.Code == "key_reused"
}

// A client can legitimately reuse a positional ID. Where the repository opted
// in, report an independently verified current conflict using the edit decision
// contract. Keep the normal retry error for a request with no such conflict,
// unless an old refusal still stands for this request. Nothing weaker than that
// refusal may then be returned.
func (t *transaction) reusedGroupedTouch(e execution, groups []ClaimGroup, stored map[string]any, reused error) (map[string]any, error) {
	replay := touchReplay{repos: make(map[string]*replayRepository)}
	places := make([]replayPlace, len(groups))
	for i, group := range groups {
		repo, key, err := t.replayCheckout(e, group)
		if err != nil {
			return nil, err
		}
		places[i] = replayPlace{repo, key}
		if repo != "" {
			if err := t.checkReusedPaths(e, repo, key, group.Paths, &replay); err != nil {
				return nil, err
			}
		}
	}
	stands, err := t.oldRefusalStands(e, stored, groups, places)
	if err != nil {
		return nil, err
	}
	var current map[string]any
	if len(replay.conflicts) > 0 {
		current, _ = replay.result(e, map[string]any{}) // it fails only without a conflict
	}
	if stands {
		refused, _ := stored["action"].(string)
		if current == nil || stricter(refused, current["action"].(string)) == refused {
			return stored, nil
		}
	}
	if current == nil {
		return nil, reused
	}
	return current, nil
}

// replayPlace is the repository and worktree key of one group's checkout. An empty repository is
// one the hub cannot name.
type replayPlace struct{ repo, key string }

// oldRefusalStands reports whether stored is a grouped refusal from before v0.1.18 and a claim it
// refused for still conflicts with a path of this request, under either claim scope. Those releases
// hashed each checkout path as the client spelled it and did not keep the spelling, so the hash
// cannot tell a respelled retry from another edit, and key_reused would let the hook allow either
// despite the claim. Once the claim is gone or no longer conflicts, key_reused is not a bypass:
// nothing is left to enforce, and the old refusal would only block an unrelated edit.
//
// v0.1.18 began folding spellings and giving every conflict with a held claim a
// claim_expires_at, null included. A conflict with a fence and without that key therefore dates
// the row. Overlaps inside one request have neither, and only newer releases store them.
func (t *transaction) oldRefusalStands(e execution, stored map[string]any, groups []ClaimGroup, places []replayPlace) (bool, error) {
	conflicts, _ := stored["conflicts"].([]any)
	if stored["action"] == "allow" {
		return false, nil
	}
	for _, item := range conflicts {
		conflict, _ := item.(map[string]any)
		fence, held := conflict["fence"]
		if _, dated := conflict["claim_expires_at"]; !held || dated {
			return false, nil
		}
		// A merge moves the claim's row, so the row and not the refusal names the repository now.
		var repo, policy string
		err := t.row("SELECT r.id,r.case_policy FROM Claim c JOIN Repository r ON r.id=c.repository_id WHERE c.fence=? AND c.revoked_ms IS NULL", fmt.Sprint(fence)).Scan(&repo, &policy)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		path, _ := conflict["path"].(string)
		for i, group := range groups {
			if (places[i].repo != "" && places[i].repo != repo) || !namesPath(group, path, policy) {
				continue
			}
			now := touchReplay{repos: make(map[string]*replayRepository)}
			if err := t.checkTouchReplay(e, repo, path, places[i].key, true, false, &now); err != nil {
				return false, err
			}
			for _, c := range now.conflicts {
				if fmt.Sprint(c["fence"]) == fmt.Sprint(fence) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// namesPath reports whether group edits the path under the repository's case policy.
func namesPath(group ClaimGroup, want, policy string) bool {
	return slices.ContainsFunc(group.Paths, func(raw string) bool {
		path, err := cleanPath(raw, "exact", false)
		return err == nil && pathKey(path, policy) == pathKey(want, policy)
	})
}

func (t *transaction) checkReusedPaths(e execution, repo, key string, paths []string, replay *touchReplay) error {
	for _, raw := range paths {
		path, err := cleanPath(raw, "exact", false)
		if err != nil {
			continue
		}
		if err := t.checkTouchReplay(e, repo, path, key, false, false, replay); err != nil {
			return err
		}
	}
	return nil
}

// replayCheckout resolves only established checkout identity. It cannot add an
// alias or repository when an idempotency key is reused for a different request.
func (t *transaction) replayCheckout(e execution, g ClaimGroup) (repo, key string, err error) {
	if g.Worktree == "" {
		return "", "", nil
	}
	r := Request{Host: e.Host, Cwd: g.Worktree, Worktree: g.Worktree, WorktreeID: g.WorktreeID, CommonDir: g.CommonDir, RemoteURL: g.RemoteURL, RootCommit: g.RootCommit}
	if g.WorktreeID != "" {
		err = t.row(`SELECT a.worktree,COALESCE(w.worktree_key,'') FROM WorktreeAlias a
			LEFT JOIN WorktreeIdentity w USING(host_id,worktree_id)
			WHERE a.host_id=? AND a.worktree_id=? AND a.remote_url=? AND a.root_commit=?`, e.Host, g.WorktreeID, g.RemoteURL, g.RootCommit).Scan(&r.Worktree, &key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", "", err
		}
	}
	if sameWorktree(r.Worktree, e.Worktree) {
		return e.Repo, key, nil
	}
	repo, _, err = t.resolveRepository(r)
	return repo, key, err
}
