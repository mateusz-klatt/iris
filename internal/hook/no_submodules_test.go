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
			index, _ := f.r.IndexID("")
			if b, _ := f.breaker(); b != (breaker{V: 1, Worktree: f.repo.Worktree, Scope: scopeFull, LastFullOKMS: f.now().UnixMilli(), NoSubmodules: indexName(index)}) {
				t.Fatalf("after a full status that finished: %+v", b)
			}
		})
	}
}

// A hook that finds no submodules names the index that it listed when the trip is recorded or ends,
// also if the listing left the status less time than a trip needs. While the index is the same, hooks
// run full without listing it, and none waits for a try. One that was replaced is listed again, also if
// that happened during the listing, and a submodule in it counts at once (ADR 018).
func TestAnIndexWithoutSubmodulesIsListedOnce(t *testing.T) {
	f := newScopeFixture(t)
	f.warm()
	f.ev.Kind = KindPostTool
	type step struct {
		name string
		git  gitStandIn
		// The index as the hook starts, as it is once it has been listed, and what it lists.
		index, listed int64
		submodules    []string
		calls         []string
		scope         string
		named         int64
	}
	var now step
	name := func(index int64) string { return indexName(gitinfo.IndexID{Size: index}) }
	f.r.IndexID = func(string) (gitinfo.IndexID, error) { return gitinfo.IndexID{Size: now.index}, nil }
	f.r.Gitlinks = func(context.Context, string) ([]string, error) {
		f.hub.note("gitlinks")
		now.index = now.listed
		return now.submodules, nil
	}
	late, short, quick := f.slowGit(tripBudget), f.slowGit(tripBudget/4), f.quickGit(nil)
	for _, now = range []step{
		{"the first trip", late, 1, 1, nil, []string{"status full"}, scopeReduced, 0},
		{"the hook after it", short, 1, 1, nil, []string{"gitlinks", "status full"}, scopeReduced, 1},
		{"a late one", late, 1, 1, nil, []string{"status full"}, scopeReduced, 1},
		{"one after the cooldown", short, 1, 1, nil, []string{"status full"}, scopeReduced, 1},
		{"one that finishes", quick, 1, 1, nil, []string{"status full", "one-call"}, scopeFull, 1},
		{"the next trip", late, 1, 1, nil, []string{"status full"}, scopeReduced, 1},
		{"the hook after that", late, 1, 1, nil, []string{"status full"}, scopeReduced, 1},
		{"an index that is replaced while it is listed", late, 2, 3, nil, []string{"gitlinks", "status full"}, scopeReduced, 2},
		{"the one that replaced it", late, 3, 3, nil, []string{"gitlinks", "status full"}, scopeReduced, 3},
		{"another one, whose status finishes", quick, 4, 4, nil, []string{"gitlinks", "status full", "one-call"}, scopeFull, 4},
		{"a trip with that index", late, 4, 4, nil, []string{"status full"}, scopeReduced, 4},
		{"an index with a submodule", quick, 5, 5, []string{"lib"}, []string{"gitlinks", "status reduced", "scoped one-call"}, scopeReduced, 4},
	} {
		f.at(f.now().Add(time.Second))
		if now.name == "one after the cooldown" {
			f.at(f.now().Add(breakerCap))
		}
		before := len(f.hub.calls())
		f.run(now.git, tripBudget)
		if calls := f.hub.calls()[before:]; !slices.Equal(calls, now.calls) {
			t.Fatalf("%s: calls %v, want %v", now.name, calls, now.calls)
		}
		want := ""
		if now.named != 0 {
			want = name(now.named)
		}
		if b, _ := f.breaker(); b.Scope != now.scope || b.NoSubmodules != want || b.WaitingMS != 0 {
			t.Fatalf("%s: breaker %+v, want scope %q, the index %d and nobody waiting", now.name, b, now.scope, now.named)
		}
	}
}

// The cached no-submodules name identifies an index generation by all its fields.
func TestAChangeToAnyIndexFieldInvalidatesTheNoSubmodulesName(t *testing.T) {
	original := gitinfo.IndexID{File: "1:2", Size: 100, Modified: 3, Changed: 4, Tail: [32]byte{9}}
	file, size, modified, changed, checksum := original, original, original, original, original
	file.File = "1:3"
	size.Size++
	modified.Modified++
	changed.Changed++
	checksum.Tail[31] = 8
	for _, tc := range []struct {
		name  string
		index gitinfo.IndexID
	}{
		{"matching generation", original},
		{"new file", file},
		{"new size", size},
		{"new modification time", modified},
		{"new change time", changed},
		{"new checksum", checksum},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.warm()
			f.reduced(time.Minute)
			b, _ := f.breaker()
			b.NoSubmodules = indexName(original)
			setTestBreaker(t, f.m, f.key(), b)
			f.r.IndexID = func(string) (gitinfo.IndexID, error) { return tc.index, nil }
			f.r.Gitlinks = func(context.Context, string) ([]string, error) {
				f.hub.note("gitlinks")
				return []string{"lib"}, nil
			}

			out, state := f.run(f.quickGit(nil), time.Hour)
			if stage, err := state.snapshot(); err != nil || !isAllow(out) {
				t.Fatalf("%s: %v: %s", stage, err, out.Stdout)
			}
			want := []string{"gitlinks", "status reduced", "scoped one-call"}
			if tc.index == original {
				want = []string{"status full", "one-call"}
			}
			if calls := f.hub.calls(); !slices.Equal(calls, want) {
				t.Fatalf("calls %v, want %v", calls, want)
			}
		})
	}
}

