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
		len(shown) != guardAdvisoryLimit || out["advisory_count"] != len(advisories) || out["advisories_truncated"] != true ||
		len(skipped) != guardUncheckedLimit || out["unchecked_count"] != len(unchecked) || out["unchecked_truncated"] != true {
		t.Fatalf("page = %d/%v conflicts, %d/%v advisories truncated %v, %d/%v unchecked truncated %v", len(listed), out["conflict_count"], len(shown), out["advisory_count"], out["advisories_truncated"], len(skipped), out["unchecked_count"], out["unchecked_truncated"])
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

// A name near the request limit must not push the holder out of a message cut to a limit.
func TestConflictTextNamesTheHolderOfAHugePath(t *testing.T) {
	huge := strings.Repeat("p", 60<<10)
	row := map[string]any{"path": huge, "claimed_path": huge + "/", "holder": "codex-host", "origin": "auto", "claim_expires_at": nil, "fence": 1}
	text := claimConflictText(row, "")
	if !strings.Contains(text, "… is held by codex-host as ppp") || len(text) > 1024 {
		t.Fatalf("%d bytes: %.600s", len(text), text)
	}
	if planned := plannedConflictText(row, ""); !strings.Contains(planned, "… and ppp") || len(planned) > 1024 {
		t.Fatalf("%d bytes: %.600s", len(planned), planned)
	}
}

func TestAdvisoryMessageCountsTheOverlapsItDoesNotDescribe(t *testing.T) {
	rows := make([]map[string]any, maxNamedOverlaps+3)
	for i := range rows {
		rows[i] = map[string]any{"path": fmt.Sprintf("%d.go", i), "holder": "codex-host", "worktree": longGuardField('w') + "more", "branch": "main"}
	}
	text := advisoryMessage(rows)
	if strings.Count(text, "is also auto-claimed by") != maxNamedOverlaps || !strings.Contains(text, " Iris: 3 more overlaps are not listed here. This repository allows") || strings.Contains(text, "more on") {
		t.Fatal(text)
	}
	if text = advisoryMessage(rows[:maxNamedOverlaps]); strings.Contains(text, "not listed here") {
		t.Fatal(text)
	}
}

func TestShellAnswerCountsTheClaimedPathsItDoesNotList(t *testing.T) {
	paths := make([]string, 100)
	for i := range paths {
		paths[i] = fmt.Sprintf("%03d%s", i, strings.Repeat("<", 1000))
	}
	out := map[string]any{}
	boundClaimed(out, paths)
	listed := out["claimed"].([]string)
	raw, _ := json.Marshal(listed)
	if len(listed) == 0 || len(raw) > claimedListBudget || len(listed)+out["claimed_omitted"].(int) != len(paths) {
		t.Fatalf("listed %d in %d bytes, counted %v more", len(listed), len(raw), out["claimed_omitted"])
	}
	out = map[string]any{}
	boundClaimed(out, paths[:2])
	if _, counted := out["claimed_omitted"]; counted || len(out["claimed"].([]string)) != 2 {
		t.Fatalf("a list that fits changed: %v", out)
	}
}

// The limits apply to what the route answers, never to what it claims.
func TestShellRouteBoundsALongListOfExemptPaths(t *testing.T) {
	s, _, _ := testStore(t)
	holder, ho := scopeSession(t, s, "", "holder", "/repo/wt1", "dev:1", "main")
	repo := ho["repository_id"].(string)
	setScope(t, s, repo, "worktree")
	shell, _ := scopeSession(t, s, "", "shell", "/repo/wt2", "dev:2", "side")
	n := guardAdvisoryLimit + 30
	paths, status := make([]string, n), map[string]string{}
	for i := range paths {
		paths[i] = fmt.Sprintf("%03d/%s.go", i, strings.Repeat("p", 600))
		status[paths[i]] = " M"
	}
	call(t, s, "touch", touchRequest(holder, "held", paths...))
	shell.Kind, shell.Status = "before", map[string]string{}
	call(t, s, "reconcile", shell)
	shell.Kind, shell.Status = "after", status
	out := call(t, s, "reconcile", shell)
	if len(out["advisories"].([]map[string]any)) != guardAdvisoryLimit || out["advisory_count"] != n || out["advisories_truncated"] != true {
		t.Fatalf("%d of %v advisories, truncated %v", len(out["advisories"].([]map[string]any)), out["advisory_count"], out["advisories_truncated"])
	}
	if want := fmt.Sprintf("%d more overlaps are not listed here", n-maxNamedOverlaps); !strings.Contains(out["message"].(string), want) {
		t.Fatalf("message does not say %q: %s", want, out["message"])
	}
	omitted, _ := out["claimed_omitted"].(int)
	if omitted == 0 || len(out["claimed"].([]string))+omitted != n {
		t.Fatalf("listed %d claimed paths and counted %d more", len(out["claimed"].([]string)), omitted)
	}
	taken := 0
	for _, c := range liveClaims(t, s, repo) {
		if c.exec == shell.ExecutionID && status[c.path] != "" {
			taken++
		}
	}
	if taken != n {
		t.Fatalf("claimed %d of %d paths in full", taken, n)
	}
}

// Automatic claims on another branch are advisories. However many there are, the answer counts
// them all, and an explicit claim among the same paths still refuses the commit.
func TestAConflictIsFoundAmongMoreAdvisoriesThanAreListed(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := scopeSession(t, s, "", "holder", "/repo/wt1", "dev:1", "main")
	n := guardAdvisoryLimit + 30
	paths := make([]string, n)
	for i := range paths {
		paths[i] = fmt.Sprintf("d/%04d.go", i)
	}
	call(t, s, "touch_files", filesTouch(holder, "held", ClaimGroup{
		Worktree: "/repo/wt1", WorktreeID: "dev:1", RemoteURL: scopeRemote, RootCommit: "root", Branch: "main", Paths: paths,
	}))
	check := Request{
		Host: "host", Cwd: "/repo/wt2", Worktree: "/repo/wt2", WorktreeID: "dev:2",
		RemoteURL: scopeRemote, RootCommit: "root", Branch: "topic", Paths: append(paths, "z.go"),
	}
	out := call(t, s, "check", check)
	if out["message"] != "" || out["conflict_count"] != 0 || len(out["advisories"].([]map[string]any)) != guardAdvisoryLimit ||
		out["advisory_count"] != n || out["advisories_truncated"] != true {
		t.Fatalf("message %q, %v conflicts, %d of %v advisories, truncated %v", out["message"], out["conflict_count"], len(out["advisories"].([]map[string]any)), out["advisory_count"], out["advisories_truncated"])
	}
	call(t, s, "claim", claimRequest(holder, "explicit", "z.go", "exact"))
	out = call(t, s, "check", check)
	if !strings.Contains(out["message"].(string), "z.go") || out["conflict_count"] != 1 || out["advisory_count"] != n {
		t.Fatalf("message %q, %v conflicts, %v advisories", out["message"], out["conflict_count"], out["advisory_count"])
	}
	check.Paths = paths[:2]
	if out = call(t, s, "check", check); out["advisory_count"] != 2 || out["advisories_truncated"] != false {
		t.Fatalf("a whole list: %v advisories, truncated %v", out["advisory_count"], out["advisories_truncated"])
	}
}

func TestTheGuardAndShellRoutesCapConflicts(t *testing.T) {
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
	for _, key := range []string{"advisory_count", "advisories_truncated"} {
		if _, ok := free[key]; ok {
			t.Fatalf("a check with no advisories reported %s", key)
		}
	}

	peer, _ := session(t, s, 2)
	peer.Kind, peer.Status = "before", map[string]string{}
	call(t, s, "reconcile", peer)
	status := map[string]string{}
	for _, p := range paths {
		status[p] = " M"
	}
	peer.Kind, peer.Status = "after", status
	shell := call(t, s, "reconcile", peer)
	shellConflicts := shell["conflicts"].([]map[string]any)
	if len(shellConflicts) != guardConflictLimit || shell["conflict_count"] != n || shell["conflicts_truncated"] != true {
		t.Fatalf("shell page = %d count %v truncated %v", len(shellConflicts), shell["conflict_count"], shell["conflicts_truncated"])
	}
	if text := shell["message"].(string); !strings.HasPrefix(text, "Shell edit detected. Iris: d/0001.go is held by ") || strings.Contains(text, "release tool") {
		t.Fatalf("shell warning = %s", text)
	}
}
