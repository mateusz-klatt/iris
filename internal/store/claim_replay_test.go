package store

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestScopedTouchReplayRefusesCurrentConflictsWithoutRenewing(t *testing.T) {
	for _, route := range []string{"touch", "touch_files"} {
		t.Run(route, func(t *testing.T) {
			s, clock, _ := testStore(t)
			a, initial := scopeSession(t, s, "", "a", "/repo/wt1", "dev:1", "main")
			b, _ := scopeSession(t, s, "", "b", "/repo/wt2", "dev:2", "side")
			repo := initial["repository_id"].(string)
			setScope(t, s, repo, "worktree")
			request := touchRequest(a, "edit", "src/api.go")
			if route == "touch_files" {
				request = filesTouch(a, "edit", wtGroup("/repo/wt1", "dev:1", "main", "src/api.go"))
			}
			if first := call(t, s, route, request); first["action"] != "allow" {
				t.Fatal("initial claim", first)
			}
			if other := call(t, s, "touch", touchRequest(b, "other", "src/api.go")); other["action"] != "allow" {
				t.Fatal("opted-in cross-worktree edit", other)
			}
			clock.advance(time.Second)
			if replay := call(t, s, route, request); replay["action"] != "allow" {
				t.Fatal("scoped grant replay", replay)
			}
			setScope(t, s, repo, "repository")
			before := claimRetryRows(t, s)
			got := call(t, s, route, request)
			if got["action"] != "deny" || !strings.Contains(got["message"].(string), "src/api.go") ||
				len(got["granted"].([]any)) != 0 || got["advisories"] != nil {
				t.Fatal("scope change did not reclassify a previously exempt live grant", got)
			}
			if after := claimRetryRows(t, s); !reflect.DeepEqual(after, before) {
				t.Fatal("reclassifying a replay changed the claims, waits, or operation")
			}

			setScope(t, s, repo, "worktree")
			call(t, s, "release", releaseAll(a))
			call(t, s, "claim", claimRequest(b, "explicit", "src/api.go", "exact"))
			got = call(t, s, route, request)
			if got["action"] != "deny" || !strings.Contains(got["message"].(string), "explicit claim") {
				t.Fatal("released grant bypassed a new explicit claim", got)
			}
			call(t, s, "release", releaseAll(b))
			if got := call(t, s, route, request); got["action"] != "deny" || !strings.Contains(got["message"].(string), "previous grant") {
				t.Fatal("scoped retry resurrected a released grant", got)
			}
			if rows := liveClaims(t, s, repo); len(rows) != 0 {
				t.Fatal("scoped retry recreated claims", rows)
			}
		})
	}
}

func TestReusedScopedToolIDReportsOnlyCurrentConflicts(t *testing.T) {
	for _, route := range []string{"touch", "touch_files"} {
		t.Run(route, func(t *testing.T) {
			s, _, _ := testStore(t)
			a, initial := scopeSession(t, s, "", "a", "/repo/wt1", "dev:1", "main")
			b, _ := scopeSession(t, s, "", "b", "/repo/wt2", "dev:2", "side")
			repo := initial["repository_id"].(string)
			setScope(t, s, repo, "worktree")
			if err := s.SetRepositoryPolicy(t.Context(), repo, "folded", "ask"); err != nil {
				t.Fatal(err)
			}
			request := func(path string) Request {
				if route == "touch_files" {
					return filesTouch(a, "positional", wtGroup("/repo/wt1", "dev:1", "main", path))
				}
				return touchRequest(a, "positional", path)
			}
			call(t, s, route, request("old.go"))
			call(t, s, "claim", claimRequest(b, "protected", "src", "prefix"))
			before := claimRetryRows(t, s)
			got := call(t, s, route, request("src/api.go"))
			if got["action"] != "deny" || !strings.Contains(got["message"].(string), "src/api.go") {
				t.Fatal("reused positional ID hid a current explicit conflict from Codex", got)
			}
			if after := claimRetryRows(t, s); !reflect.DeepEqual(after, before) {
				t.Fatal("checking a reused tool ID changed the repository or retry record")
			}
			expectError(t, s, route, request("src2/api.go"), "key_reused")
			expectError(t, s, route, request("../outside"), "key_reused")
			if route == "touch_files" {
				group := request("src/api.go")
				group.Groups[0].Worktree = ""
				expectError(t, s, route, group, "key_reused")
			}
		})
	}
}

func TestAnIgnoredScopedReplayChecksNewExplicitClaims(t *testing.T) {
	for _, route := range []string{"touch", "touch_files"} {
		t.Run(route, func(t *testing.T) {
			for _, scope := range []string{"repository", "worktree"} {
				t.Run(scope, func(t *testing.T) {
					s, _, _ := testStore(t)
					a, initial := scopeSession(t, s, "", "a", "/repo/wt1", "dev:1", "main")
					b, _ := scopeSession(t, s, "", "b", "/repo/wt2", "dev:2", "side")
					setScope(t, s, initial["repository_id"].(string), scope)
					request := touchRequest(a, "ignore", "go.sum")
					if route == "touch_files" {
						request = filesTouch(a, "ignore", wtGroup("/repo/wt1", "dev:1", "main", "go.sum"))
					}
					if first := call(t, s, route, request); first["action"] != "allow" {
						t.Fatal("ignored lockfile", first)
					}
					call(t, s, "claim", claimRequest(b, "explicit", "go.sum", "exact"))
					got := call(t, s, route, request)
					if scope == "repository" && got["action"] != "allow" {
						t.Fatal("default ignored retry changed", got)
					}
					if scope == "worktree" && (got["action"] != "deny" || !strings.Contains(got["message"].(string), "go.sum")) {
						t.Fatal("ignored replay bypassed an explicit lockfile claim", got)
					}
				})
			}
		})
	}
}

func claimRetryRows(t *testing.T, s *Store) map[string][][]any {
	t.Helper()
	rows := make(map[string][][]any)
	for _, table := range []string{"Claim", "Waiter", "Operation", "RepositoryAlias", "WorktreeAlias", "WorktreeIdentity"} {
		rows[table] = consoleMigrationRows(t, s.db, "SELECT * FROM "+table+" ORDER BY rowid")
	}
	return rows
}

func TestPlainTouchReplayKeepsTheCachedRefusal(t *testing.T) {
	s, _, _ := testStore(t)
	a, first := scopeSession(t, s, "", "a", "/repo/wt1", "dev:1", "main")
	b, _ := scopeSession(t, s, "", "b", "/repo/wt2", "dev:2", "side")
	setScope(t, s, first["repository_id"].(string), "worktree")
	call(t, s, "claim", claimRequest(b, "explicit", "blocked.go", "exact"))
	request := touchRequest(a, "replay", "blocked.go")
	denied := call(t, s, "touch", request)
	if denied["action"] != "deny" {
		t.Fatal("explicit claim did not refuse the original touch", denied)
	}
	call(t, s, "release", releaseAll(b))
	if replay := call(t, s, "touch", request); replay["action"] != "deny" || replay["message"] != denied["message"] {
		t.Fatal("cached refusal was replaced after the holder released", replay)
	}
}
