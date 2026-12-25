package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// maxBatchClaims bounds the number of path entries in a single explicit batch claim call,
// counted before deduplication so oversized inputs are rejected before scanning claims.
const maxBatchClaims = 100

// ClaimSpec names one path and claim kind within a multi-path explicit claim call.
type ClaimSpec struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

type batchRepo struct {
	policy string
	scope  string
	claims []claim
}

type batchItem struct {
	repo  string
	kind  string
	path  string
	key   string
	scope string
	loc   claimLocation
	reuse *claim
}

// explicitBatch claims several paths in one all-or-nothing transaction across the Execution's
// own repository and any checkout groups (ADR 033, ADR 043). Every conflict across all requested
// paths is reported, waiters are recorded, and zero claims are granted on any conflict, error, or
// limit failure.
func (t *transaction) explicitBatch(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	if e.Outside {
		return nil, noClaims()
	}
	// A batch group names its paths with their kinds in claims. Paths, which the touch and
	// claim_files routes use, would otherwise be ignored without a word. This is checked before
	// the idempotency replay: paths are not in the fingerprint, so a retry that adds them to a
	// granted key would otherwise replay the grant and drop them silently.
	for _, g := range r.Groups {
		if len(g.Paths) > 0 {
			return nil, fail("bad_request", "a batch group names its paths in claims, not paths")
		}
	}
	if err = t.requireGroups(e, r.Groups...); err != nil {
		return nil, err
	}
	out, found, err := t.cached(e, r.Key, "claim_batch", r)
	if err != nil {
		return nil, err
	}
	if found {
		return t.replayExplicitBatch(e, out)
	}
	if r.TTLS < 0 || r.TTLS > 86400*365 {
		return nil, fail("bad_request", "ttl_s is outside the supported range")
	}
	total := len(r.Claims)
	for _, g := range r.Groups {
		if len(g.Claims) == 0 {
			return nil, fail("bad_request", "every group needs at least one claim")
		}
		total += len(g.Claims)
	}
	if total == 0 {
		return nil, fail("bad_request", "at least one claim is required")
	}
	if total > maxBatchClaims {
		return nil, fail("bad_request", fmt.Sprintf("a batch claim names at most %d paths", maxBatchClaims))
	}

	repos := map[string]*batchRepo{}
	loadRepo := func(repo string) (*batchRepo, error) {
		if br, ok := repos[repo]; ok {
			return br, nil
		}
		policy, _, err := t.policy(repo)
		if err != nil {
			return nil, err
		}
		scope, err := t.claimScope(repo)
		if err != nil {
			return nil, err
		}
		cs, err := t.claimRows(repo)
		if err != nil {
			return nil, err
		}
		br := &batchRepo{policy: policy, scope: scope, claims: cs}
		repos[repo] = br
		return br, nil
	}

	var items []batchItem
	byKey := map[string]int{}
	addItem := func(repo string, loc claimLocation, prefix, worktree string, spec ClaimSpec) error {
		if spec.Kind != "exact" && spec.Kind != "prefix" {
			return fail("bad_request", "kind must be exact or prefix")
		}
		p, err := cleanExplicitPath(spec.Path, spec.Kind, r.RepoWide)
		if err != nil {
			return err
		}
		if prefix != "" {
			rest, ok := checkoutPath(p, spec.Kind, prefix, worktree)
			if !ok {
				return fail("bad_request", "the path does not lie in its checkout")
			}
			p = rest
		} else {
			p = normalizeExplicitPath(p, spec.Kind, worktree)
		}
		br, err := loadRepo(repo)
		if err != nil {
			return err
		}
		key := pathKey(p, br.policy)
		dedupKey := repo + "\x00" + spec.Kind + "\x00" + key
		if idx, seen := byKey[dedupKey]; seen {
			if !sameProvenance(items[idx].loc, loc) {
				items[idx].loc = ambiguousLocation()
			}
			return nil
		}
		byKey[dedupKey] = len(items)
		items = append(items, batchItem{repo: repo, kind: spec.Kind, path: p, key: key, scope: br.scope, loc: loc})
		return nil
	}

	ownLoc := e.location()
	for _, spec := range r.Claims {
		if err := addItem(e.Repo, ownLoc, "", e.Worktree, spec); err != nil {
			return nil, err
		}
	}
	for _, g := range r.Groups {
		repo, shown, err := t.fileRepository(e, g)
		if err != nil {
			return nil, err
		}
		if repo == "" {
			return nil, fail("ambiguous", "the hub cannot tell which repository this checkout belongs to, so the paths were not claimed; ask the owner to repair the split with iris admin merge")
		}
		loc := claimLocation{path: shown, branch: g.Branch}
		loc.key, err = t.ensureWorktreeKey(e.Host, g.WorktreeID)
		if err != nil {
			return nil, err
		}
		if err = t.observeBranch(e.Host, loc.key, "", loc.path, loc.branch); err != nil {
			return nil, err
		}
		for _, spec := range g.Claims {
			if err := addItem(repo, loc, g.Prefix, g.Worktree, spec); err != nil {
				return nil, err
			}
		}
	}

	conflicts := []map[string]any{}
	fresh := 0
	for i := range items {
		item := &items[i]
		for _, c := range repos[item.repo].claims {
			if !overlaps(item.key, item.kind, c.Key, c.Kind) {
				continue
			}
			if c.Execution == e.ID {
				if c.Kind == item.kind && c.Key == item.key && explicitSelects(item.scope, item.kind, c.Origin, c.WorktreeKey, item.loc.key) {
					copy := c
					item.reuse = &copy
				}
				continue
			}
			family, err := t.related(e.ID, c.Execution)
			if err != nil {
				return nil, err
			}
			if !family {
				v, err := t.conflict(c)
				if err != nil {
					return nil, err
				}
				v["path"] = item.path
				v["repository_id"] = item.repo
				conflicts = append(conflicts, v)
				if err = t.wait(e, item.repo, item.key, item.kind, ""); err != nil {
					return nil, err
				}
			}
		}
		if item.reuse == nil {
			fresh++
		}
	}

	if len(conflicts) > 0 {
		place, err := t.elsewhere(e, conflicts[0])
		if err != nil {
			return nil, err
		}
		msg := claimConflictText(conflicts[0], place)
		if len(conflicts) > 1 {
			msg = fmt.Sprintf("%s (%d conflicts in total.) No paths were claimed.", msg, len(conflicts))
		} else {
			msg += " No paths were claimed."
		}
		t.refused = &Error{"conflict", msg, map[string]any{"conflicts": conflicts}}
		return nil, nil
	}

	if err = t.claimLimit(e, fresh); err != nil {
		return nil, err
	}

	expiry := sql.NullInt64{}
	if r.TTLS > 0 {
		expiry = sql.NullInt64{Int64: t.s.clock.Now().Add(time.Duration(r.TTLS) * time.Second).UnixMilli(), Valid: true}
	}

	granted := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if err = t.took(e, item.repo, item.key, ""); err != nil {
			return nil, err
		}
		var c claim
		if item.reuse != nil {
			c = *item.reuse
			c.Origin = "explicit"
			c.Expiry = expiry
			c.WorktreeKey = ""
			if _, err = t.exec("UPDATE Claim SET origin='explicit',expires_ms=?,worktree_key=NULL WHERE fence=?", expiry, c.Fence); err != nil {
				return nil, err
			}
		} else {
			loc := item.loc
			loc.key = ""
			f, err := t.insertClaim(e, item.repo, item.kind, item.path, item.key, "explicit", expiry, loc)
			if err != nil {
				return nil, err
			}
			c = claim{Fence: f, Execution: e.ID, Repo: item.repo, Kind: item.kind, Path: item.path, Origin: "explicit", Epoch: t.s.epoch, Expiry: expiry}
		}
		if item.kind == "exact" {
			n, err := t.revokeAutoSiblings(e.ID, item.repo, item.key, c.Fence)
			if err != nil {
				return nil, err
			}
			if n > 0 {
				if err = t.released(item.repo, e.ID); err != nil {
					return nil, err
				}
			}
		}
		granted = append(granted, map[string]any{
			"repository_id": item.repo,
			"kind":          item.kind,
			"path":          item.path,
			"fence":         c.Fence,
			"token":         t.fenceToken(c),
			"expires_at":    timestamp(c.Expiry),
		})
	}

	out = map[string]any{"claims": granted}
	if err = t.remember(e, r.Key, "claim_batch", r, out); err != nil {
		return nil, err
	}
	return out, nil
}