// A hook whose index already has a no-submodules name runs full directly, even when its
// waiting note would otherwise make the hook before a command book a recovery try.
func TestAMatchingNoSubmodulesNameSkipsAnOverdueBooking(t *testing.T) {
	f := newScopeFixture(t)
	f.warm()
	f.reduced(time.Minute)
	index := gitinfo.IndexID{File: "1:2", Size: 4}
	f.r.IndexID = func(string) (gitinfo.IndexID, error) { return index, nil }
	f.r.Gitlinks = func(context.Context, string) ([]string, error) {
		f.hub.note("gitlinks")
		return nil, nil
	}
	b, _ := f.breaker()
	b.NoSubmodules = indexName(index)
	setTestBreaker(t, f.m, f.key(), b)
	f.at(f.now().Add(time.Minute))
	due := f.now()
	f.m.NoteFullDue(f.key(), b, due)
	f.at(due.Add(breakerCap + time.Second))
	waiting, ok := f.breaker()
	if !ok || waiting.WaitingMS != due.UnixMilli() || !waiting.insteadAt(f.now()) {
		t.Fatalf("setup did not record an overdue recovery: %+v", waiting)
	}

	quick := f.quickGit(nil)
	out, state := f.run(func(ctx context.Context, root string, scope gitinfo.Scope, attempt *gitinfo.Attempt) (map[string]string, error) {
		if got, ok := f.m.Breaker(f.key()); !ok || got != b {
			t.Errorf("breaker at git start: %+v, want unchanged %+v", got, b)
		}
		return quick(ctx, root, scope, attempt)
	}, time.Hour)
	if stage, err := state.snapshot(); err != nil || !isAllow(out) {
		t.Fatalf("%s: %v: %s", stage, err, out.Stdout)
	}
	if calls := f.hub.calls(); !slices.Equal(calls, []string{"status full", "one-call"}) {
		t.Fatalf("calls %v, want full status without listing gitlinks", calls)
	}
	if got, ok := f.breaker(); !ok || got.Scope != scopeFull || got.NoSubmodules != b.NoSubmodules {
		t.Fatalf("breaker after full status: %+v, want full with index %q", got, b.NoSubmodules)
	}
}

// A try that finishes in a worktree with submodules leaves no index named as one without
// (ADR 018).
func TestATryThatFinishesNamesNoIndex(t *testing.T) {
	f := newScopeFixture(t)
	f.warm()
	f.reduced(0)
	b, _ := f.breaker()
	b.NoSubmodules = "an earlier index"
	setTestBreaker(f.t, f.m, f.key(), b)
	f.ev.Kind = KindPostTool
	f.run(f.quickGit(nil), time.Hour)
	if b, _ := f.breaker(); b.Scope != scopeFull || b.NoSubmodules != "" {
		t.Fatalf("after the try: %+v", b)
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

// A breaker trip during a command keeps its after snapshot full. With a submodule, the
// full status sees its tracked edit as an edit at the submodule path.
func TestATripDuringACommandKeepsItsFullSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		submodule bool
		claimed   []string
	}{
		{"without submodules", false, []string{"new.txt"}},
		{"with a submodule", true, []string{"new.txt", "submod"}},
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
			if tc.submodule {
				if err := os.WriteFile(filepath.Join(super, "submod", "inner.txt"), []byte("changed\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			setTestBreaker(t, m, worktreeKey(repo), breaker{V: 1, Worktree: repo.Worktree, Scope: scopeReduced, NextFullMS: time.Now().Add(time.Minute).UnixMilli(), CooldownMS: time.Minute.Milliseconds()})
			hook(KindPostTool)
			claimed := claimedIn(t, client, scopeRemote, "")
			slices.Sort(claimed)
			if !slices.Equal(claimed, tc.claimed) {
				t.Fatalf("claimed %v, want %v", claimed, tc.claimed)
			}
		})
	}
}

// claimedIn lists the files claimed in a repository, as another session sees them when it registers.
func claimedIn(t *testing.T, client *hubclient.Client, remote, rootCommit string) (paths []string) {
	t.Helper()
	seen, err := client.RegisterSession(context.Background(), hubclient.SessionRequest{Client: "codex", SessionID: "watcher of " + t.Name(), Host: "testhost", CWD: "/other", Worktree: "/other", RemoteURL: remote, RootCommit: rootCommit})
	if err != nil {
		t.Fatal(err)
	}
	for _, claim := range seen.Claims {
		paths = append(paths, claim.Path)
	}
	return paths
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
	setTestBreaker(h.t, m, worktreeKey(repo), breaker{V: 1, Scope: scopeReduced, NextFullMS: time.Now().Add(time.Minute).UnixMilli()})
}
