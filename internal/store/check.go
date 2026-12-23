package store

import (
	"fmt"
	"strings"

	"github.com/mateusz-klatt/iris/internal/budget"
	"github.com/mateusz-klatt/iris/internal/display"
)

func (t *transaction) check(r Request) (map[string]any, error) {
	if r.Host == "" || r.Worktree == "" {
		return nil, fail("bad_request", "host and worktree are required")
	}
	if err := t.requireCheckout(r); err != nil {
		return nil, err
	}
	// A commit from another path to the same directory is from the same worktree (D6).
	if err := t.canonicalWorktree(&r); err != nil {
		return nil, err
	}
	// The guard never allocates a repository (ADR 032). One it allocated would hold no claims,
	// so its answer would read as a check that found no conflicts, and it would be one more
	// candidate for the next checkout there. A checkout it cannot place is said to be so.
	repo, ambiguous, err := t.resolveRepository(r)
	if err != nil {
		return nil, err
	}
	if ambiguous && repo == "" {
		return nil, fail("ambiguous", "the hub cannot tell which repository this checkout belongs to, so its claims were not checked; ask the owner to repair the split with iris admin merge")
	}
	if repo == "" {
		return nil, fail("not_found", "no repository on the hub is known for this checkout yet, so there are no claims to check it against")
	}
	if err = t.adoptRepository(r, repo); err != nil {
		return nil, err
	}
	// The committing checkout's key. An empty WorktreeID has none, and a missing
	// key is never an exemption (ADR 037). The same-host path comparison below is
	// unchanged; step 4's guard compares keys for that exemption.
	incoming, err := t.ensureWorktreeKey(r.Host, r.WorktreeID)
	if err != nil {
		return nil, err
	}
	// Split usable and unusable paths so one odd staged name never disables checks
	// for the remaining files. Keep returning bad_request when every supplied path
	// is unusable so older guards still warn rather than allowing silently.
	usable := make([]string, 0, len(r.Paths))
	var unchecked []string
	for _, raw := range r.Paths {
		p, err := cleanPath(raw, false)
		if err != nil {
			unchecked = append(unchecked, raw)
			continue
		}
		usable = append(usable, p)
	}
	if len(r.Paths) > 0 && len(usable) == 0 {
		return nil, fail("bad_request", "guard check has no usable paths")
	}
	out, err := t.checkPaths(repo, r.Host, r.Worktree, incoming, "", r.Branch, usable)
	if err != nil {
		return nil, err
	}
	if len(unchecked) > 0 {
		out["unchecked_paths"] = unchecked
	}
	return finishGuard(out), nil
}

