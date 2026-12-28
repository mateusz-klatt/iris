//go:build !windows

package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// Reduced scope leaves out what is inside submodules, so in a worktree without any it would save
// nothing. A hook that was to run reduced there runs full, with one snapshot and one registration,
// and tells what the hub said (ADR 018).
func TestWithoutSubmodulesAReducedHookRunsFull(t *testing.T) {
	for _, tc := range []struct {
		name  string
		known bool
		calls []string
	}{
		{"a hub known to take reduced snapshots", true, []string{"status full", "one-call"}},
		{"a hub that has not said so yet", false, []string{"register", "status full", "reconcile"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.r.Gitlinks = func(context.Context, string) ([]string, error) { return nil, nil }
			if tc.known {
				f.warm()
			}
			f.reduced(time.Minute)
			f.ev.Kind = KindPostTool
			f.hub.message = "Shell edit detected."
			out, state := f.run(f.quickGit(map[string]string{"a.txt": "??"}), time.Hour)
			if _, err := state.snapshot(); err != nil || !strings.Contains(string(out.Stdout), "Shell edit detected.") {
				t.Fatalf("%v: %s", err, out.Stdout)
			}
			if calls := f.hub.calls(); !slices.Equal(calls, tc.calls) {
				t.Fatalf("calls %v, want %v", calls, tc.calls)
			}
			if b, _ := f.breaker(); b != (breaker{V: 1, Worktree: f.repo.Worktree, Scope: scopeFull, LastFullOKMS: f.now().UnixMilli()}) {
				t.Fatalf("after a full status that finished: %+v", b)
			}
		})
	}
}

// Once a hook has found no submodules, the hooks of the next ten minutes run full without looking
// for them, and a status that is late there is no further trip. Then a hook looks again, because a
// submodule may have been added. A note later than now comes from a clock that moved (ADR 018).
func TestAWorktreeWithoutSubmodulesTripsOnce(t *testing.T) {
	f := newScopeFixture(t)
	f.warm()
	f.ev.Kind = KindPostTool
	var submodules []string
	f.r.Gitlinks = func(context.Context, string) ([]string, error) {
		f.hub.note("gitlinks")
		return submodules, nil
	}
	hook := func(at time.Time, git gitStandIn, budget time.Duration) []string {
		f.at(at)
		before := len(f.hub.calls())
		f.run(git, budget)
		return f.hub.calls()[before:]
	}
	hook(f.now(), f.slowGit(tripBudget), tripBudget)
	tripped, _ := f.breaker()

	looked, only := []string{"gitlinks", "status full"}, []string{"status full"}
	found := f.now().Add(time.Second)
	over := found.Add(breakerCap)
	for _, step := range []struct {
		name  string
		at    time.Time
		calls []string
		noted time.Time
	}{
		{"the first hook after the trip", found, looked, found},
		{"the next one", found.Add(time.Second), only, found},
		{"the last one of the ten minutes", over.Add(-time.Millisecond), only, found},
		{"after ten minutes", over, looked, over},
		{"after the clock went back", found, looked, found},
	} {
		if calls := hook(step.at, f.slowGit(tripBudget), tripBudget); !slices.Equal(calls, step.calls) {
			t.Fatalf("%s: calls %v, want %v", step.name, calls, step.calls)
		}
		want := tripped
		want.NoSubmodulesMS = step.noted.UnixMilli()
		if b, _ := f.breaker(); b != want {
			t.Fatalf("%s: breaker %+v, want %+v", step.name, b, want)
		}
	}

	submodules = []string{"lib"}
	if calls := hook(over, f.quickGit(nil), time.Hour); !slices.Equal(calls, []string{"gitlinks", "status reduced", "scoped one-call", "status full"}) {
		t.Fatalf("after a submodule was added: calls %v", calls)
	}
}