// explicitFenceLive checks that a cached explicit claim fence lies in a repository this token may
// write to (ADR 051) and reports whether the fence is still live in the current epoch. When the
// claim row is gone (for example after forget), a saved repository_id from a batch answer is still
// checked so a member receives forbidden rather than lost.
func (t *transaction) explicitFenceLive(e execution, fence any, savedRepo string) (bool, error) {
	var repo string
	var live bool
	err := t.row("SELECT repository_id, boot_epoch=? AND revoked_ms IS NULL FROM Claim WHERE fence=? AND execution_id=?", t.s.epoch, fence, e.ID).Scan(&repo, &live)
	if errors.Is(err, sql.ErrNoRows) {
		if savedRepo != "" {
			if err = t.scope.requireWrite(savedRepo); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err = t.scope.requireWrite(repo); err != nil {
		return false, err
	}
	return live, nil
}

func (t *transaction) replayExplicitBatch(e execution, out map[string]any) (map[string]any, error) {
	claims, _ := out["claims"].([]any)
	allLive := true
	for _, raw := range claims {
		item := raw.(map[string]any)
		savedRepo, _ := item["repository_id"].(string)
		live, err := t.explicitFenceLive(e, item["fence"], savedRepo)
		if err != nil {
			return nil, err
		}
		allLive = allLive && live
	}
	if !allLive {
		return nil, fail("lost", "cached claim is no longer live")
	}
	return out, nil
}