// checkPaths classifies staged or shell paths. shell is the Execution a shell
// reconcile is granting for; it is empty for the commit guard. The guard skips
// the committing checkout because it cannot tell who started git. Under
// repository the shell uses that same skip, so a parent or child in another
// checkout still warns. Under worktree the shell knows its Execution and uses
// that grant's classification: a same-checkout claim held by someone else is a
// real conflict, a relative Execution is not, and the shell's own reusable
// claim is not. Only the guard supplies a branch hint.
func (t *transaction) checkPaths(repo, host, worktree, incomingKey, shell, branch string, paths []string) (map[string]any, error) {
	policy, _, err := t.policy(repo)
	if err != nil {
		return nil, err
	}
	scope, err := t.claimScope(repo)
	if err != nil {
		return nil, err
	}
	claims, err := t.claimRows(repo)
	if err != nil {
		return nil, err
	}
	conflicts := []map[string]any{}
	advisories := []map[string]any{}
	for _, p := range paths {
		key := pathKey(p, policy)
		for _, c := range claims {
			if !overlaps(key, "exact", c.Key, c.Kind) {
				continue
			}
			var ch, cw, cb string
			if err = t.row("SELECT host_id,worktree,branch FROM Execution WHERE id=?", c.Execution).Scan(&ch, &cw, &cb); err != nil {
				return nil, err
			}
			if shell == "" || scope != "worktree" {
				// Both guard policies skip the claim's own checkout before considering
				// advisories. The repository-scope shell uses the holder Execution's
				// checkout, so a parent or child in another checkout can still warn.
				if sameGuardWorktree(scope, shell == "", c, incomingKey, host, worktree, ch, cw) {
					continue
				}
				// The same-checkout skip above leaves any two known keys distinct.
				branchOverlap := scope == "repository" && shell == "" && c.Origin == "auto" &&
					c.WorktreeKey != "" && incomingKey != "" && knownBranch(branch) && knownBranch(c.Branch) && !strings.EqualFold(branch, c.Branch)
				if branchOverlap || exemptAutoOverlap(scope, c.Origin, c.WorktreeKey, "auto", incomingKey) {
					advisories = append(advisories, advisoryOf(c, p, repo))
					continue
				}
			} else {
				skip, advise, err := t.shellClaim(shell, scope, incomingKey, c)
				if err != nil {
					return nil, err
				}
				if advise {
					advisories = append(advisories, advisoryOf(c, p, repo))
				}
				if skip {
					continue
				}
			}
			conflict, err := t.conflict(c)
			if err != nil {
				return nil, err
			}
			conflict["path"] = p
			// For the guard, the checkout the claim was made in, where it recorded
			// one, so the refused person looks where the edit is, not at the
			// holder's root. The shell's warning keeps the holder's checkout.
			if shell == "" && c.WorktreePath != "" && c.WorktreePath != ambiguousWorktree {
				cb, cw = c.Branch, c.WorktreePath
			}
			conflict["branch"], conflict["worktree"], conflict["host"] = cb, cw, ch
			conflicts = append(conflicts, conflict)
		}
	}
	// case_policy lets iris doctor warn when this repository is case-sensitive while a host
	// that folds case works in it (ADR 003). advisories is omitted when empty so a check
	// with no exemption keeps today's keys. The guard and the shell each write message from
	// the bounded lists; the guard keeps it empty for an advisory-only result.
	// claim_auto_scope is what iris doctor reports. It is always present, so a missing
	// field means a hub from before ADR 037, which doctor calls unknown.
	out := map[string]any{"message": "", "conflicts": conflicts, "case_policy": policy, "claim_auto_scope": scope}
	if len(advisories) > 0 {
		out["advisories"] = advisories
	}
	return out, nil
}

// shellClaim is autoClaim's decision for one overlapping claim under worktree
// scope. skip means the grant does not treat it as a conflict. advise means the
// overlap is exempt and the shell still reports it. A relative Execution is
// skipped and not advised, matching the grant, which does not refuse a parent
// or child. Repository scope does not use this: there a different checkout
// warns, including a parent or child.
func (t *transaction) shellClaim(shell, scope, incomingKey string, c claim) (skip, advise bool, err error) {
	if c.Execution == shell {
		if reusesOwn(scope, c.Origin, c.WorktreeKey, incomingKey) {
			return true, false, nil
		}
		if exemptAutoOverlap(scope, c.Origin, c.WorktreeKey, "auto", incomingKey) {
			return true, true, nil
		}
		return false, false, nil
	}
	family, err := t.related(shell, c.Execution)
	if err != nil || family {
		return true, false, err
	}
	if exemptAutoOverlap(scope, c.Origin, c.WorktreeKey, "auto", incomingKey) {
		return true, true, nil
	}
	return false, false, nil
}

// where says which checkout holds a claim, so the person refused knows where to ask: the
// holder's branch, when it is on one, its worktree and its host. Each value is the holder's
// own and is escaped onto one line, as heldBy's are.
func where(c map[string]any) string {
	place := fmt.Sprintf("worktree %s on %s", display.Inline(fmt.Sprint(c["worktree"])), display.Inline(fmt.Sprint(c["host"])))
	if b := fmt.Sprint(c["branch"]); b != "" {
		place = "branch " + display.Inline(b) + ", " + place
	}
	return "(" + place + ")"
}

// maxNamedFences bounds a refusal: the rest are counted, not listed.
const maxNamedFences = 20

// guardConflictLimit is how many conflict entries POST /v1/guard/check and a shell
// reconcile return. guardAdvisoryLimit applies the same cap to advisories, which share that body.
// guardUncheckedLimit applies the same cap to unchecked_paths.
// guardStringBudget is the most bytes one of those entries' path, holder,
// branch, worktree, host or repository id may take inside a JSON string.
// guardResponseBudget is the most the bounded body encodes to. A client reads
// 1 MiB and fails open on anything larger, so the budget stays under half of that.
const (
	guardConflictLimit  = 100
	guardAdvisoryLimit  = 100
	guardUncheckedLimit = 100
	guardStringBudget   = 256
	guardResponseBudget = 384 << 10
)

