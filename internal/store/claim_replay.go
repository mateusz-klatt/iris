package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/mateusz-klatt/iris/internal/display"
)

// Grouped touch refusals can embed the repository name in their cached
// message. Locate a renamed repository using the saved conflict and wording.
// The decision, conflict details and retry fingerprint all stay intact.
func cleanCachedGroupedRefusal(raw string, renamed map[string]repositoryRename) string {
	var result map[string]json.RawMessage
	var message string
	var conflicts []map[string]any
	if json.Unmarshal([]byte(raw), &result) != nil ||
		json.Unmarshal(result["message"], &message) != nil ||
		json.Unmarshal(result["conflicts"], &conflicts) != nil || len(conflicts) == 0 {
		return raw
	}
	conflict := conflicts[0]
	repo, _ := conflict["repository_id"].(string)
	rename, exists := renamed[repo]
	if !exists {
		return raw
	}
	// Only the words after the name are compared. Those before it name the path, which earlier
	// releases wrote in full and this one shortens.
	const marker, named = "\x00", " in repository "
	_, suffix, _ := strings.Cut(groupedConflictText(conflict, marker), marker)
	held, notes, ok := strings.Cut(message, named+display.Inline(rename.from)+suffix)
	if !ok {
		return raw
	}
	result["message"], _ = json.Marshal(held + named + display.Inline(rename.to) + suffix + notes)
	encoded, _ := json.Marshal(result)
	return string(encoded)
}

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
		return t.repeatRefusal(cached)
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

// repeatRefusal gives a saved refusal of a grouped touch again. It names holders and repositories as
// they were, so a member's token gets it only while it may write to each repository in it. An entry
// that names none could be about any of them.
func (t *transaction) repeatRefusal(cached map[string]any) (map[string]any, error) {
	for _, list := range []string{"conflicts", "ignored"} {
		entries, _ := cached[list].([]any)
		for _, entry := range entries {
			named, _ := entry.(map[string]any)
			repo, _ := named["repository_id"].(string)
			if err := t.scope.requireWrite(repo); err != nil {
				return nil, err
			}
		}
	}
	return cached, nil
}

// checkTouchReplay records whether the session still holds the path. For a
// scoped replay it also finds current overlaps that were previously exempt or
// took the path after the original claim was revoked.
func (t *transaction) checkTouchReplay(e execution, repo, path, promised string, formerlyScoped, needsClaim bool, replay *touchReplay) error {
	p := replay.repos[repo]
	if p == nil {
		// A saved answer names its repository itself, and the checkout in the repeated call can lead
		// elsewhere by now. So a member's token needs access to the one whose claims are read here.
		if err := t.scope.requireWrite(repo); err != nil {
			return err
		}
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
// contract. Keep the normal retry error for a request with no such conflict.
func (t *transaction) reusedGroupedTouch(e execution, groups []ClaimGroup, reused error) (map[string]any, error) {
	replay := touchReplay{repos: make(map[string]*replayRepository)}
	for _, group := range groups {
		repo, key, err := t.replayCheckout(e, group)
		if err != nil {
			return nil, err
		}
		if repo != "" {
			if err := t.checkReusedPaths(e, repo, key, group.Paths, &replay); err != nil {
				return nil, err
			}
		}
	}
	if len(replay.conflicts) == 0 {
		return nil, reused
	}
	return replay.result(e, map[string]any{})
}

func (t *transaction) checkReusedPaths(e execution, repo, key string, paths []string, replay *touchReplay) error {
	for _, raw := range paths {
		path, err := cleanPath(raw, false)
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
	r := g.checkout(e.Host)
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