// The breaker can be gone by the time a hook has looked for submodules. The hook runs full all the
// same, and makes no breaker of its own.
func TestLookingForSubmodulesMakesNoBreaker(t *testing.T) {
	f := newScopeFixture(t)
	f.warm()
	f.reduced(time.Minute)
	f.r.Gitlinks = func(context.Context, string) ([]string, error) { return nil, os.Remove(f.m.breakerFile(f.key())) }
	f.run(f.quickGit(nil), time.Hour)
	if calls := f.hub.calls(); !slices.Equal(calls, []string{"status full", "one-call"}) {
		t.Fatalf("calls %v", calls)
	}
	if _, err := os.Stat(f.m.breakerFile(f.key())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a breaker was made: %v", err)
	}
}

// A trip while a command runs loses nothing where there are no submodules, here with a real hub and
// real git: the snapshot after the command is compared with the one before it. With a submodule the
// scope changes. The snapshot then only sets a new baseline, and the command's file is not claimed
// (ADR 018 decision 2).
func TestATripDuringACommandLosesNothingWithoutSubmodules(t *testing.T) {
	for _, tc := range []struct {
		name      string
		submodule bool
		claimed   []string
	}{
		{"without submodules", false, []string{"new.txt"}},
		{"with a submodule", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			super, client, url := realScope(t)
			if !tc.submodule {
				hookGit(t, super, "rm", "-qf", "submod")
				hookGit(t, super, "commit", "-qm", "no submodule")
			}
			m := fileMemory{dir: t.TempDir(), now: time.Now, mono: stands, restrict: func(string) error { return nil }}
			r := Runner{Hub: client, Memory: m, ShellDeadline: time.Hour, Getenv: func(key string) string {
				if key == "IRIS_HUB_URL" {
					return url
				}
				return ""
			}}.withHubProfile()
			repo, err := gitinfo.Find(super)
			if err != nil {
				t.Fatal(err)
			}
			hook := func(kind Kind) {
				t.Helper()
				state := &runState{}
				out := r.reconcile(context.Background(), Event{Client: ClientClaude, Kind: kind, SessionID: "shell", CWD: super, ToolClass: ClassShell}, state)
				if stage, err := state.snapshot(); err != nil || !isAllow(out) {
					t.Fatalf("%s: %s: %v: %s", kind, stage, err, out.Stdout)
				}
			}
			hook(KindPreTool)
			if err := os.WriteFile(filepath.Join(super, "new.txt"), []byte("new\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			m.SetBreaker(worktreeKey(repo), breaker{V: 1, Worktree: repo.Worktree, Scope: scopeReduced, NextFullMS: time.Now().Add(time.Minute).UnixMilli(), CooldownMS: time.Minute.Milliseconds()})
			hook(KindPostTool)
			seen, err := client.RegisterSession(context.Background(), hubclient.SessionRequest{Client: "codex", SessionID: "watcher", Host: "testhost", CWD: "/other", Worktree: "/other", RemoteURL: scopeRemote})
			if err != nil {
				t.Fatal(err)
			}
			var claimed []string
			for _, claim := range seen.Claims {
				claimed = append(claimed, claim.Path)
			}
			if !slices.Equal(claimed, tc.claimed) {
				t.Fatalf("claimed %v, want %v", claimed, tc.claimed)
			}
		})
	}
}

// reduceNextHook makes the next hook in h's repository run reduced. For that the repository gets a
// submodule, one that was never checked out.
func reduceNextHook(h *restoredHook) {
	h.t.Helper()
	if err := os.Mkdir(filepath.Join(h.root, "lib"), 0o700); err != nil {
		h.t.Fatal(err)
	}
	hookGit(h.t, h.root, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",lib")
	repo, err := gitinfo.Find(h.root)
	if err != nil {
		h.t.Fatal(err)
	}
	m := sessionsFor(h.getenv)
	m.SetCapable(h.server.URL, true)
	m.SetBreaker(worktreeKey(repo), breaker{V: 1, Scope: scopeReduced, NextFullMS: time.Now().Add(time.Minute).UnixMilli()})
}
