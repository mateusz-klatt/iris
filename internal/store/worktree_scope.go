package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// ambiguousWorktree is a display path no checkout has. It records that the
// observations of one repository-wide claim disagreed, so the guard cannot
// treat a missing path as the holder's current root. listed maps it back to
// unknown.
const ambiguousWorktree = "\x00"

// claimLocation is the checkout a claim records. An empty key is repository-wide:
// the display path and branch are still the checkout that was observed (ADR 037).
// ambiguousWorktree means the observations disagreed and the claim stays
// repository-wide with no checkout.
type claimLocation struct {
	key, path, branch string
}

func ambiguousLocation() claimLocation {
	return claimLocation{path: ambiguousWorktree}
}

func (t *transaction) claimScope(repo string) (string, error) {
	var scope string
	err := t.row("SELECT auto_claim_scope FROM Repository WHERE id=?", repo).Scan(&scope)
	return scope, err
}

// exemptAutoOverlap is ADR 037 decision 2. The pair is advisory only when the
// repository opted in, both claims are automatic, and both worktree keys are
// known and different. A null key stays repository-wide. Two null keys are the
// same unknown checkout, not an exemption.
func exemptAutoOverlap(scope, heldOrigin, heldKey, incomingOrigin, incomingKey string) bool {
	return scope == "worktree" && heldOrigin == "auto" && incomingOrigin == "auto" && heldKey != "" && incomingKey != "" && heldKey != incomingKey
}

// reusesOwn is whether this Execution's overlapping claim is the one a touch renews.
// Under repository, reuse stays path-wide. Under worktree, an own explicit claim is
// still reused repository-wide, and an own automatic claim only in the same worktree.
// An own automatic claim with a null key is this session's legacy row: it is renewed
// and never a conflict with the session that holds it. Another session still sees
// that null key as repository-wide.
func reusesOwn(scope, origin, heldKey, incomingKey string) bool {
	if scope != "worktree" || origin != "auto" {
		return true
	}
	if heldKey == "" {
		return true
	}
	return heldKey == incomingKey
}

// explicitSelects is whether an own row is the one an explicit grant upgrades.
// Under worktree an exact grant selects the caller's automatic row by the request
// checkout's key. Prefix grants and the repository policy keep today's selection.
func explicitSelects(scope, kind, origin, heldKey, incomingKey string) bool {
	if scope != "worktree" || kind != "exact" || origin != "auto" {
		return true
	}
	return heldKey == incomingKey
}

func (e execution) location() claimLocation {
	return claimLocation{key: e.WorktreeKey, path: canonicalDisplayPath(e.Worktree), branch: e.Branch}
}

// adoptExecutionKey resolves one checkout's key. When the observation is this
// Execution's own worktree and the Execution still has no key, it records that
// key on the Execution. A later release of this checkout uses the same key. A
// group for another checkout does not change the Execution, and a key already
// recorded stays.
func (t *transaction) adoptExecutionKey(e *execution, worktree, worktreeID string) (string, error) {
	key, err := t.ensureWorktreeKey(e.Host, worktreeID)
	if err != nil || key == "" || e.WorktreeKey != "" || !sameWorktree(worktree, e.Worktree) {
		return key, err
	}
	if _, err = t.exec("UPDATE Execution SET worktree_key=? WHERE id=? AND worktree_key IS NULL", key, e.ID); err != nil {
		return "", err
	}
	e.WorktreeKey = key
	return key, nil
}

// observeBranch records the branch a checkout has now on every live automatic claim made in it,
// whichever session holds the claim: the uncommitted changes they stand for are in that checkout
// and move with a switch, and the commit guard compares the branch (#754). An empty branch is a
// detached HEAD or a client that sent none, and makes it unknown. The checkout is named by its key
// or, with an empty key, by the host's worktree ID. One not seen before has no claim that the guard
// could let a commit pass.
//
// With neither, only path is left. It says that something ran there but not in which checkout, since
// another one may have taken the path, so it makes the branch of the claims made there unknown (#775).
// Paths are compared with either slash and without regard to ASCII case. One match too many only
// refuses. Two spellings that differ in more than that keep the recorded branch. A claim without a
// key keeps it too: the guard refuses that claim anyway, and names the branch.
func (t *transaction) observeBranch(host, key, worktreeID, path, branch string) error {
	if key == "" && worktreeID == "" {
		_, err := t.exec(`UPDATE Claim SET branch=NULL WHERE revoked_ms IS NULL AND origin='auto' AND branch IS NOT NULL AND worktree_key IS NOT NULL
			AND rtrim(replace(worktree_path,'\','/'),'/')=rtrim(replace(?,'\','/'),'/') COLLATE NOCASE
			AND execution_id IN (SELECT id FROM Execution WHERE host_id=? AND state='active')`, path, host)
		return err
	}
	_, err := t.exec(`UPDATE Claim SET branch=NULLIF(?1,'') WHERE revoked_ms IS NULL AND origin='auto' AND COALESCE(branch,'')<>?1
		AND worktree_key=COALESCE(NULLIF(?2,''),(SELECT worktree_key FROM WorktreeIdentity WHERE host_id=?3 AND worktree_id=?4))
		AND execution_id IN (SELECT id FROM Execution WHERE host_id=?3 AND state='active')`, branch, key, host, worktreeID)
	return err
}

