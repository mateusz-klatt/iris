package store

import (
	"testing"
	"time"
)

func TestRepositoryGuardNeedsDistinctWorktreeKeysAndBranches(t *testing.T) {
	s, _, _ := testStore(t)
	held, registered := scopeSession(t, s, "a", "holder", "/repo/main", "dev:1", "main")
	call(t, s, "touch_files", filesTouch(held, "auto", wtGroup("/repo/main", "dev:1", "main", "a.go")))
	call(t, s, "claim", claimRequest(held, "explicit", "b.go", "exact"))
	legacy, _ := scopeSession(t, s, "a", "legacy", "/repo/legacy", "dev:2", "main")
	// A plain touch names no checkout, so the branch the session started on is not recorded.
	call(t, s, "touch", touchRequest(legacy, "auto", "legacy.go"))
	unkeyed, _ := scopeSession(t, s, "a", "unkeyed", "/repo/unkeyed", "", "main")
	call(t, s, "touch_files", filesTouch(unkeyed, "auto", wtGroup("/repo/unkeyed", "", "main", "unkeyed.go")))

	for _, tc := range []struct {
		name, host, worktree, id, branch, path string
		conflicts, advisories                  int
	}{
		{"different branches", "a", "/repo/linked", "dev:3", "topic", "a.go", 0, 1},
		{"equal disk IDs on two hosts", "b", "/repo/main", "dev:1", "topic", "a.go", 0, 1},
		{"same checkout after branch change", "a", "/repo/main", "dev:1", "topic", "a.go", 0, 0},
		{"same branch in different checkouts", "b", "/repo/linked", "dev:3", "main", "a.go", 1, 0},
		{"no committing branch", "b", "/repo/linked", "dev:3", "", "a.go", 1, 0},
		{"no recorded claim branch", "b", "/repo/linked", "dev:3", "topic", "legacy.go", 1, 0},
		{"no committing key", "b", "/repo/linked", "", "topic", "a.go", 1, 0},
		{"no claim key", "b", "/repo/linked", "dev:3", "topic", "unkeyed.go", 1, 0},
		{"explicit claim", "b", "/repo/linked", "dev:3", "topic", "b.go", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ask := scopeCheck(tc.host, tc.worktree, tc.id, tc.path)
			ask.Branch = tc.branch
			out := call(t, s, "check", ask)
			notes, _ := out["advisories"].([]map[string]any)
			if (messageOf(out) != "") != (tc.conflicts > 0) || len(out["conflicts"].([]map[string]any)) != tc.conflicts || len(notes) != tc.advisories {
				t.Fatalf("guard classification: %v", out)
			}
			if tc.advisories > 0 && (notes[0]["path"] != tc.path || notes[0]["branch"] != "main" || notes[0]["worktree"] != "/repo/main") {
				t.Fatalf("advisory describes the wrong checkout: %v", notes)
			}
		})
	}

	mixed := scopeCheck("b", "/repo/linked", "dev:3", "a.go", "b.go")
	mixed.Branch = "topic"
	out := call(t, s, "check", mixed)
	notes, _ := out["advisories"].([]map[string]any)
	conflicts := out["conflicts"].([]map[string]any)
	if messageOf(out) == "" || len(conflicts) != 1 || conflicts[0]["path"] != "b.go" || len(notes) != 1 || notes[0]["path"] != "a.go" {
		t.Fatalf("the advisory displaced the explicit refusal: %v", out)
	}

	setScope(t, s, registered["repository_id"].(string), "worktree")
	for _, branch := range []string{"main", ""} {
		ask := scopeCheck("b", "/repo/linked", "dev:3", "a.go")
		ask.Branch = branch
		out := call(t, s, "check", ask)
		notes, _ := out["advisories"].([]map[string]any)
		if messageOf(out) != "" || len(notes) != 1 || len(out["conflicts"].([]map[string]any)) != 0 {
			t.Fatalf("the worktree policy depended on branch %q: %v", branch, out)
		}
	}
}

