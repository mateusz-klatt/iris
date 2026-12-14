package store

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/budget"
)

// The client's read stops at 1 MiB and a larger body becomes an error, which
// the guard then allows. The capped page, with every string at its budget,
// has to stay well under that.
func TestGuardCheckWorstCaseFitsTheClientRead(t *testing.T) {
	const clientRead = 1 << 20
	fills := map[string]string{
		"path": longGuardField('a'), "claimed_path": longGuardField('b'), "holder": longGuardField('c'),
		"branch": longGuardField('d'), "worktree": longGuardField('e'), "host": longGuardField('f'),
		"repository_id": longGuardField('g'),
	}
	conflicts := make([]map[string]any, guardConflictLimit+3)
	for i := range conflicts {
		conflicts[i] = map[string]any{
			"fence": int64(math.MaxInt64) - int64(i), "path": fills["path"], "kind": "prefix", "holder": fills["holder"],
			"origin": "explicit", "expires_at": "9999-12-31T23:59:59.999999999Z",
			"claimed_path": fills["claimed_path"], "claim_expires_at": "9999-12-31T23:59:59.999999999Z",
			"branch": fills["branch"], "worktree": fills["worktree"], "host": fills["host"],
		}
	}
	advisories := make([]map[string]any, guardAdvisoryLimit+2)
	for i := range advisories {
		advisories[i] = map[string]any{
			"path": fills["path"], "holder": fills["holder"], "worktree": fills["worktree"],
			"branch": fills["branch"], "repository_id": fills["repository_id"], "fence": int64(math.MaxInt64) - int64(i),
		}
	}
	unchecked := make([]string, guardUncheckedLimit+4)
	for i := range unchecked {
		unchecked[i] = "a:" + fills["path"]
	}
	out := finishGuard(map[string]any{
		"message": "", "conflicts": conflicts, "advisories": advisories, "unchecked_paths": unchecked,
		"case_policy": "insensitive", "claim_auto_scope": "repository",
	})
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("worst-case guard check encodes to %d bytes", len(raw))
	if len(raw) > guardResponseBudget || guardResponseBudget > clientRead/2 || len(raw) < 100<<10 {
		t.Fatalf("encoded %d bytes, budget %d, client read %d", len(raw), guardResponseBudget, clientRead)
	}
	listed := out["conflicts"].([]map[string]any)
	shown := out["advisories"].([]map[string]any)
	skipped := out["unchecked_paths"].([]string)
	if len(listed) != guardConflictLimit || out["conflict_count"] != len(conflicts) || out["conflicts_truncated"] != true ||
		len(shown) != guardAdvisoryLimit || out["advisories_truncated"] != true ||
		len(skipped) != guardUncheckedLimit || out["unchecked_count"] != len(unchecked) || out["unchecked_truncated"] != true {
		t.Fatalf("page = %d/%v conflicts, %d advisories truncated %v, %d/%v unchecked truncated %v", len(listed), out["conflict_count"], len(shown), out["advisories_truncated"], len(skipped), out["unchecked_count"], out["unchecked_truncated"])
	}
	for _, p := range skipped {
		if !strings.HasSuffix(p, "…") || budget.Encoded(p) > guardStringBudget {
			t.Fatalf("unchecked path encoded to %d bytes: %q", budget.Encoded(p), p)
		}
	}
	for _, row := range listed {
		for _, key := range []string{"path", "claimed_path", "holder", "branch", "worktree", "host"} {
			if n := budget.Encoded(row[key].(string)); n != guardStringBudget {
				t.Fatalf("%s encoded to %d bytes", key, n)
			}
		}
	}
	message := out["message"].(string)
	if strings.Contains(message, "listed in the conflicts") || !strings.Contains(message, fmt.Sprintf("and %d more", len(conflicts)-maxNamedFences)) {
		t.Fatalf("refusal counted fences as if the page were complete: %s", message)
	}
	if !strings.Contains(message, fills["path"]) || budget.Encoded(message) > guardResponseBudget {
		t.Fatalf("message dropped a field that fits, or outgrew the response (%d bytes)", budget.Encoded(message))
	}

	// A field past the budget is cut, and the ellipsis is part of the budget.
	over := map[string]any{
		"message": "", "conflicts": []map[string]any{{
			"fence": int64(1), "path": fills["path"] + "more", "kind": "exact", "holder": "codex",
			"origin": "explicit", "expires_at": "2026-12-06T00:00:00Z",
			"claimed_path": "same.go", "claim_expires_at": "2026-12-06T00:00:00Z",
			"branch": "", "worktree": "/wt", "host": "host",
		}},
		"case_policy": "sensitive", "claim_auto_scope": "repository",
	}
	cut := finishGuard(over)
	path := cut["conflicts"].([]map[string]any)[0]["path"].(string)
	if !strings.HasSuffix(path, "…") || budget.Encoded(path) > guardStringBudget || cut["conflicts_truncated"] != false || cut["conflict_count"] != 1 {
		t.Fatalf("cut path = %q (%d), count %v truncated %v", path, budget.Encoded(path), cut["conflict_count"], cut["conflicts_truncated"])
	}
}