// knownBranch is whether a recorded or reported branch is a name the guard may compare. Clients up
// to v1.0.0 report a reftable repository's fixed placeholder, whatever branch is checked out.
func knownBranch(branch string) bool { return branch != "" && branch != ".invalid" }

func advisoryOf(c claim, path, repo string) map[string]any {
	return map[string]any{"path": path, "holder": c.Holder, "worktree": c.WorktreePath, "branch": c.Branch, "repository_id": repo, "fence": c.Fence}
}

func shown(v string) string {
	if v == "" {
		return "unknown"
	}
	return v
}

// sameGuardWorktree is the same-checkout skip (ADR 037 decision 6). guard is
// whether the commit guard asks; a shell reconcile under repository does not.
// Under repository the guard compares the checkout the claim was made in, not
// the holder's session root: one session edits and commits in a second
// worktree or another repository's checkout (#570). Both keys known compare as
// keys; otherwise the claim's own display path, in one spelling but without case
// folding, on the holder's host. An
// ambiguous row was seen in several checkouts, so no commit is its own. A legacy
// row records no checkout and keeps the holder Execution's host and worktree, as
// the shell always does under repository. Under worktree
// a claim key matches the committing key. A null-key explicit claim matches
// the holder's host and its display path; the same path on another host does
// not. A legacy row with no display path keeps the Execution host and path.
// Any other null key is not this checkout, and it is not an advisory.
func sameGuardWorktree(scope string, guard bool, c claim, incomingKey, host, worktree, holderHost, holderWorktree string) bool {
	if scope != "worktree" {
		if guard && c.WorktreeKey != "" && incomingKey != "" {
			return c.WorktreeKey == incomingKey
		}
		if guard && c.WorktreePath == ambiguousWorktree {
			return false
		}
		if guard && c.WorktreePath != "" {
			// One spelling for both, as the claim stores it, but no case folding: like
			// the Execution comparison it replaces, two Windows checkouts that differ
			// only in case stay two under repository.
			return holderHost == host && canonicalDisplayPath(c.WorktreePath) == canonicalDisplayPath(worktree)
		}
		return holderHost == host && holderWorktree == worktree
	}
	if c.WorktreeKey != "" {
		return incomingKey != "" && c.WorktreeKey == incomingKey
	}
	if c.WorktreePath == ambiguousWorktree {
		return false
	}
	if c.Origin == "explicit" && c.WorktreePath != "" {
		return holderHost == host && worktreePathsEqual(c.WorktreePath, worktree)
	}
	if c.WorktreePath == "" {
		return holderHost == host && holderWorktree == worktree
	}
	return false
}

// releasesInCheckout is whether a worktree-scoped reconcile may release this
// automatic claim. A key must be this checkout's. A legacy row recorded no
// checkout and still releases with the Execution. A null key releases only when
// its display path is this checkout. An ambiguous row stays.
func releasesInCheckout(c claim, e execution) bool {
	if c.WorktreeKey != "" {
		return c.WorktreeKey == e.WorktreeKey
	}
	if c.WorktreePath == "" {
		return true
	}
	if c.WorktreePath == ambiguousWorktree {
		return false
	}
	return worktreePathsEqual(c.WorktreePath, e.Worktree)
}

// maxNamedOverlaps bounds an advisory message: the rest are counted, not described.
const maxNamedOverlaps = 20

