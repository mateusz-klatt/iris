package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/budget"
)

// shellSession is whether a shell reconcile names its session rather than an Execution. The
// scoped route takes both forms, as the plain one does.
func shellSession(operation string, r Request) bool {
	return (operation == "reconcile" || operation == "reconcile_scoped") && r.ExecutionID == "" && r.SessionID != ""
}

// shellSession registers the session as /v1/sessions does, recovery proof included (D9, #127),
// then reconciles for the Execution it gives, all in one transaction: a shell hook pays one
// round trip to the hub instead of two. r then names that Execution, so the caller records
// the hook as seen there. The answer carries the Execution and generation for the hook to
// remember as its next proof.
func (t *transaction) shellSession(r *Request) (map[string]any, error) {
	// Shell reconciliation is never an initial SessionStart and never supersedes another session on
	// the process (ADR 036, decision 1).
	reg := *r
	reg.SupersedeProcess = false
	sess, err := t.session(reg)
	if err != nil {
		return nil, err
	}
	r.ExecutionID, r.Generation = sess["execution_id"].(string), sess["generation"].(int64)
	if _, err = t.exec("UPDATE Execution SET last_seen_ms=? WHERE id=?", t.s.clock.Now().UnixMilli(), r.ExecutionID); err != nil {
		return nil, err
	}
	out, err := t.reconcile(*r)
	if err != nil {
		return nil, err
	}
	if r.SuccessionProof {
		out["session"] = sess
	} else {
		out["session"] = map[string]any{"execution_id": r.ExecutionID, "generation": r.Generation, "capabilities": legacyCapabilities()}
	}
	return out, t.event("", "", "changed", "")
}

// reconcile compares a shell snapshot with the Execution's baseline. Every successful answer
// carries the attention block. The planned shell hook change will use it to announce new
// attention as an edit hook does (ADR 017, decision 6).
func (t *transaction) reconcile(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	if e.Outside {
		// A shell reconciliation that registered its session refuses as a whole (ADR 034).
		return nil, noClaims()
	}
	out, err := t.reconcileChanges(e, r)
	if err != nil {
		return nil, err
	}
	out["attention"], err = t.attention(e)
	return out, err
}

