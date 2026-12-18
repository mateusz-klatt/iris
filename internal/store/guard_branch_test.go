package store

import (
	"strings"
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

// guardRefuses is whether another host's commit of path on branch is refused.
func guardRefuses(t *testing.T, s *Store, branch, path string) bool {
	t.Helper()
	ask := scopeCheck("b", "/repo/other", "dev:9", path)
	ask.Branch = branch
	out := call(t, s, "check", ask)
	notes, _ := out["advisories"].([]map[string]any)
	refused := messageOf(out) != ""
	if refused == (len(notes) == 1) {
		t.Fatalf("commit of %s on %q got neither a refusal nor one advisory: %v", path, branch, out)
	}
	return refused
}

func shellStatus(held Request, kind, worktree, id, branch string, status map[string]string) Request {
	return Request{ExecutionID: held.ExecutionID, Generation: held.Generation, Kind: kind, Status: status,
		Worktree: worktree, WorktreeID: id, RemoteURL: scopeRemote, RootCommit: "root", Branch: branch}
}

// A session starts on main and switches to feat. What its shell commands report must never put
// main back on its claims, or a commit of the same file on feat elsewhere would pass (#754).
func TestShellReconcileRecordsTheBranchOfItsStatus(t *testing.T) {
	for _, form := range []string{"execution", "session", "scoped execution", "scoped session"} {
		t.Run(form, func(t *testing.T) {
			s, _, _ := testStore(t)
			held, registered := scopeSession(t, s, "a", "holder", "/repo/main", "dev:1", "main")
			repo := registered["repository_id"].(string)
			shell := func(kind, branch string, status map[string]string) {
				t.Helper()
				r, route := shellStatus(held, kind, "/repo/main", "dev:1", branch, status), "reconcile"
				if strings.HasSuffix(form, "session") {
					r.ExecutionID, r.Client, r.Host, r.SessionID, r.Cwd, r.Source = "", "codex", "a", "holder", "/repo/main", "hook"
				}
				if strings.HasPrefix(form, "scoped") {
					r.Scope, route = &ShellScope{Mode: "dirty"}, "reconcile_scoped"
				}
				call(t, s, route, r)
			}
			commit := func(when, branch, path string, refused bool) {
				t.Helper()
				if guardRefuses(t, s, branch, path) != refused {
					t.Fatalf("%s: commit of %s on %q, want refused %v", when, path, branch, refused)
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

// The holder edited a.go on feat in the checkout dev:1, and then something reports that this
// checkout is on next. Whoever reports it, a commit of a.go on next elsewhere must be refused, and
// the claim in another checkout must keep its own branch.
func TestAnObservedBranchReachesEveryClaimInItsCheckout(t *testing.T) {
	const worktree, id = "/repo/main", "dev:1"
	status := map[string]string{"a.go": " M"}
	for _, tc := range []struct {
		name, start, startID string
		report               func(t *testing.T, s *Store, held, second Request)
	}{
		{"a shell in a checkout two sessions share", worktree, id, func(t *testing.T, s *Store, held, _ Request) {
			scopeSession(t, s, "a", "sharing", worktree, id, "feat")
			call(t, s, "reconcile", shellStatus(held, "after", worktree, id, "next", status))
		}},
		{"another session's shell", worktree, id, func(t *testing.T, s *Store, _, second Request) {
			call(t, s, "reconcile", shellStatus(second, "after", worktree, id, "next", status))
		}},
		{"a shell outside the session's own checkout", "/repo/start", "dev:3", func(t *testing.T, s *Store, held, _ Request) {
			call(t, s, "reconcile", shellStatus(held, "after", worktree, id, "next", status))
		}},
		{"a shell whose worktree ID could not be read", worktree, id, func(t *testing.T, s *Store, held, _ Request) {
			call(t, s, "reconcile", shellStatus(held, "after", worktree, "", "next", status))
		}},
		{"an edit of another file", worktree, id, func(t *testing.T, s *Store, held, _ Request) {
			call(t, s, "touch_files", filesTouch(held, "other", wtGroup(worktree, id, "next", "b.go")))
		}},
		{"an explicit claim", worktree, id, func(t *testing.T, s *Store, _, second Request) {
			r := claimRequest(second, "explicit", "lib/b.go", "exact")
			r.Checkout = &ClaimGroup{Prefix: "lib", Worktree: worktree, WorktreeID: id, RemoteURL: scopeRemote, RootCommit: "root", Branch: "next"}
			call(t, s, "claim_files", r)
		}},
		{"a batch of explicit claims", worktree, id, func(t *testing.T, s *Store, _, second Request) {
			r := second
			r.Key = "batch"
			r.Groups = []ClaimGroup{{Worktree: worktree, WorktreeID: id, RemoteURL: scopeRemote, RootCommit: "root", Branch: "next", Claims: []ClaimSpec{{Path: "b.go", Kind: "exact"}}}}
			call(t, s, "claim_batch", r)
		}},
		{"a prompt's registration", worktree, id, func(t *testing.T, s *Store, _, _ Request) {
			scopeSession(t, s, "a", "holder", worktree, id, "next")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := testStore(t)
			held, _ := scopeSession(t, s, "a", "holder", tc.start, tc.startID, "main")
			second, _ := scopeSession(t, s, "a", "second", "/repo/second", "dev:2", "side")
			call(t, s, "touch_files", filesTouch(held, "edit", wtGroup(worktree, id, "feat", "a.go")))
			call(t, s, "touch_files", filesTouch(second, "edit", wtGroup("/repo/second", "dev:2", "side", "second.go")))
			if guardRefuses(t, s, "next", "a.go") {
				t.Fatal("the branches differ before the switch")
			}
			tc.report(t, s, held, second)
			if !guardRefuses(t, s, "next", "a.go") {
				t.Fatal("a commit on the branch the checkout was reported on was allowed")
			}
			if !guardRefuses(t, s, "side", "second.go") || guardRefuses(t, s, "next", "second.go") {
				t.Fatal("the report changed a claim in another checkout")
			}
		})
	}
}

// Iris cannot tell the branch, so it must not let the commit pass.
func TestAnUnknownOrEqualHolderBranchIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, branch string
		later        func(held Request) Request
	}{
		{"a v1.0.0 client in a reftable repository", ".invalid", nil},
		{"a shell status that names no checkout", "feat", func(held Request) Request {
			return Request{ExecutionID: held.ExecutionID, Generation: held.Generation, Kind: "after", Status: map[string]string{"a.go": " M"}}
		}},
		{"a shell status without a branch", "feat", func(held Request) Request {
			return shellStatus(held, "after", "/repo/main", "dev:1", "", map[string]string{"a.go": " M"})
		}},
		{"the same branch in another case", "OTHER", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := testStore(t)
			held, _ := scopeSession(t, s, "a", "holder", "/repo/main", "dev:1", "main")
			call(t, s, "touch_files", filesTouch(held, "edit", wtGroup("/repo/main", "dev:1", tc.branch, "a.go")))
			if tc.later != nil {
				call(t, s, "reconcile", tc.later(held))
			}
			if !guardRefuses(t, s, "other", "a.go") {
				t.Fatal("a commit passed a claim whose branch is unknown")
			}
		})
	}
}

// Something reports a second worktree whose ID could not be read. The branch there is then unknown,
// while claims elsewhere, on another path or host, keep theirs.
func TestAReportWithoutAWorktreeIDForgetsTheBranchAtItsPath(t *testing.T) {
	status := func(path string) func(*testing.T, *Store, Request) {
		return func(t *testing.T, s *Store, held Request) {
			call(t, s, "reconcile", shellStatus(held, "after", path, "", "next", map[string]string{"a.go": " M"}))
		}
	}
	for _, tc := range []struct {
		name, recorded string
		report         func(*testing.T, *Store, Request)
	}{
		{"a shell status", "/repo/wt2", status("/repo/wt2")},
		{"a trailing slash", "/repo/wt2", status("/repo/wt2/")},
		{"Windows spellings", `C:\repo\wt2`, status("c:/Repo/wt2")},
		{"an edit", "/repo/wt2", func(t *testing.T, s *Store, held Request) {
			call(t, s, "touch_files", filesTouch(held, "other", wtGroup("/repo/wt2", "", "next", "other.go")))
		}},
		{"an explicit claim", "/repo/wt2", func(t *testing.T, s *Store, held Request) {
			r := claimRequest(held, "explicit", "lib/other.go", "exact")
			r.Checkout = &ClaimGroup{Prefix: "lib", Worktree: "/repo/wt2", RemoteURL: scopeRemote, RootCommit: "root", Branch: "next"}
			call(t, s, "claim_files", r)
		}},
		{"a batch of explicit claims", "/repo/wt2", func(t *testing.T, s *Store, held Request) {
			held.Key = "batch"
			held.Groups = []ClaimGroup{{Worktree: "/repo/wt2", RemoteURL: scopeRemote, RootCommit: "root", Branch: "next", Claims: []ClaimSpec{{Path: "other.go", Kind: "exact"}}}}
			call(t, s, "claim_batch", held)
		}},
		{"a registration", "/repo/wt2", func(t *testing.T, s *Store, _ Request) {
			scopeSession(t, s, "a", "other", "/repo/wt2", "", "next")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := testStore(t)
			held, _ := scopeSession(t, s, "a", "holder", "/repo/main", "dev:1", "main")
			call(t, s, "touch_files", filesTouch(held, "edit", wtGroup(tc.recorded, "dev:2", "feat", "a.go"), wtGroup("/repo/wt3", "dev:3", "feat", "b.go")))
			far, _ := scopeSession(t, s, "c", "far", tc.recorded, "dev:2", "feat")
			call(t, s, "touch_files", filesTouch(far, "edit", wtGroup(tc.recorded, "dev:2", "feat", "c.go")))
			if guardRefuses(t, s, "next", "a.go") {
				t.Fatal("setup: the claim's branch is not recorded")
			}
			tc.report(t, s, held)
			if !guardRefuses(t, s, "next", "a.go") {
				t.Fatal("the old branch still lets a commit on the new one pass")
			}
			for _, path := range []string{"b.go", "c.go"} {
				if guardRefuses(t, s, "next", path) {
					t.Fatalf("the claim on %s lost its branch", path)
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

// A throwaway session (IRIS_EPHEMERAL=1) can run in the directory of a checkout that others use. It
// says nothing about the branch there.
func TestASessionOutsideGitLeavesTheBranchAtItsDirectory(t *testing.T) {
	s, _, _ := testStore(t)
	held, _ := scopeSession(t, s, "a", "holder", "/repo/main", "dev:1", "main")
	call(t, s, "touch_files", filesTouch(held, "edit", wtGroup("/repo/main", "dev:1", "feat", "a.go")))
	outsideSession(t, s, "a", "throwaway", "/repo/main")
	if guardRefuses(t, s, "next", "a.go") || !guardRefuses(t, s, "feat", "a.go") {
		t.Fatal("a session outside git changed the branch of a claim")
	}
}

// A client that never sends a worktree ID has claims without a key. The guard refuses those whatever
// their branch, so the next edit leaves it for the refusal to name.
func TestAClaimWithoutAWorktreeKeyKeepsItsBranch(t *testing.T) {
	s, _, _ := testStore(t)
	held, registered := scopeSession(t, s, "a", "old-client", "/repo/main", "", "feat")
	for _, path := range []string{"a.go", "b.go"} {
		call(t, s, "touch_files", filesTouch(held, path, wtGroup("/repo/main", "", "feat", path)))
	}
	claims := liveClaims(t, s, registered["repository_id"].(string))
	if len(claims) != 2 || claims[0].branch.String != "feat" || claims[1].branch.String != "feat" {
		t.Fatalf("claims %+v", claims)
	}
	if !guardRefuses(t, s, "next", "a.go") {
		t.Fatal("a claim without a worktree key let a commit pass")
	}
}