// advisoryMessage is what a touch or a shell answer shows. Each overlap is one sentence,
// then the shared explanation once. Values are display data, not instructions.
func advisoryMessage(items []map[string]any) string {
	var b strings.Builder
	for i, a := range items[:min(len(items), maxNamedOverlaps)] {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "Iris: %s is also auto-claimed by %s in worktree %s on branch %s.", inlineShort(a["path"]), inlineShort(a["holder"]), inlineShort(shown(fmt.Sprint(a["worktree"]))), inlineShort(shown(fmt.Sprint(a["branch"]))))
	}
	if more := len(items) - maxNamedOverlaps; more > 0 {
		fmt.Fprintf(&b, " Iris: %d more overlaps are not listed here.", more)
	}
	b.WriteString(" This repository allows overlapping automatic claims across worktrees; this edit is allowed, and the overlap can meet immediately in a shared filesystem tree or surface at rebase or merge.")
	return b.String()
}

func (t *transaction) insertClaim(e execution, repo, kind, path, key, origin string, expiry sql.NullInt64, loc claimLocation) (int64, error) {
	res, err := t.exec(`INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch,expires_ms,worktree_key,worktree_path,branch) VALUES(?,?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''))`, e.ID, repo, kind, path, key, origin, t.s.epoch, expiry, loc.key, loc.path, loc.branch)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId() // modernc SQLite always provides the last inserted rowid
	return id, nil
}

// renewAuto extends an automatic claim. A legacy null key is adopted only when
// this observation is the Execution's own checkout and the row recorded no
// checkout, or the recorded path is this observation. A keyed row is not moved.
// Under repository, an observation that disagrees clears the key and records
// ambiguity, so a later opt-in cannot treat that row as one of the checkouts.
// Under worktree the same disagreement leaves the row where it was recorded.
func (t *transaction) renewAuto(fence, expiry int64, observed claimLocation, scope string, own bool) error {
	var storedKey, storedPath sql.NullString
	err := t.row("SELECT worktree_key,worktree_path FROM Claim WHERE fence=?", fence).Scan(&storedKey, &storedPath)
	if err != nil {
		return err
	}
	if storedPath.String == ambiguousWorktree {
		_, err = t.exec("UPDATE Claim SET expires_ms=? WHERE fence=?", expiry, fence)
		return err
	}
	if !provenanceAgrees(storedKey.String, storedPath.String, observed) {
		if scope == "worktree" {
			_, err = t.exec("UPDATE Claim SET expires_ms=? WHERE fence=?", expiry, fence)
			return err
		}
		_, err = t.exec("UPDATE Claim SET expires_ms=?,worktree_key=NULL,worktree_path=?,branch=NULL WHERE fence=?", expiry, ambiguousWorktree, fence)
		return err
	}
	key := ""
	legacy := storedPath.String == "" && own
	recorded := storedPath.String != "" && worktreePathsEqual(storedPath.String, observed.path)
	if scope == "worktree" && observed.key != "" && (legacy || recorded) {
		key = observed.key
	}
	path := ""
	if storedKey.String != "" || (legacy && scope == "worktree") {
		path = observed.path
	}
	// An observation of this checkout supersedes its previous branch, including
	// when HEAD is now detached or the client supplies no branch.
	updateBranch := storedKey.String != "" || recorded || path != ""
	_, err = t.exec(`UPDATE Claim SET expires_ms=?,worktree_path=COALESCE(NULLIF(?,''),worktree_path),
		branch=CASE WHEN ? THEN NULLIF(?,'') ELSE branch END,
		worktree_key=COALESCE(worktree_key,NULLIF(?,'')) WHERE fence=?`, expiry, path, updateBranch, observed.branch, key, fence)
	return err
}

// provenanceAgrees is whether observed is the checkout a claim already records.
// A legacy row records none, so the first observation does not disagree with it.
func provenanceAgrees(storedKey, storedPath string, observed claimLocation) bool {
	if storedKey != "" {
		return storedKey == observed.key
	}
	if storedPath == "" {
		return true
	}
	return worktreePathsEqual(storedPath, observed.path)
}

// revokeAutoSiblings drops this Execution's other automatic exact rows for one path.
// It matches nothing unless the repository's scope is worktree, so the default
// policy never folds siblings. The row being kept has already become explicit.
func (t *transaction) revokeAutoSiblings(execID, repo, pathKey string, keep int64) (int64, error) {
	res, err := t.exec(`UPDATE Claim SET revoked_ms=? WHERE execution_id=? AND repository_id=? AND path_key=? AND kind='exact' AND origin='auto' AND revoked_ms IS NULL AND fence<>? AND (SELECT auto_claim_scope FROM Repository WHERE id=?)='worktree'`, t.s.clock.Now().UnixMilli(), execID, repo, pathKey, keep, repo)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