func (t *transaction) reconcileChanges(e execution, r Request) (map[string]any, error) {
	if r.Kind != "before" && r.Kind != "after" {
		return nil, fail("bad_request", "reconciliation kind must be before or after")
	}
	if r.Kind == "before" && (r.StagedVerified || len(r.StagedChanged) > 0) {
		return nil, fail("bad_request", "staged verification applies only after a shell command")
	}
	var stagedChanged []string
	if len(r.StagedChanged) > 0 {
		stagedChanged = make([]string, 0, len(r.StagedChanged))
		for _, raw := range r.StagedChanged {
			clean, err := cleanPath(raw, false)
			if err != nil {
				return nil, err
			}
			stagedChanged = append(stagedChanged, clean)
		}
	}
	empty := map[string]any{"message": "", "conflicts": []map[string]any{}}
	// The branch is a fact about the checkout the status was taken in. It is recorded even where
	// nothing below may be attributed: in a checkout that several sessions share, or one that is
	// not this Execution's.
	branch, key := r.Branch, ""
	switch {
	case r.Worktree == "":
		// An older client names no checkout, so what it says about a branch is not known to be ours.
		branch, key = "", e.WorktreeKey
	case r.WorktreeID == "" && sameWorktree(r.Worktree, e.Worktree):
		key = e.WorktreeKey
	}
	err := t.observeBranch(e.Host, key, r.WorktreeID, r.Worktree, branch)
	if err != nil {
		return nil, err
	}
	var count int
	if err = t.row("SELECT COUNT(*) FROM Execution WHERE repository_id=? AND host_id=? AND worktree=? AND state='active'", e.Repo, e.Host, e.Worktree).Scan(&count); err != nil {
		return nil, err
	}
	if count > 1 {
		// Another live Execution shares the filesystem: attributing changes is impossible.
		for _, table := range []string{"ShellSnapshot", "ReducedShellSnapshot"} {
			if _, err = t.exec("DELETE FROM "+table+" WHERE execution_id IN (SELECT id FROM Execution WHERE repository_id=? AND host_id=? AND worktree=?)", e.Repo, e.Host, e.Worktree); err != nil {
				return nil, err
			}
		}
		return empty, nil
	}
	// A status taken in another checkout, such as a submodule or another project the session's
	// working directory moved into, says nothing about this Execution's worktree (ADR 033). It
	// neither replaces the baseline nor takes, renews or releases a claim. An older client names
	// no worktree here, and its status is taken as before.
	if foreign, err := t.foreignWorktree(e, r); err != nil || foreign {
		return empty, err
	}
	if r.Worktree != "" {
		key, err := t.adoptExecutionKey(&e, e.Worktree, r.WorktreeID)
		if err != nil {
			return nil, err
		}
		// A replaced directory no longer describes the registered checkout.
		// The default remains path-wide and accepts the same status as before.
		if key != "" && key != e.WorktreeKey {
			scope, err := t.claimScope(e.Repo)
			if err != nil || scope == "worktree" {
				return empty, err
			}
			// Keep the durable registration key. The claims observed by this
			// path-wide reconciliation still belong to the replacement checkout.
			e.WorktreeKey = key
		}
	}
	// Skip unusable status paths, such as a Unix filename with a backslash, so
	// the remaining paths can still be reconciled. Keep raw status keys in the
	// stored baseline (matching pre-upgrade snapshots) and record the usable
	// subset (empty when none are usable) so a later change to a usable file is
	// still compared and claimed.
	status := make(map[string]string, len(r.Status))
	var unchecked []string
	for raw, code := range r.Status {
		if _, err := cleanPath(raw, false); err != nil {
			unchecked = append(unchecked, raw)
			continue
		}
		status[raw] = code
	}
	sort.Strings(unchecked)
	previous, scope, found, err := t.shellBaseline(e.ID)
	if err != nil {
		return nil, err
	}
	if err = t.keepShellSnapshot(e.ID, status, r.Scope); err != nil {
		return nil, err
	}
	// A snapshot is compared only with a baseline of the same scope, its submodule paths
	// included. Any other baseline is replaced and nothing is attributed (ADR 018 decision 2).
	if r.Kind == "before" || !found || scope != scopeKey(r.Scope) {
		boundUncheckedPaths(empty, unchecked)
		return empty, nil
	}
	// Only paths still changed after the command count. One that left the status was committed,
	// stashed or restored by git in this worktree, which changes nothing in a holder's worktree,
	// so it is neither warned about nor claimed.
	changed, left := shellChanges(previous, status, r.Scope)
	if r.StagedVerified {
		changed = filterStagedUnchanged(previous, status, changed, stagedChanged)
	}
	changed = cleanStatusPaths(changed)
	left = cleanStatusPaths(left)
	out, err := t.checkPaths(e.Repo, e.Host, e.Worktree, e.WorktreeKey, e.ID, "", changed)
	if err != nil {
		return nil, err
	}
	advisories, _ := out["advisories"].([]map[string]any)
	boundOverlaps(out)
	if conflicts := out["conflicts"].([]map[string]any); len(conflicts) > 0 {
		c := conflicts[0]
		out["message"] = claimConflictText(c, " "+where(c)) + " Message them with the send tool, or work on something else. Ask the human if you need help resolving this conflict."
	}
	// An auto claim means this session has uncommitted changes at its path (D10). One whose path
	// left the status was committed, stashed or restored, so it is revoked before counting live
	// claims below, while waiter wake-up waits until after autoClaim inserts any replacement
	// claims in the same transaction. Explicit claims, and every other session's, stay.
	released, err := t.revokeLeft(e, left, unchangedPaths(status, changed))
	if err != nil {
		return nil, err
	}
	// A write a shell or Codex's js tool made is claimed for this session afterwards, as an edit
	// tool's would have been before (gap review C7). A path someone else holds stays theirs, and
	// the message above reports it.
	claimed, skipped, err := t.autoClaim(e, branch, changed)
	if err != nil {
		return nil, err
	}
	if released {
		if err = t.wakeWaiters(e.Repo); err != nil {
			return nil, err
		}
	}
	boundClaimed(out, claimed)
	if skipped > 0 {
		// One command can change more paths than reconcile's headroom allows. The warning about other
		// sessions' paths still matters most, so the rest are left unclaimed and that is said.
		out["skipped"] = skipped
		out["skip_reason"] = skipReasonClaimReserve
		note := fmt.Sprintf("Iris claimed %d changed paths for this session and left %d unclaimed, keeping %d of %d live-claim slots reserved for edits.", len(claimed), skipped, reconcileReserve, maxClaims)
		out["message"] = strings.TrimSpace(out["message"].(string) + " " + note)
	}
	if len(advisories) > 0 {
		out["message"] = strings.TrimSpace(out["message"].(string) + " " + advisoryMessage(advisories))
	}
	if text, _ := out["message"].(string); text != "" {
		out["message"] = "Shell edit detected. " + text + " Iris detects these changes and cannot undo them."
	}
	boundUncheckedPaths(out, unchecked)
	return out, nil
}

// claimedListBudget is the most the claimed paths of a shell answer encode to. It leaves room
// under the client's 1 MiB for the overlaps, the message and a registration's lists.
const claimedListBudget = 64 << 10