func longGuardField(char byte) string {
	return strings.Repeat(string(char), guardStringBudget)
}

func TestTheGuardRouteCapsConflictsAndTheShellDoesNot(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	long := strings.Repeat("p", guardStringBudget+40)
	n := guardConflictLimit + 5
	paths := make([]string, n)
	for i := range paths {
		paths[i] = fmt.Sprintf("d/%04d.go", i)
	}
	paths[0] = long
	for i, p := range paths {
		call(t, s, "claim", claimRequest(holder, fmt.Sprintf("k%d", i), p, "exact"))
	}
	check := Request{
		Host: "other", Cwd: "/repo/w2", Worktree: "/repo/w2",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: paths,
	}
	out := call(t, s, "check", check)
	listed := out["conflicts"].([]map[string]any)
	if len(listed) != guardConflictLimit || out["conflict_count"] != n || out["conflicts_truncated"] != true {
		t.Fatalf("guard page = %d count %v truncated %v", len(listed), out["conflict_count"], out["conflicts_truncated"])
	}
	shortened := false
	for _, c := range listed {
		p := c["path"].(string)
		if budget.Encoded(p) > guardStringBudget {
			t.Fatalf("path encoded to %d bytes: %s", budget.Encoded(p), p)
		}
		if strings.Contains(p, "…") {
			shortened = true
		}
	}
	message := out["message"].(string)
	if !shortened || strings.Contains(message, long) || strings.Contains(message, "listed in the conflicts") ||
		!strings.Contains(message, fmt.Sprintf("and %d more", n-maxNamedFences)) {
		t.Fatalf("route did not shorten the refusal: shortened %t, %s", shortened, message)
	}
	check.Paths = []string{"free.go"}
	free := call(t, s, "check", check)
	if free["message"] != "" || free["conflict_count"] != 0 || free["conflicts_truncated"] != false {
		t.Fatalf("empty check = %v", free)
	}
	if _, ok := free["advisories_truncated"]; ok {
		t.Fatal("a check with no advisories reported a truncation")
	}

	peer, _ := session(t, s, 2)
	peer.Kind, peer.Status = "before", map[string]string{}
	call(t, s, "reconcile", peer)
	peer.Kind, peer.Status = "after", map[string]string{long: " M"}
	shell := call(t, s, "reconcile", peer)
	if _, ok := shell["conflict_count"]; ok || shell["conflicts_truncated"] != nil {
		t.Fatalf("shell reconcile carried the guard page: %v", shell)
	}
	shellConflicts := shell["conflicts"].([]map[string]any)
	if len(shellConflicts) != 1 || shellConflicts[0]["path"] != long {
		t.Fatalf("shell dropped or shortened the conflict: %v", shellConflicts)
	}
}