// holderFences is each fence the named holder has among the conflicts, once, as
// a release call names it. Another holder's fence is not that session's to release.
// listed is true when every conflict is in the response, so the ones not named
// here can still be found there.
func holderFences(conflicts []map[string]any, holder any, listed bool) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, c := range conflicts {
		f := fmt.Sprintf("{\"fence\":%v}", c["fence"])
		if c["holder"] == holder && !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	if len(out) > maxNamedFences {
		rest := len(out) - maxNamedFences
		more := fmt.Sprintf("and %d more", rest)
		if listed {
			more = fmt.Sprintf("and %d more listed in the conflicts", rest)
		}
		out = append(out[:maxNamedFences], more)
	}
	return out
}

// finishGuard bounds the guard's answer, then writes the refusal from the bounded
// first conflict. Fence counts still come from the full list.
func finishGuard(out map[string]any) map[string]any {
	conflicts := out["conflicts"].([]map[string]any)
	var fences []string
	if len(conflicts) > 0 {
		fences = holderFences(conflicts, conflicts[0]["holder"], len(conflicts) <= guardConflictLimit)
	}
	boundOverlaps(out)
	if len(conflicts) > 0 {
		c := conflicts[0]
		// Checkout identity cannot establish who started git commit. Keep the refusal even
		// when the holder might be the same session working from another checkout. Every
		// fence that holder has here is named, so one refusal is enough to release them (#570).
		release := fmt.Sprintf("call the release tool with {\"fence\":%v} from that session", c["fence"])
		if len(fences) > 1 {
			release = "call the release tool from that session once for each of its fences, " + strings.Join(fences, ", ")
		}
		out["message"] = claimConflictText(c, " "+where(c)) + " The guard cannot identify the committing session. If this is your session in another worktree, " + release + ", then retry the commit. Otherwise message the holder with the send tool, or ask the human to help resolve the claim."
	}
	if unchecked, ok := out["unchecked_paths"].([]string); ok {
		boundUncheckedPaths(out, unchecked)
	}
	return out
}

// boundOverlaps caps the conflicts and advisories of a guard or shell answer and the
// strings inside the rows it keeps. A client reads 1 MiB and drops a larger answer whole,
// and with it the warning. Rows past the cap are dropped before strings are bounded.
func boundOverlaps(out map[string]any) {
	conflicts := out["conflicts"].([]map[string]any)
	out["conflict_count"] = len(conflicts)
	truncated := len(conflicts) > guardConflictLimit
	out["conflicts_truncated"] = truncated
	if truncated {
		conflicts = conflicts[:guardConflictLimit]
		out["conflicts"] = conflicts
	}
	for _, c := range conflicts {
		boundGuardFields(c, []string{"path", "claimed_path", "holder", "branch", "worktree", "host"})
	}
	if advisories, ok := out["advisories"].([]map[string]any); ok {
		out["advisory_count"] = len(advisories)
		truncated := len(advisories) > guardAdvisoryLimit
		if truncated {
			advisories = advisories[:guardAdvisoryLimit]
			out["advisories"] = advisories
		}
		for _, a := range advisories {
			boundGuardFields(a, []string{"path", "holder", "worktree", "branch", "repository_id"})
		}
		out["advisories_truncated"] = truncated
	}
}

// boundUncheckedPaths caps unusable paths reported by guard check and shell reconcile
// so long or numerous odd names stay well under the client's 1 MiB response limit.
// When empty, nothing is added so normal responses keep their existing fields.
func boundUncheckedPaths(out map[string]any, paths []string) {
	total := len(paths)
	if total == 0 {
		return
	}
	truncated := total > guardUncheckedLimit
	shown := paths
	if truncated {
		shown = paths[:guardUncheckedLimit]
	}
	listed := make([]string, len(shown))
	for i, p := range shown {
		listed[i] = boundGuardText(p)
	}
	out["unchecked_paths"] = listed
	out["unchecked_count"] = total
	out["unchecked_truncated"] = truncated
}

func boundGuardFields(row map[string]any, keys []string) {
	for _, key := range keys {
		row[key] = boundGuardText(row[key].(string))
	}
}

func boundGuardText(s string) string {
	if budget.Encoded(s) <= guardStringBudget {
		return s
	}
	const mark = "…"
	return budget.Cut(s, guardStringBudget-budget.Encoded(mark)) + mark
}