// boundClaimed lists the first claimed paths that fit and counts the rest. Every claim stands
// whether or not its path is listed.
func boundClaimed(out map[string]any, paths []string) {
	used := 0
	for i, p := range paths {
		used += budget.Encoded(p) + len(`"",`)
		if used > claimedListBudget {
			out["claimed"], out["claimed_omitted"] = paths[:i], len(paths)-i
			return
		}
	}
	out["claimed"] = paths
}

// cleanStatusPaths cleans validated status keys only where they are compared,
// claimed or released, deduplicating spellings such as "dir/" and "dir".
func cleanStatusPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, raw := range paths {
		p := path.Clean(raw)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// unchangedPaths are the cleaned paths of status that are not among changed.
func unchangedPaths(status map[string]string, changed []string) []string {
	skip := make(map[string]bool, len(changed))
	for _, p := range changed {
		skip[p] = true
	}
	out := []string{}
	for raw := range status {
		if p := path.Clean(raw); !skip[p] {
			out = append(out, p)
		}
	}
	return out
}

// shellBaseline is what an Execution's next snapshot is compared with: a full one from
// ShellSnapshot, whose scope key is empty, or a reduced one with its scope key. Writing one kind
// deletes the other, and a start clears the reduced kind, so an Execution has at most one.
func (t *transaction) shellBaseline(id string) (map[string]string, string, bool, error) {
	var raw, scope string
	err := t.row("SELECT status_json,'' FROM ShellSnapshot WHERE execution_id=? UNION ALL SELECT status_json,scope_json FROM ReducedShellSnapshot WHERE execution_id=?", id, id).Scan(&raw, &scope)
	if err == sql.ErrNoRows {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	previous := map[string]string{}
	if err = json.Unmarshal([]byte(raw), &previous); err != nil {
		return nil, "", false, err
	}
	return previous, scope, true, nil
}

// keepShellSnapshot makes a snapshot the Execution's baseline. A full one goes to ShellSnapshot,
// which an older hub reads too; a reduced one goes to ReducedShellSnapshot, which an older hub
// never reads. Each call deletes the other kind's row in the same transaction and keeps a row
// whose serialized status and scope already match.
func (t *transaction) keepShellSnapshot(id string, status map[string]string, scope *ShellScope) error {
	encoded, _ := json.Marshal(status) // a map of strings is always JSON encodable
	drop := "ReducedShellSnapshot"
	keep := `INSERT INTO ShellSnapshot VALUES(?,?)
ON CONFLICT(execution_id) DO UPDATE SET status_json=excluded.status_json
WHERE ShellSnapshot.status_json IS NOT excluded.status_json`
	args := []any{id, string(encoded)}
	if scope != nil {
		drop = "ShellSnapshot"
		keep = `INSERT INTO ReducedShellSnapshot VALUES(?,?,?)
ON CONFLICT(execution_id) DO UPDATE SET status_json=excluded.status_json,scope_json=excluded.scope_json
WHERE ReducedShellSnapshot.status_json IS NOT excluded.status_json
   OR ReducedShellSnapshot.scope_json IS NOT excluded.scope_json`
		args = append(args, scopeKey(scope))
	}
	if _, err := t.exec("DELETE FROM "+drop+" WHERE execution_id=?", id); err != nil {
		return err
	}
	_, err := t.exec(keep, args...)
	return err
}

const (
	// maxClaims is claimLimit's hard cap on the live claims of one Execution.
	maxClaims = 500
	// reconcileReserve keeps 100 live-claim slots (20% of maxClaims) free for pre-edit touches
	// and explicit claims after a bulk shell step hits the reconcile ceiling, preventing
	// post-shell single-file edits (as in #439, where 30 edits failed open) from hitting
	// claim_limit while still auto-claiming up to 400 changed paths per Execution.
	reconcileReserve = 100
	// reconcileMaxClaims is the ceiling at which post-shell autoClaim stops adding new claims.
	reconcileMaxClaims = maxClaims - reconcileReserve
	// skipReasonClaimReserve is the allowlisted reason reported when reconcile hits the reserve.
	skipReasonClaimReserve = "claim_reserve"
)

// revokeLeft revokes e's own auto claims on paths that left its status without waking waiters
// yet; callers call t.wakeWaiters after autoClaim inserts any replacement claims. Both ends of a
// staged rename stay in the status, so neither is revoked before the rename is committed. Under the
// folded policy a claim covers every spelling of a name, so it stays while another spelling is among
// unchanged, which autoClaim does not claim again. Two spellings that one command changed have a
// claim each, and both stay until neither spelling is in the status.
func (t *transaction) revokeLeft(e execution, paths, unchanged []string) (bool, error) {
	if len(paths) == 0 {
		return false, nil
	}
	policy, _, err := t.policy(e.Repo)
	if err != nil {
		return false, err
	}
	scope, err := t.claimScope(e.Repo)
	if err != nil {
		return false, err
	}
	cs, err := t.claimRows(e.Repo)
	if err != nil {
		return false, err
	}
	covered := make(map[string]bool, len(unchanged))
	for _, p := range unchanged {
		covered[pathKey(p, policy)] = true
	}
	now := t.s.clock.Now().UnixMilli()
	released := false
	for _, p := range paths {
		key := pathKey(p, policy)
		if covered[key] {
			continue
		}
		for _, c := range cs {
			if c.Execution != e.ID || c.Origin != "auto" || c.Kind != "exact" || c.Key != key {
				continue
			}
			if scope == "worktree" && !releasesInCheckout(c, e) {
				continue
			}
			if _, err = t.exec("UPDATE Claim SET revoked_ms=? WHERE fence=? AND revoked_ms IS NULL", now, c.Fence); err != nil {
				return false, err
			}
			released = true
		}
	}
	return released, nil
}

// autoClaim gives e an automatic claim on each path no other Execution holds, as touch does,
// and renews e's own automatic claims, up to the claim limit. It returns the paths e now holds
// and how many it could not claim. branch is the one read with the status: the Execution's own is
// where its session started, which says nothing about the checkout now (#754).
func (t *transaction) autoClaim(e execution, branch string, paths []string) ([]string, int, error) {
	policy, _, err := t.policy(e.Repo)
	if err != nil {
		return nil, 0, err
	}
	scope, err := t.claimScope(e.Repo)
	if err != nil {
		return nil, 0, err
	}
	loc := e.location()
	loc.branch = branch
	cs, err := t.claimRows(e.Repo)
	if err != nil {
		return nil, 0, err
	}
	expiry := t.s.clock.Now().Add(10 * time.Minute).UnixMilli()
	claimed := []string{}
	var fresh []string
	for _, p := range paths {
		key := pathKey(p, policy)
		if defaultIgnored(key) {
			continue
		}
		held, mine := false, false
		var renew []int64
		for _, c := range cs {
			if !overlaps(key, "exact", c.Key, c.Kind) {
				continue
			}
			if c.Execution == e.ID {
				if reusesOwn(scope, c.Origin, c.WorktreeKey, loc.key) {
					mine = true
					if c.Origin == "auto" {
						renew = append(renew, c.Fence)
					}
					continue
				}
				if exemptAutoOverlap(scope, c.Origin, c.WorktreeKey, "auto", loc.key) {
					continue
				}
				held = true
				continue
			}
			family, err := t.related(e.ID, c.Execution)
			if err != nil {
				return nil, 0, err
			}
			if family || exemptAutoOverlap(scope, c.Origin, c.WorktreeKey, "auto", loc.key) {
				continue
			}
			held = true
		}
		switch {
		case held:
			// Another session holds the path too, as after a switch from worktree to repository
			// scope. Neither claim is extended, as a refused touch extends neither.
		case mine:
			for _, fence := range renew {
				if err = t.renewAuto(fence, expiry, loc, scope, true); err != nil {
					return nil, 0, err
				}
			}
			claimed = append(claimed, p)
		default:
			fresh = append(fresh, p)
		}
	}
	var live int
	if err = t.row("SELECT COUNT(*) FROM Claim WHERE execution_id=? AND revoked_ms IS NULL", e.ID).Scan(&live); err != nil {
		return nil, 0, err
	}
	skipped := 0
	if room := max(reconcileMaxClaims-live, 0); len(fresh) > room {
		skipped = len(fresh) - room
		fresh = fresh[:room]
	}
	for _, p := range fresh {
		if _, err = t.insertClaim(e, e.Repo, "exact", p, pathKey(p, policy), "auto", sql.NullInt64{Int64: expiry, Valid: true}, loc); err != nil {
			return nil, 0, err
		}
		claimed = append(claimed, p)
	}
	for _, p := range claimed {
		if err = t.took(e, e.Repo, pathKey(p, policy), loc.key); err != nil {
			return nil, 0, err
		}
	}
	sort.Strings(claimed)
	return claimed, skipped, nil
}

// foreignWorktree is whether r's status came from a checkout other than e's worktree. Another
// path to e's directory, which the host first named by the same worktree id for the same
// repository, is e's worktree (D6). It only reads, so a request that leaves out the remote or
// the root cannot rewrite what the host's registrations recorded.
func (t *transaction) foreignWorktree(e execution, r Request) (bool, error) {
	if r.Worktree == "" {
		return false, nil
	}
	worktree := r.Worktree
	if r.WorktreeID != "" {
		var first, remote, root string
		err := t.row("SELECT worktree,remote_url,root_commit FROM WorktreeAlias WHERE host_id=? AND worktree_id=?", e.Host, r.WorktreeID).Scan(&first, &remote, &root)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if err == nil && remote == r.RemoteURL && root == r.RootCommit {
			worktree = first
		}
	}
	return !sameWorktree(worktree, e.Worktree), nil
}