func TestAutoRenewalRecordsTheLatestBranchFromItsCheckout(t *testing.T) {
	for _, id := range []string{"dev:1", ""} {
		s, clock, _ := testStore(t)
		held, registered := scopeSession(t, s, "a", "holder", "/repo/main", id, "original")
		repo := registered["repository_id"].(string)
		call(t, s, "touch", touchRequest(held, "auto", "a.go"))
		before := liveClaims(t, s, repo)[0]
		for i, branch := range []string{"renamed", ""} {
			clock.advance(time.Second)
			observation := wtGroup("/repo/main", id, branch, "a.go")
			if out := call(t, s, "touch_files", filesTouch(held, "observe-"+branch, observation)); out["action"] != "allow" {
				t.Fatalf("renewal was refused: %v", out)
			}
			claims := liveClaims(t, s, repo)
			if len(claims) != 1 || claims[0].fence != before.fence || claims[0].key != before.key ||
				claims[0].branch.String != branch || claims[0].branch.Valid != (branch != "") || claims[0].expires <= before.expires {
				t.Fatalf("renewal %d for checkout %q: before %+v, after %+v", i, id, before, claims)
			}
			before = claims[0]
			if id != "" {
				ask := scopeCheck("b", "/repo/other", "dev:2", "a.go")
				ask.Branch = "topic"
				out := call(t, s, "check", ask)
				notes, _ := out["advisories"].([]map[string]any)
				if branch == "" && (messageOf(out) == "" || len(notes) != 0) ||
					branch != "" && (messageOf(out) != "" || len(notes) != 1 || notes[0]["branch"] != branch) {
					t.Fatalf("guard used a stale claim branch: %v", out)
				}
			}
		}
	}
}

// A session starts on main and switches to feat. What its shell commands report must never put
// main back on its claims, or a commit of the same file on feat elsewhere would pass (#754).
func TestShellReconcileRecordsTheBranchOfItsStatus(t *testing.T) {
	for _, form := range []string{"execution", "session"} {
		t.Run(form, func(t *testing.T) {
			s, _, _ := testStore(t)
			held, registered := scopeSession(t, s, "a", "holder", "/repo/main", "dev:1", "main")
			repo := registered["repository_id"].(string)
			shell := func(kind, branch string, status map[string]string) {
				t.Helper()
				r := Request{ExecutionID: held.ExecutionID, Generation: held.Generation, Kind: kind, Status: status,
					Worktree: "/repo/main", WorktreeID: "dev:1", RemoteURL: scopeRemote, RootCommit: "root", Branch: branch}
				if form == "session" {
					r.ExecutionID, r.Client, r.Host, r.SessionID, r.Cwd, r.Source = "", "codex", "a", "holder", "/repo/main", "hook"
				}
				call(t, s, "reconcile", r)
			}
			commit := func(when, branch, path string, refused bool) {
				t.Helper()
				ask := scopeCheck("b", "/repo/other", "dev:2", path)
				ask.Branch = branch
				out := call(t, s, "check", ask)
				notes, _ := out["advisories"].([]map[string]any)
				if (messageOf(out) != "") != refused || (len(notes) == 1) == refused {
					t.Fatalf("%s: commit of %s on %q, want refused %v: %v", when, path, branch, refused, out)
				}
			}

			call(t, s, "touch_files", filesTouch(held, "edit", wtGroup("/repo/main", "dev:1", "feat", "a.go")))
			call(t, s, "claim", claimRequest(held, "explicit", "mine.go", "exact"))
			shell("before", "feat", map[string]string{"a.go": " M"})
			shell("after", "feat", map[string]string{"a.go": "M ", "new.go": "??"})
			for _, path := range []string{"a.go", "new.go"} {
				commit("after git add", "feat", path, true)
				commit("after git add", "main", path, false)
			}

			// The switch changes no path's status, so no claim is renewed, yet the edits moved.
			shell("after", "next", map[string]string{"a.go": "M ", "new.go": "??"})
			commit("after git switch", "next", "a.go", true)
			commit("after git switch", "feat", "a.go", false)

			shell("before", "", map[string]string{"a.go": "M ", "new.go": "??"})
			commit("detached", "feat", "a.go", true)
			commit("detached", "main", "new.go", true)
			for _, c := range liveClaims(t, s, repo) {
				if c.origin == "explicit" && c.branch.String != "main" {
					t.Fatalf("a shell command changed an explicit claim: %+v", c)
				}
			}
		})
	}
}

func TestPlainTouchClearsTheRecordedBranch(t *testing.T) {
	s, _, _ := testStore(t)
	held, registered := scopeSession(t, s, "a", "holder", "/repo/main", "dev:1", "main")
	call(t, s, "touch_files", filesTouch(held, "edit", wtGroup("/repo/main", "dev:1", "feat", "a.go")))
	call(t, s, "touch", touchRequest(held, "plain", "a.go"))
	claims := liveClaims(t, s, registered["repository_id"].(string))
	if len(claims) != 1 || claims[0].branch.Valid {
		t.Fatalf("a touch that names no checkout kept or invented a branch: %+v", claims)
	}
}
