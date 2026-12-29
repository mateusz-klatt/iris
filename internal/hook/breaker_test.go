package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

const scopeHubURL = "http://127.0.0.1:7878"

// tripBudget is the reconcile budget of a test about running past it. The fixture's budgets end
// by hand (handTimeout), inside the stand-in that is slow on purpose, so its length only sets the
// deadline that stand-ins and the trip rule measure against; no clock has to reach it.
const tripBudget = 20 * time.Millisecond

// gitStandIn is a Runner's stand-in for git status.
type gitStandIn = func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error)

func occurrences(calls []string, entry string) int {
	n := 0
	for _, c := range calls {
		if c == entry {
			n++
		}
	}
	return n
}

// scopeFixture is a worktree with an index file, a memory, a fixed clock and stand-ins for git
// that answer at once. A test changes only what it is about.
type scopeFixture struct {
	t     *testing.T
	r     Runner
	ev    Event
	m     fileMemory
	repo  gitinfo.Repo
	hub   *scopeHub
	env   map[string]string
	clock atomic.Int64
}

func newScopeFixture(t *testing.T) *scopeFixture {
	t.Helper()
	root := t.TempDir()
	gitDir := filepath.Join(root, ".git")
	if err := os.Mkdir(gitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "index"), []byte("DIRC"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &scopeFixture{
		t:    t,
		repo: gitinfo.Repo{Worktree: root, GitDir: gitDir, CommonDir: gitDir, WorktreeID: "1:2"},
		m:    fileMemory{dir: t.TempDir(), now: time.Now, mono: stands, restrict: func(string) error { return nil }},
		hub:  &scopeHub{generation: 2},
		env:  map[string]string{"IRIS_HUB_URL": scopeHubURL},
	}
	f.clock.Store(time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC).UnixMilli())
	f.r = Runner{
		Hub: f.hub, Memory: f.m,
		Find:     func(string) (gitinfo.Repo, error) { return f.repo, nil },
		Gitlinks: func(context.Context, string) ([]string, error) { return []string{"lib"}, nil },
		IndexID:  func(string) (gitinfo.IndexID, error) { return gitinfo.IndexID{File: "1:2", Size: 4}, nil },
		Now:      f.now,
		Getenv:   func(key string) string { return f.env[key] },
		// A budget ends only where a stand-in runs it out: a loaded runner once spent all 20 ms
		// before the step a test was about.
		shellTimeout: handTimeout,
	}
	f.ev = Event{Client: ClientClaude, Kind: KindPreTool, SessionID: "s", CWD: root, ToolClass: ClassShell}
	return f
}

func setTestBreaker(t *testing.T, m fileMemory, key string, b breaker) {
	t.Helper()
	if err := m.SetBreaker(key, b); err != nil {
		t.Fatalf("set breaker for %q: %v", key, err)
	}
}

// succession turns session_succession on in the fixture's profile. reconcile is called without
// Run, so the fixture takes the profile snapshot that Run would take.
func (f *scopeFixture) succession(t *testing.T) {
	t.Helper()
	if f.env["IRIS_TOKEN_FILE"] == "" {
		f.env["IRIS_TOKEN_FILE"] = tokenFile(t)
	}
	f.r.Getenv = successionProfile(t, f.r.Getenv, true)
	f.r = f.r.withHubProfile()
}

func (f *scopeFixture) now() time.Time { return time.UnixMilli(f.clock.Load()).UTC() }
func (f *scopeFixture) at(t time.Time) { f.clock.Store(t.UnixMilli()) }
func (f *scopeFixture) key() string    { return worktreeKey(f.repo) }
func (f *scopeFixture) breaker() (breaker, bool) {
	b, ok := f.m.Breaker(f.key())
	if b.dueAt(f.now()) {
		b.WaitingMS = f.m.FullDueSince(f.key(), b)
	}
	return b, ok
}

// reducedDue is whether a hook before a command would run reduced in repo now.
func (f *scopeFixture) reducedDue(repo gitinfo.Repo) bool {
	return f.r.reducedDue(context.Background(), Event{Kind: KindPreTool}, repo, &runState{}, &shellRun{}, false)
}

// waiting is the breaker of a reduced worktree whose cooldown is over, and where hooks have found the
// full status due for d.
func (f *scopeFixture) waiting(d time.Duration) breaker {
	f.reduced(0)
	b, _ := f.breaker()
	b.WaitingMS = f.now().Add(-d).UnixMilli()
	setTestBreaker(f.t, f.m, f.key(), b)
	return b
}

// budget is the context that holds the budget of the next reconcile, once that has started.
func (f *scopeFixture) budget() *context.Context {
	ctx := new(context.Context)
	f.r.shellTimeout = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		budget, cancel := handTimeout(parent, d)
		*ctx = budget
		return budget, cancel
	}
	return ctx
}

// reduced gives the worktree the breaker a trip with this cooldown would have left now.
func (f *scopeFixture) reduced(cooldown time.Duration) {
	now := f.now()
	setTestBreaker(f.t, f.m, f.key(), breaker{V: 1, Worktree: f.repo.Worktree, Scope: scopeReduced, Reason: "tripped", TrippedMS: now.UnixMilli(), NextFullMS: now.Add(cooldown).UnixMilli(), CooldownMS: cooldown.Milliseconds()})
}

// warm is a hook that has already heard this hub say it takes reduced snapshots.
func (f *scopeFixture) warm() { f.m.SetCapable(scopeHubURL, true) }

func TestReducedShellUsesTheConfiguredHost(t *testing.T) {
	for _, host := range []string{"logical-host", "private invalid host"} {
		t.Run(host, func(t *testing.T) {
			f := newScopeFixture(t)
			f.env["IRIS_TOKEN_FILE"] = tokenFile(t)
			f.reduced(time.Minute)
			f.warm()
			var calls []string
			cfg := hubclient.EnvConfig{Getenv: f.r.Getenv, ReadFile: func(path string) ([]byte, error) {
				if filepath.Base(path) == "client.json" {
					return []byte(`{"host_id":` + quote(host) + `}`), nil
				}
				return os.ReadFile(path)
			}}
			transport := restoreTransport(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.URL.Path)
				var got hubclient.ScopedSessionRequest
				if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
					t.Errorf("decode scoped request: %v", err)
				}
				if got.Host != host || got.Scope.Mode != "dirty" {
					t.Errorf("unexpected host or scope: %+v", got)
				}
				const body = `{"error":{"code":"unauthorized","details":{"reason":"execution_unavailable"}}}`
				return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			r := f.r
			r.Hub = &hubclient.Client{Config: cfg, HTTP: &http.Client{Transport: transport}}
			r.ClientName, r.EventName = "claude", "PreToolUse"
			r.Stdin = strings.NewReader(`{"session_id":"s","cwd":` + quote(f.repo.Worktree) + `,"tool_name":"Bash","tool_input":{"command":"true"}}`)
			r.Status = f.quickGit(map[string]string{})
			r.after, r.logAfter = never, never
			out := r.Run()
			wantCalls, wantFailure := []string{"/v1/shell/scoped"}, failExecutionUnavailable
			if host == "private invalid host" {
				wantCalls, wantFailure = nil, hubclient.ErrInvalidHostID.Error()
			}
			if out.Exit != 0 || !strings.Contains(string(out.Stdout), "iris doctor") || denied(ClientClaude, out) || !slices.Equal(calls, wantCalls) {
				t.Fatalf("output %+v, requests %v, want %v", out, calls, wantCalls)
			}
			if got := waitForFailure(t, f.env["IRIS_TOKEN_FILE"]); got.Error != wantFailure {
				t.Errorf("failure %q, want %q", got.Error, wantFailure)
			}
		})
	}
}

func (f *scopeFixture) run(git gitStandIn, budget time.Duration) (Output, *runState) {
	return f.runIn(context.Background(), git, budget)
}

func (f *scopeFixture) runIn(ctx context.Context, git gitStandIn, budget time.Duration) (Output, *runState) {
	r := f.r
	r.Status, r.ShellDeadline = git, budget
	state := &runState{}
	return r.reconcile(ctx, f.ev, state), state
}

// quickGit is a git status that finishes at once with the given entries.
func (f *scopeFixture) quickGit(entries map[string]string) gitStandIn {
	return func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
		f.hub.note(statusEntry(scope))
		a.Begin(ctx, time.Now())
		return entries, nil
	}
}

// slowGit is a git status that started with left of the budget and is still running when the
// deadline passes, which it runs out itself.
func (f *scopeFixture) slowGit(left time.Duration) gitStandIn {
	return func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
		f.hub.note(statusEntry(scope))
		deadline, _ := ctx.Deadline()
		a.Begin(ctx, deadline.Add(-left))
		passDeadline(ctx)
		<-ctx.Done()
		return nil, ctx.Err()
	}
}

// trying is a git status that finishes at once in reduced scope, with the given entries, and runs
// full in full scope.
func (f *scopeFixture) trying(entries map[string]string, full gitStandIn) gitStandIn {
	return func(ctx context.Context, root string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
		if scope == gitinfo.FullScope {
			return full(ctx, root, scope, a)
		}
		return f.quickGit(entries)(ctx, root, scope, a)
	}
}

// waitFor waits for done. A hook that is broken could make a test wait for ever, so after a minute
// the test ends and says what it was waiting for.
func waitFor(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatalf("a minute passed without %s", what)
	}
}

// plainMemory keeps session proofs only, as a Memory without a scope memory does.
type plainMemory struct{}

func (plainMemory) RecallGeneration(string, string) (int, error) { return 0, nil }
func (plainMemory) Remember(string, string, int)                 {}
func (plainMemory) Forget(string, string, int)                   {}

// A trip needs git to be the slow part: a full status that started with at least half the
// budget left, had not passed the output cap, and was still running when the reconcile's own
// deadline passed, its parent not cancelled (ADR 018). Every run takes one status at most.
func TestABreakerTripsOnlyWhenGitWasTheSlowPart(t *testing.T) {
	waits := func(f *scopeFixture, begin, capped bool) gitStandIn {
		return func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
			f.hub.note(statusEntry(scope))
			if begin {
				a.Begin(ctx, time.Now())
			}
			if capped {
				a.Cap()
			}
			passDeadline(ctx)
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	// git is given the reconcile's parent and the parent's cancel, for the cases that end it.
	type standIn = func(f *scopeFixture, parent context.Context, cancel context.CancelFunc) gitStandIn
	slow := func(left time.Duration) standIn {
		return func(f *scopeFixture, _ context.Context, _ context.CancelFunc) gitStandIn { return f.slowGit(left) }
	}
	waiting := func(begin, capped bool) standIn {
		return func(f *scopeFixture, _ context.Context, _ context.CancelFunc) gitStandIn {
			return waits(f, begin, capped)
		}
	}
	cases := []struct {
		name    string
		git     standIn
		parent  time.Duration // a deadline of the reconcile's parent, if any
		budget  time.Duration
		slowHub bool
		plain   bool // the hook keeps no scope memory
		trips   bool
	}{
		{name: "git still running with the whole budget its own", git: slow(tripBudget), budget: tripBudget, trips: true},
		{name: "git started with half the budget left", git: slow(tripBudget / 2), budget: tripBudget, trips: true},
		{name: "git started with less than half left", git: slow(tripBudget/2 - time.Nanosecond), budget: tripBudget},
		{name: "git never started", git: waiting(false, false), budget: tripBudget},
		{name: "git passed the output cap", git: waiting(true, true), budget: tripBudget},
		{name: "git ended while the hook was still in shell status", git: func(f *scopeFixture, _ context.Context, _ context.CancelFunc) gitStandIn {
			return func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				f.hub.note(statusEntry(scope))
				deadline, _ := ctx.Deadline()
				a.Begin(ctx, deadline.Add(-tripBudget))
				a.End()
				passDeadline(ctx)
				return nil, ctx.Err()
			}
		}, budget: tripBudget},
		{name: "git failed in time", git: func(f *scopeFixture, _ context.Context, _ context.CancelFunc) gitStandIn {
			return func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				f.hub.note(statusEntry(scope))
				a.Begin(ctx, time.Now())
				return nil, errors.New("git failed")
			}
		}, budget: time.Hour},
		{name: "the hub was the slow part", git: func(f *scopeFixture, _ context.Context, _ context.CancelFunc) gitStandIn {
			return f.quickGit(nil)
		}, budget: tripBudget, slowHub: true},
		{name: "the hook cancelled the reconcile", git: func(f *scopeFixture, _ context.Context, cancel context.CancelFunc) gitStandIn {
			return func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				f.hub.note(statusEntry(scope))
				a.Begin(ctx, time.Now())
				cancel()
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, budget: tripBudget},
		// git is still running with the whole of the parent's budget, the earlier deadline, when
		// that deadline passes: the parent's, not the reconcile's own.
		{name: "a parent deadline ended the reconcile", git: func(f *scopeFixture, parent context.Context, _ context.CancelFunc) gitStandIn {
			return func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				f.hub.note(statusEntry(scope))
				deadline, _ := ctx.Deadline()
				a.Begin(ctx, deadline.Add(-tripBudget))
				passDeadline(parent)
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, parent: tripBudget, budget: time.Hour},
		{name: "the hook keeps no scope memory", git: slow(tripBudget), budget: tripBudget, plain: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.hub.waitOneCall = tc.slowHub
			if tc.plain {
				f.r.Memory = plainMemory{}
			}
			parent, cancel := context.WithCancel(context.Background())
			if tc.parent > 0 {
				parent, cancel = handTimeout(context.Background(), tc.parent)
			}
			defer cancel()
			out, state := f.runIn(parent, tc.git(f, parent, cancel), tc.budget)
			if !isAllow(out) {
				t.Fatalf("%s", out.Stdout)
			}
			if statuses := occurrences(f.hub.calls(), "status full"); statuses != 1 {
				t.Fatalf("%d statuses: %v", statuses, f.hub.calls())
			}
			b, tripped := f.breaker()
			if tripped != tc.trips {
				t.Fatalf("tripped %t: %+v", tripped, b)
			}
			if !tc.trips {
				return
			}
			now := f.now().UnixMilli()
			want := breaker{V: 1, Worktree: f.repo.Worktree, Scope: scopeReduced, Reason: "a full git status passed its 20ms budget", TrippedMS: now, NextFullMS: now + time.Minute.Milliseconds(), CooldownMS: time.Minute.Milliseconds()}
			if b != want {
				t.Fatalf("breaker %+v, want %+v", b, want)
			}
			if stage, err := state.snapshot(); stage != "shell status" || failureText(err) != shellOverBudget {
				t.Fatalf("stage %q: %v", stage, err)
			}
		})
	}
}

// A trip starts a cooldown of a minute. Each try that doesn't finish doubles it, up to ten minutes,
// and costs no snapshot: the reduced one of the same command was sent before it, and nothing is
// recorded as a failure. A try that finishes returns the worktree to full scope and records when.
// The next trip starts from a minute again (ADR 018 decision 4).
func TestCooldownsDoubleToTheCapAndAFullSuccessResets(t *testing.T) {
	f := newScopeFixture(t)
	f.warm()
	f.ev.Kind = KindPostTool
	// command is one hook after a command, and the calls it made.
	command := func(full gitStandIn, budget time.Duration) []string {
		t.Helper()
		before := len(f.hub.calls())
		out, state := f.run(f.trying(map[string]string{"a.txt": "??"}, full), budget)
		if _, err := state.snapshot(); !isAllow(out) || err != nil {
			t.Fatalf("%v: %s", err, out.Stdout)
		}
		return f.hub.calls()[before:]
	}
	reduced := []string{"status reduced", "scoped one-call"}
	tried := []string{"status reduced", "scoped one-call", "status full"}

	f.run(f.slowGit(tripBudget), tripBudget)
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		b, ok := f.breaker()
		if !ok || b.Scope != scopeReduced || b.CooldownMS != want.Milliseconds() || b.NextFullMS != f.now().Add(want).UnixMilli() {
			t.Fatalf("want a cooldown of %v: %+v", want, b)
		}
		f.at(time.UnixMilli(b.NextFullMS - 1))
		if calls := command(f.slowGit(time.Hour), time.Hour); !slices.Equal(calls, reduced) {
			t.Fatalf("within a cooldown of %v: %v", want, calls)
		}
		f.at(time.UnixMilli(b.NextFullMS))
		if calls := command(f.slowGit(time.Hour), time.Hour); !slices.Equal(calls, tried) {
			t.Fatalf("at the end of a cooldown of %v: %v", want, calls)
		}
	}
	b, _ := f.breaker()
	if b.Reason != "a full git status passed its 20ms budget" || !f.reducedDue(f.repo) {
		t.Fatalf("after the tries: %+v", b)
	}

	succeeded := time.UnixMilli(b.NextFullMS)
	f.at(succeeded)
	if calls := command(f.quickGit(nil), time.Hour); !slices.Equal(calls, tried) {
		t.Fatalf("a try that finishes: %v", calls)
	}
	if b, ok := f.breaker(); !ok || b != (breaker{V: 1, Worktree: f.repo.Worktree, Scope: scopeFull, LastFullOKMS: succeeded.UnixMilli()}) {
		t.Fatalf("after a full success: %+v", b)
	}
	if calls := command(f.quickGit(nil), time.Hour); !slices.Equal(calls, []string{"status full", "one-call"}) {
		t.Fatalf("the hook after a try that finished: %v", calls)
	}
	f.at(succeeded.Add(time.Hour))
	f.run(f.slowGit(tripBudget), tripBudget)
	if b, _ := f.breaker(); b.CooldownMS != time.Minute.Milliseconds() || b.LastFullOKMS != succeeded.UnixMilli() {
		t.Fatalf("the trip after a success: %+v", b)
	}
}

// A try needs a command that has run, a cooldown that is over, and half of the budget. Without one
// of them the hook runs no full status, so the try stays due, and a hook after a command notes since
// when that has been so. A hook that already ran a full status makes no second one (ADR 018 decision 4).
func TestATryIsMadeOnlyWhereItCostsNoSnapshot(t *testing.T) {
	const half = time.Hour/2 + tryReserve // what the hook's own deadline has to leave
	const untouched, booked, waiting = "untouched", "booked", "waiting"
	sent, tried := []string{"status reduced", "scoped one-call"}, []string{"status reduced", "scoped one-call", "status full"}
	cases := []struct {
		name  string
		setup func(*scopeFixture)
		own   time.Duration // what is left of the hook's own deadline, if it has one
		calls []string
		want  string // what became of the breaker
	}{
		{name: "after a command", calls: tried, want: booked},
		{name: "after a command that failed", setup: func(f *scopeFixture) { f.ev.Kind = KindPostToolFailure }, calls: tried, want: booked},
		{name: "before a command", setup: func(f *scopeFixture) { f.ev.Kind = KindPreTool }, calls: sent, want: untouched},
		{name: "within the cooldown", setup: func(f *scopeFixture) { f.reduced(time.Millisecond) }, calls: sent, want: untouched},
		{name: "more than half of the budget left", own: half + time.Minute, calls: tried, want: booked},
		{name: "less than half of the budget left", own: half - time.Minute, calls: sent, want: waiting},
		{name: "less than half of the budget left, though the hook itself has more", setup: func(f *scopeFixture) {
			f.r.shellTimeout = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
				return handTimeout(parent, d/2-time.Minute)
			}
		}, own: 2 * time.Hour, calls: sent, want: waiting},
		{name: "less than half of the budget left, as for a hook before it", setup: func(f *scopeFixture) { f.waiting(time.Minute) }, own: half - time.Minute, calls: sent, want: untouched},
		{name: "less than half of the budget left, as for all hooks for ten minutes", setup: func(f *scopeFixture) { f.waiting(breakerCap) }, own: half - time.Minute, calls: sent, want: untouched},
		{name: "enough time at last", setup: func(f *scopeFixture) { f.waiting(breakerCap) }, calls: tried, want: booked},
		{name: "less than half of the budget left, and a hook before it whose clock was ahead", setup: func(f *scopeFixture) { f.waiting(-time.Hour) }, own: half - time.Minute, calls: sent, want: waiting},
		// Without this try a worktree with too many submodules would never get out of reduced scope.
		{name: "a snapshot that could not be taken", setup: func(f *scopeFixture) {
			f.r.Gitlinks = func(context.Context, string) ([]string, error) { return nil, errors.New("too many") }
		}, calls: []string{"status full"}, want: booked},
		{name: "a full status that ran for a hub without reduced snapshots", setup: func(f *scopeFixture) {
			f.m.SetCapable(scopeHubURL, false)
			f.hub.incapable = true
		}, calls: []string{"register", "status full"}, want: waiting},
		// Without a token file there is no folder for breakers.
		{name: "outside a repository, and no place for a breaker", setup: func(f *scopeFixture) {
			f.r.Memory = plainMemory{}
			f.r.Find = func(string) (gitinfo.Repo, error) { return gitinfo.Repo{}, gitinfo.ErrNotRepo }
		}, want: untouched},
		{name: "the reduced reconcile took the budget", setup: func(f *scopeFixture) { f.hub.waitScoped = true }, calls: sent, want: waiting},
		{name: "it took the budget before a command", setup: func(f *scopeFixture) {
			f.ev.Kind, f.hub.waitScoped = KindPreTool, true
		}, calls: sent, want: untouched},
		{name: "it took the budget within the cooldown", setup: func(f *scopeFixture) {
			f.reduced(time.Millisecond)
			f.hub.waitScoped = true
		}, calls: sent, want: untouched},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.warm()
			f.reduced(0)
			f.ev.Kind = KindPostTool
			if tc.setup != nil {
				tc.setup(f)
			}
			before, _ := f.breaker()
			parent, cancel := context.WithCancel(context.Background())
			if tc.own > 0 {
				parent, cancel = handTimeout(context.Background(), tc.own)
			}
			defer cancel()
			failing := func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				f.hub.note(statusEntry(scope))
				a.Begin(ctx, time.Now())
				return nil, errors.New("git failed")
			}
			git := f.trying(nil, failing)
			if f.hub.waitScoped && tc.want == waiting {
				// Exhaust the budget only after the note has been written.
				m := notedMemory{fileMemory: f.m, noted: make(chan struct{})}
				f.r.Memory = m
				git = func(ctx context.Context, root string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
					waitFor(t, m.noted, "the note")
					return f.quickGit(nil)(ctx, root, scope, a)
				}
			}
			out, state := f.runIn(parent, git, time.Hour)
			if seen := state.observations(); !isAllow(out) || len(seen) != 0 {
				t.Fatalf("%s, observed %v", out.Stdout, seen)
			}
			if calls := f.hub.calls(); !slices.Equal(calls, tc.calls) {
				t.Fatalf("calls %v, want %v", calls, tc.calls)
			}
			want := before
			switch tc.want {
			case booked:
				want.CooldownMS, want.NextFullMS, want.WaitingMS = time.Minute.Milliseconds(), f.now().Add(time.Minute).UnixMilli(), 0
			case waiting:
				want.WaitingMS = f.now().UnixMilli()
			}
			if after, _ := f.breaker(); after != want {
				t.Fatalf("breaker %+v, want it %s: %+v", after, tc.want, want)
			}
		})
	}
}

// The try is booked before it starts, so a hook beside it finds a longer cooldown and doesn't try.
// A hook that finds the try booked by another one, while its own snapshot was under way, doesn't
// try either (ADR 018 decision 4).
func TestATryIsBookedBeforeItStarts(t *testing.T) {
	t.Run("a hook beside the try", func(t *testing.T) {
		f := newScopeFixture(t)
		f.warm()
		f.reduced(0)
		f.ev.Kind = KindPostTool
		f.run(f.trying(nil, func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
			f.hub.note("the try starts")
			f.run(f.trying(nil, f.quickGit(nil)), time.Hour)
			f.hub.note("the try ends")
			return nil, errors.New("git failed")
		}), time.Hour)
		if calls := f.hub.calls(); !slices.Equal(calls, []string{"status reduced", "scoped one-call", "the try starts", "status reduced", "scoped one-call", "the try ends"}) {
			t.Fatalf("calls %v", calls)
		}
	})
	t.Run("a hook that started before the try", func(t *testing.T) {
		f := newScopeFixture(t)
		f.warm()
		f.waiting(time.Minute)
		f.ev.Kind = KindPostTool
		f.run(func(ctx context.Context, root string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
			f.reduced(time.Minute)
			return f.quickGit(nil)(ctx, root, scope, a)
		}, time.Hour)
		if calls := f.hub.calls(); !slices.Equal(calls, []string{"status reduced", "scoped one-call"}) {
			t.Fatalf("calls %v", calls)
		}
	})
}

func TestAnUnwritableBreakerDoesNotStartAFullTry(t *testing.T) {
	for _, kind := range []Kind{KindPreTool, KindPostTool} {
		t.Run(string(kind), func(t *testing.T) {
			f := newScopeFixture(t)
			f.warm()
			before := f.waiting(breakerCap)
			f.ev.Kind = kind
			f.hub.message = "Shell edit detected."
			m := f.m
			m.restrict = func(string) error { return os.ErrPermission }
			f.r.Memory = m
			for range 2 {
				out, _ := f.run(f.quickGit(nil), time.Hour)
				if out.Exit != 0 {
					t.Fatalf("reduced answer: %#v", out)
				}
			}
			want := []string{"status reduced", "scoped one-call", "status reduced", "scoped one-call"}
			if calls := f.hub.calls(); !slices.Equal(calls, want) {
				t.Fatalf("calls %v, want %v", calls, want)
			}
			if b, _ := f.breaker(); b != before {
				t.Fatalf("breaker %+v, want %+v", b, before)
			}
		})
	}
}

// A full status that runs in place of a reduced one is booked before it starts, too. So however it
// fails, it was the only one, and the hooks after it run reduced again until the longer cooldown is
// over. A hook that runs full because its environment names another index books nothing here (ADR 018
// decision 4).
func TestAFullStatusInPlaceOfAReducedOneRunsOnce(t *testing.T) {
	for name, fail := range map[string]func(*scopeFixture) gitStandIn{
		"git fails": func(*scopeFixture) gitStandIn {
			return func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
				return nil, errors.New("git failed")
			}
		},
		"its output is over the cap": func(*scopeFixture) gitStandIn {
			return func(ctx context.Context, _ string, _ gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				a.Begin(ctx, time.Now())
				a.Cap()
				return nil, gitinfo.ErrStatusTooLarge
			}
		},
		"it runs past the budget":                func(f *scopeFixture) gitStandIn { return f.slowGit(tripBudget) },
		"it started too late to count as a trip": func(f *scopeFixture) gitStandIn { return f.slowGit(tripBudget / 4) },
		"it ends by itself after the budget": func(f *scopeFixture) gitStandIn {
			return func(ctx context.Context, root string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				_, _ = f.slowGit(tripBudget/4)(ctx, root, scope, a)
				return nil, nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.warm()
			before := f.waiting(breakerCap)
			f.env["GIT_INDEX_FILE"] = "/elsewhere"
			f.run(func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
				return nil, errors.New("no such index")
			}, tripBudget)
			delete(f.env, "GIT_INDEX_FILE")
			if b, _ := f.breaker(); b != before {
				t.Fatalf("a hook with another index: %+v", b)
			}
			// The clock moves on whenever the hook looks at it, as a real one can.
			f.r.Now = func() time.Time { return time.UnixMilli(f.clock.Add(1)).UTC() }
			started := f.now()

			var during breaker
			finished := make(chan struct{})
			f.r.shellFinished = finished
			f.run(func(ctx context.Context, root string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				during, _ = f.breaker()
				if scope != gitinfo.FullScope {
					t.Errorf("the hook ran a status in scope %v", scope)
				}
				return fail(f)(ctx, root, scope, a)
			}, tripBudget)
			waitFor(t, finished, "the end of the full status")
			f.r.shellFinished = nil
			want := before
			want.WaitingMS, want.CooldownMS, want.NextFullMS = 0, time.Minute.Milliseconds(), during.NextFullMS
			if booked := time.UnixMilli(during.NextFullMS).Add(-time.Minute); during != want || booked.Before(started) || booked.After(f.now()) {
				t.Fatalf("booked %+v, want %+v", during, want)
			}
			if after, _ := f.breaker(); after != during {
				t.Fatalf("breaker %+v, then %+v", during, after)
			}
			seen := len(f.hub.calls())
			f.run(f.trying(nil, f.quickGit(nil)), tripBudget)
			if calls := f.hub.calls()[seen:]; !slices.Equal(calls, []string{"status reduced", "scoped one-call"}) {
				t.Fatalf("the hook after it: %v", calls)
			}
		})
	}
}

// A hook that has to end has no time for a try. It books none, so the next hook can make it (ADR 018
// decision 4).
func TestAHookThatHasToEndBooksNoTry(t *testing.T) {
	f := newScopeFixture(t)
	f.reduced(0)
	f.ev.Kind = KindPostTool
	before, _ := f.breaker()
	ctx, end := context.WithTimeout(context.Background(), time.Hour)
	end()
	run := &shellRun{}
	run.setRepo(f.repo)
	f.r.Status = f.quickGit(nil)
	f.r.tryFull(context.Background(), ctx, time.Hour, f.ev, &runState{}, run)
	if after, _ := f.breaker(); after != before || len(f.hub.calls()) != 0 {
		t.Fatalf("breaker %+v, then %+v, calls %v", before, after, f.hub.calls())
	}
}

// Git gets the rest of the reconcile's budget for a try, and never the end of the hook's own
// deadline, so that it is gone when the hook ends (ADR 018).
func TestATryLeavesTheHookTimeToAnswer(t *testing.T) {
	for _, own := range []time.Duration{50 * time.Minute, 2 * time.Hour} {
		t.Run(own.String(), func(t *testing.T) {
			f := newScopeFixture(t)
			f.warm()
			f.reduced(0)
			f.ev.Kind = KindPostTool
			parent, cancel := handTimeout(context.Background(), own)
			defer cancel()
			var budget context.Context
			f.r.shellTimeout = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
				ctx, cancel := handTimeout(parent, d)
				budget = ctx
				return ctx, cancel
			}
			var got time.Time
			f.runIn(parent, f.trying(nil, func(ctx context.Context, _ string, _ gitinfo.Scope, _ *gitinfo.Attempt) (map[string]string, error) {
				got, _ = ctx.Deadline()
				return nil, nil
			}), time.Hour)
			want, _ := budget.Deadline()
			if own < time.Hour {
				last, _ := parent.Deadline()
				want = last.Add(-tryReserve)
			}
			if !got.Equal(want) {
				t.Fatalf("git had to end at %v, want %v", got, want)
			}
		})
	}
}

type tryScopeMemory struct {
	plainMemory
	kept breaker
}

func (*tryScopeMemory) Capable(string) bool              { return true }
func (*tryScopeMemory) SetCapable(string, bool)          {}
func (m *tryScopeMemory) Breaker(string) (breaker, bool) { return m.kept, true }
func (m *tryScopeMemory) SetBreaker(_ string, b breaker) error {
	m.kept = b
	return nil
}
func (*tryScopeMemory) FullDueSince(_ string, b breaker) int64 { return b.WaitingMS }
func (m *tryScopeMemory) NoteFullDue(_ string, _ breaker, at time.Time) {
	m.kept.WaitingMS = at.UnixMilli()
}

// The deadline stops the git of a try, and the hook waits until it is gone: the hook's process ends
// right after, and a kill that is still to come would be lost with it. A git that ends by itself just
// then came too late to say that a full status fits (ADR 018).
func TestAHookWaitsForTheGitOfItsTry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const message = "Shell edit detected."
		repo := gitinfo.Repo{Worktree: "repo", GitDir: "repo/.git"}
		memory := &tryScopeMemory{kept: breaker{Scope: scopeReduced, NextFullMS: time.Now().UnixMilli()}}
		hub := &scopeHub{generation: 2, message: message}
		ev := Event{Client: ClientClaude, Kind: KindPostTool, SessionID: "s", CWD: repo.Worktree, ToolClass: ClassShell}
		expired, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
		r := Runner{
			Hub: hub, Memory: memory, ShellDeadline: time.Hour, shellTimeout: handTimeout,
			Find:      func(string) (gitinfo.Repo, error) { return repo, nil },
			Gitlinks:  func(context.Context, string) ([]string, error) { return []string{"lib"}, nil },
			IndexID:   func(string) (gitinfo.IndexID, error) { return gitinfo.IndexID{File: "1:2", Size: 4}, nil },
			statIndex: func(string) (os.FileInfo, error) { return nil, nil },
			Host:      func() string { return "testhost" },
			Ancestor:  func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			Getenv:    func(string) string { return "" },
			Status: func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				hub.note(statusEntry(scope))
				a.Begin(ctx, time.Now())
				if scope == gitinfo.FullScope {
					passDeadline(ctx)
					close(expired)
					<-release
				}
				return nil, nil
			},
		}
		state := &runState{}
		var out Output
		go func() {
			out = r.reconcile(context.Background(), ev, state)
			close(returned)
		}()
		select {
		case <-expired:
		case <-returned:
		}
		// Let every runnable goroutine proceed while git is still held at the end of its budget.
		synctest.Wait()
		select {
		case <-returned:
			t.Error("the hook returned while its git was still there")
		default:
		}
		close(release)
		<-returned
		synctest.Wait()
		if _, err := state.snapshot(); err != nil || !strings.Contains(string(out.Stdout), message) {
			t.Fatalf("reduced reconcile: %v, output %q", err, out.Stdout)
		}
		if got := hub.calls(); !slices.Equal(got, []string{"status reduced", "scoped one-call", "status full"}) {
			t.Fatalf("reduced reconcile and try: %v", got)
		}
		if b := memory.kept; b.Scope != scopeReduced || b.CooldownMS != time.Minute.Milliseconds() {
			t.Fatalf("a status that ended too late: %+v", b)
		}
	})
}

// Whatever a hook still does for the worktree's scope, it gives the hub's answer at its own deadline
// and records no failure, also where that work stalls (ADR 018, D3).
func TestAStallLosesNoAnswer(t *testing.T) {
	for _, stalls := range []string{"the note", "the booking", "git"} {
		t.Run(stalls, func(t *testing.T) {
			f := newScopeFixture(t)
			f.warm()
			f.reduced(0)
			want, _ := f.breaker()
			want.WaitingMS = f.now().UnixMilli()
			if stalls != "the note" {
				// This hook has no time left after a booking that stalled, so it puts the breaker back.
				want = f.waiting(time.Minute)
			}
			f.hub.message = "Shell edit detected."
			f.env["IRIS_TOKEN_FILE"] = tokenFile(t)
			entered, release, finished := make(chan time.Time), make(chan struct{}), make(chan struct{})
			wrote := make(chan struct{})
			goOn := sync.OnceFunc(func() { close(release) })
			defer goOn()
			r := f.r
			r.ClientName, r.EventName = "claude", "PostToolUse"
			r.Stdin = strings.NewReader(fmt.Sprintf(`{"session_id":"s","cwd":%q,"tool_name":"Bash","tool_input":{"command":"make"},"tool_response":{}}`, f.repo.Worktree))
			r.Status, r.ShellDeadline = f.trying(nil, f.quickGit(nil)), time.Hour
			if stalls == "git" {
				want = want.booked(f.now())
				r.Status = f.trying(nil, func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
					entered <- time.Now()
					<-release
					return nil, errors.New("git failed")
				})
			} else {
				r.Memory = &stallMemory{fileMemory: f.m, entered: entered, release: release, wrote: wrote}
			}
			// The hook's own deadline fires once the hub has answered and the stall has begun.
			answered, deadline := make(chan struct{}), make(chan time.Time, 1)
			r.shellFinished, r.runFinished = answered, finished
			r.after = func(time.Duration) <-chan time.Time { return deadline }
			go func() {
				select {
				case now := <-entered:
					<-answered
					deadline <- now
				case <-t.Context().Done():
				}
			}()
			var out Output
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				out = r.Run()
			}()
			waitFor(t, returned, "the hook's answer")
			if out.Exit != 0 || !strings.Contains(string(out.Stdout), "Shell edit detected.") {
				t.Fatalf("%#v", out)
			}
			if failures, err := ReadRecentFailures(f.env["IRIS_TOKEN_FILE"], 10); err != nil || len(failures) != 0 {
				t.Fatalf("recorded %+v: %v", failures, err)
			}
			goOn()
			waitFor(t, finished, "the end of the hook's work")
			if stalls == "the note" {
				waitFor(t, wrote, "the note being written")
			}
			if b, _ := f.breaker(); b != want {
				t.Fatalf("breaker %+v, want %+v", b, want)
			}
		})
	}
}

// The hook notes since when a full status is due beside its reduced reconcile, so a slow disk holds
// neither the snapshot nor the hub's answer, even if that comes together with the end of the budget
// (ADR 018).
func TestASlowNoteHoldsNoSnapshot(t *testing.T) {
	f := newScopeFixture(t)
	f.warm()
	f.reduced(0)
	want, _ := f.breaker()
	want.WaitingMS = f.now().UnixMilli()
	f.ev.Kind = KindPostTool
	f.hub.message = "Shell edit detected."
	entered, release, answered := make(chan time.Time), make(chan struct{}), make(chan struct{})
	wrote := make(chan struct{})
	goOn := sync.OnceFunc(func() { close(release) })
	defer goOn()
	f.r.Memory = &stallMemory{fileMemory: f.m, entered: entered, release: release, wrote: wrote}
	f.r.shellFinished = answered
	budget := f.budget()
	var out Output
	var state *runState
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		out, state = f.run(f.quickGit(nil), time.Hour)
	}()
	select {
	case <-entered:
	case <-time.After(time.Minute):
		t.Fatal("a minute passed without a note")
	}
	waitFor(t, answered, "the hub's answer")
	passDeadline(*budget)
	waitFor(t, returned, "the end of the hook")
	goOn()
	waitFor(t, wrote, "the delayed note")
	if _, err := state.snapshot(); err != nil || !strings.Contains(string(out.Stdout), "Shell edit detected.") {
		t.Fatalf("%v: %s", err, out.Stdout)
	}
	if calls := f.hub.calls(); !slices.Equal(calls, []string{"status reduced", "scoped one-call"}) {
		t.Fatalf("calls %v", calls)
	}
	if b, _ := f.breaker(); b != want {
		t.Fatalf("breaker %+v, want %+v", b, want)
	}
}

func TestALateDueNoteCannotUndoAFullSuccess(t *testing.T) {
	f := newScopeFixture(t)
	f.reduced(0)
	f.hub.incapable = true
	entered, release, returned := make(chan time.Time, 1), make(chan struct{}), make(chan struct{})
	goOn := sync.OnceFunc(func() { close(release) })
	defer goOn()
	slow := f.r
	slow.Memory = &stallMemory{fileMemory: f.m, entered: entered, release: release, wrote: make(chan struct{})}
	slow.ShellDeadline = time.Hour
	slow.Status = func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
		return nil, errors.New("git failed")
	}
	after := f.ev
	after.Kind = KindPostTool
	go func() {
		defer close(returned)
		slow.reconcile(context.Background(), after, &runState{})
	}()
	select {
	case <-entered:
	case <-time.After(time.Minute):
		t.Fatal("the after hook did not write a due note")
	}

	f.run(f.quickGit(nil), time.Hour)
	want := breaker{V: 1, Worktree: f.repo.Worktree, Scope: scopeFull, LastFullOKMS: f.now().UnixMilli()}
	if b, _ := f.breaker(); b != want {
		t.Fatalf("full status did not end the trip: %+v", b)
	}
	goOn()
	waitFor(t, returned, "the hook with the delayed note")
	if b, _ := f.breaker(); b != want {
		t.Fatalf("the old note replaced the reset: %+v", b)
	}
	before := len(f.hub.calls())
	f.run(f.quickGit(nil), time.Hour)
	if calls := f.hub.calls()[before:]; !slices.Equal(calls, []string{"status full", "one-call"}) {
		t.Fatalf("the next hook made another recovery attempt: %v", calls)
	}

	f.at(f.now().Add(time.Minute))
	f.reduced(0)
	if b, _ := f.breaker(); b.WaitingMS != 0 {
		t.Fatalf("the new trip inherited the old due note: %+v", b)
	}
}

type panickingNoteMemory struct{ fileMemory }

func (panickingNoteMemory) NoteFullDue(string, breaker, time.Time) { panic("note failed") }

func TestAPanickingDueNoteKeepsTheShellAnswer(t *testing.T) {
	f := newScopeFixture(t)
	f.reduced(0)
	f.warm()
	f.ev.Kind = KindPostTool
	f.hub.message = "Shell edit detected."
	f.r.Memory = panickingNoteMemory{f.m}
	parent, cancel := handTimeout(t.Context(), tryReserve)
	defer cancel()
	out, state := f.runIn(parent, f.quickGit(nil), time.Hour)
	if !strings.Contains(string(out.Stdout), f.hub.message) || out.Exit != 0 {
		t.Fatalf("reduced answer: %#v", out)
	}
	if got := state.observations(); !slices.Equal(got, []string{string(failPanicShell)}) {
		t.Fatalf("observations: %v", got)
	}
}

// A hook whose budget ended before it chose a scope leaves no note: nobody waits for one any more.
func TestAHookThatIsLateToChooseLeavesNoNote(t *testing.T) {
	f := newScopeFixture(t)
	f.warm()
	f.reduced(0)
	before, _ := f.breaker()
	f.ev.Kind = KindPostTool
	budget, release, returned, finished := f.budget(), make(chan struct{}), make(chan struct{}), make(chan struct{})
	goOn := sync.OnceFunc(func() { close(release) })
	defer goOn()
	f.r.Find = func(string) (gitinfo.Repo, error) {
		passDeadline(*budget)
		<-release
		return f.repo, nil
	}
	f.r.shellFinished = finished
	var state *runState
	go func() {
		defer close(returned)
		_, state = f.run(f.quickGit(nil), time.Hour)
	}()
	waitFor(t, returned, "the hook's answer")
	if stage, err := state.snapshot(); stage != "shell repository" || failureText(err) != shellOverBudget {
		t.Fatalf("late in %q: %v", stage, err)
	}
	goOn()
	waitFor(t, finished, "the end of the hook's work")
	if after, _ := f.breaker(); after != before {
		t.Fatalf("breaker %+v, then %+v", before, after)
	}
}

// Where hooks have found a try due for ten minutes and none had the time for it, the next command
// begins with the full status in place of the reduced one. Otherwise a worktree whose reduced reconcile
// always takes more than half of the budget would stay reduced for good. The hook after a command still
// runs reduced, so that its snapshot can be compared with the one before (ADR 018 decision 4).
func TestATryThatNeverHasTheTimeIsMadeInstead(t *testing.T) {
	for _, tc := range []struct {
		name string
		own  time.Duration // what is left of the hook's own deadline
		slow bool          // whether the budget ends while the hook books the try
	}{
		{name: "less than half of the budget is left", own: time.Hour / 2},
		{name: "the hub answers after the time for a try", own: tryReserve},
		{name: "the booking takes the time that was left", own: 2 * time.Hour, slow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.warm()
			f.reduced(0)
			want, _ := f.breaker()
			parent, cancel := handTimeout(context.Background(), tc.own)
			defer cancel()
			if tc.slow {
				f.r.Memory = slowBooking{fileMemory: f.m, budget: f.budget()}
			}
			git := f.trying(nil, f.quickGit(nil))

			// Hooks can be far apart, so the time counts from the first one that looked for a try.
			first := f.now().Add(time.Hour)
			want.WaitingMS = first.UnixMilli()
			f.ev.Kind = KindPostTool
			for _, hook := range []struct {
				kind  Kind
				after time.Duration
			}{{KindPostTool, 0}, {KindPreTool, breakerCap - time.Millisecond}, {KindPostTool, breakerCap}} {
				f.at(first.Add(hook.after))
				f.ev.Kind = hook.kind
				f.runIn(parent, git, time.Hour)
				if b, _ := f.breaker(); b != want {
					t.Fatalf("%s %v after the first hook: %+v, want %+v", hook.kind, hook.after, b, want)
				}
			}
			f.ev.Kind, f.r.Memory = KindPreTool, f.m
			f.runIn(parent, git, time.Hour)
			if calls := f.hub.calls(); !slices.Equal(calls, []string{"status reduced", "scoped one-call", "status reduced", "scoped one-call", "status reduced", "scoped one-call", "status full", "one-call"}) {
				t.Fatalf("calls %v", calls)
			}
			if b, _ := f.breaker(); b != (breaker{V: 1, Worktree: f.repo.Worktree, Scope: scopeFull, LastFullOKMS: f.now().UnixMilli()}) {
				t.Fatalf("after the full status: %+v", b)
			}
		})
	}
}

// slowBooking ends the budget while a hook books a full status.
type slowBooking struct {
	fileMemory
	budget *context.Context
}

func (m slowBooking) SetBreaker(worktree string, b breaker) error {
	err := m.fileMemory.SetBreaker(worktree, b)
	if b.CooldownMS > 0 {
		passDeadline(*m.budget)
	}
	return err
}

type notedMemory struct {
	fileMemory
	noted chan struct{}
}

func (m notedMemory) NoteFullDue(worktree string, b breaker, at time.Time) {
	m.fileMemory.NoteFullDue(worktree, b, at)
	close(m.noted)
}

// Where the reduced reconcile itself never fits the budget, every hook in reduced scope is late. A
// full status needs one git less and can still fit there. So after ten minutes one hook runs it in
// place of the reduced one. If it doesn't fit either, the cooldown doubles as ever (ADR 018 decision 4).
func TestAWorktreeWhereReducedScopeNeverFitsReturnsToFull(t *testing.T) {
	f := newScopeFixture(t)
	f.warm()
	// commands runs the hooks of three commands in a worktree where the reduced status never fits: at
	// the end of the cooldown, and twice ten minutes later. It gives their calls.
	commands := func(full gitStandIn) []string {
		t.Helper()
		b, _ := f.breaker()
		before := len(f.hub.calls())
		for i, kind := range []Kind{KindPreTool, KindPostTool, KindPreTool, KindPostTool, KindPreTool, KindPostTool} {
			f.at(time.UnixMilli(b.NextFullMS))
			if i > 1 {
				f.at(time.UnixMilli(b.NextFullMS).Add(breakerCap))
			}
			f.ev.Kind = kind
			m := notedMemory{fileMemory: f.m, noted: make(chan struct{})}
			if i == 1 {
				f.r.Memory = m
			}
			f.run(func(ctx context.Context, root string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				if scope == gitinfo.FullScope {
					return full(ctx, root, scope, a)
				}
				if i == 1 {
					waitFor(t, m.noted, "the note")
				}
				return f.slowGit(tripBudget)(ctx, root, scope, a)
			}, tripBudget)
			f.r.Memory = f.m
		}
		return f.hub.calls()[before:]
	}
	f.run(f.slowGit(tripBudget), tripBudget)
	if calls := commands(f.slowGit(tripBudget)); !slices.Equal(calls, []string{"status reduced", "status reduced", "status full", "status reduced", "status reduced", "status reduced"}) {
		t.Fatalf("nothing fits: %v", calls)
	}
	if b, _ := f.breaker(); b.CooldownMS != 2*time.Minute.Milliseconds() || b.NextFullMS != f.now().Add(2*time.Minute).UnixMilli() || b.WaitingMS != 0 {
		t.Fatalf("nothing fits: %+v", b)
	}
	if calls := commands(f.quickGit(nil)); !slices.Equal(calls, []string{"status reduced", "status reduced", "status full", "one-call", "status full", "one-call", "status full", "one-call", "status full", "one-call"}) {
		t.Fatalf("the full status fits: %v", calls)
	}
	if b, _ := f.breaker(); b != (breaker{V: 1, Worktree: f.repo.Worktree, Scope: scopeFull, LastFullOKMS: f.now().UnixMilli()}) {
		t.Fatalf("the full status fits: %+v", b)
	}
}

// A worktree runs reduced only while its breaker says so, and only when both reads can be of the
// index gitinfo found. Anything else runs full, as before.
func TestReducedScopeIsChosenOnlyWhenItCanBeVouchedFor(t *testing.T) {
	write := func(raw string) func(*scopeFixture) {
		return func(f *scopeFixture) {
			if err := os.WriteFile(f.m.breakerFile(f.key()), []byte(raw), 0o600); err != nil {
				panic(err)
			}
		}
	}
	cases := []struct {
		name  string
		setup func(*scopeFixture)
		want  string
	}{
		{"a reduced breaker within its cooldown", func(f *scopeFixture) { f.reduced(time.Minute) }, "status reduced"},
		{"a reduced breaker at the end of a cooldown of the cap", func(f *scopeFixture) { f.reduced(breakerCap) }, "status reduced"},
		{"the cooldown over, before a command", func(f *scopeFixture) { f.reduced(0) }, "status reduced"},
		{"a next attempt past the cap, from a clock that moved", func(f *scopeFixture) { f.reduced(breakerCap + time.Millisecond) }, "status full"},
		{"a full breaker", func(f *scopeFixture) { setTestBreaker(f.t, f.m, f.key(), breaker{V: 1, Scope: scopeFull}) }, "status full"},
		{"no breaker", func(*scopeFixture) {}, "status full"},
		{"a file cut short", write(`{"v":1,"scope":"redu`), "status full"},
		{"another version's file", write(fmt.Sprintf(`{"v":2,"scope":"reduced","next_full_ms":%d}`, time.Date(2026, 11, 10, 12, 1, 0, 0, time.UTC).UnixMilli())), "status full"},
		{"an unknown scope", write(fmt.Sprintf(`{"v":1,"scope":"partial","next_full_ms":%d}`, time.Date(2026, 11, 10, 12, 1, 0, 0, time.UTC).UnixMilli())), "status full"},
		{"GIT_DIR set", func(f *scopeFixture) { f.reduced(time.Minute); f.env["GIT_DIR"] = "/elsewhere" }, "status full"},
		{"GIT_WORK_TREE set", func(f *scopeFixture) { f.reduced(time.Minute); f.env["GIT_WORK_TREE"] = "/elsewhere" }, "status full"},
		{"GIT_COMMON_DIR set", func(f *scopeFixture) { f.reduced(time.Minute); f.env["GIT_COMMON_DIR"] = "/elsewhere" }, "status full"},
		{"GIT_INDEX_FILE set", func(f *scopeFixture) { f.reduced(time.Minute); f.env["GIT_INDEX_FILE"] = "/elsewhere" }, "status full"},
		{"no index file", func(f *scopeFixture) {
			f.reduced(time.Minute)
			if err := os.Remove(filepath.Join(f.repo.GitDir, "index")); err != nil {
				panic(err)
			}
		}, "status full"},
		{"no git directory", func(f *scopeFixture) { f.reduced(time.Minute); f.repo.GitDir = "" }, "status full"},
		{"a hub without the scoped route", func(f *scopeFixture) { f.reduced(time.Minute); f.r.Hub = reconcileHub{} }, "status full"},
		{"a memory that keeps no breaker", func(f *scopeFixture) { f.reduced(time.Minute); f.r.Memory = plainMemory{} }, "status full"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.warm()
			tc.setup(f)
			if out, _ := f.run(f.quickGit(map[string]string{"a.txt": "??"}), time.Hour); out.Exit != 0 {
				t.Fatalf("%s", out.Stdout)
			}
			calls := f.hub.calls()
			if occurrences(calls, tc.want) != 1 || len(f.hub.scopedOneCall) != occurrences(calls, "status reduced") {
				t.Fatalf("calls %v", calls)
			}
		})
	}
}

// A reduced snapshot is sent only when the index read before the gitlinks and after the status
// is one generation: the same file, size, times and last 32 bytes. Anything else, or a second
// read that fails, sends nothing and records why (ADR 018).
func TestAReducedSnapshotNeedsOneIndexGeneration(t *testing.T) {
	one := gitinfo.IndexID{File: "1:2", Size: 100, Modified: 3, Changed: 4, Tail: [32]byte{9}}
	file, size, modified, changed, rewritten, skipHash := one, one, one, one, one, one
	file.File = "1:3"
	size.Size++
	modified.Modified++
	changed.Changed++
	rewritten.Tail[31] = 8
	skipHash.Tail = [32]byte{}
	unreadable := errors.New("unreadable")
	cases := []struct {
		name          string
		first, second gitinfo.IndexID
		secondErr     error
		linksErr      error
		sent          bool
	}{
		{name: "one generation", first: one, second: one, sent: true},
		{name: "one generation without a checksum, by its other fields", first: skipHash, second: skipHash, sent: true},
		{name: "another file", first: one, second: file},
		{name: "another size", first: one, second: size},
		{name: "another modification time", first: one, second: modified},
		{name: "another change time", first: one, second: changed},
		{name: "rewritten with the same other fields", first: one, second: rewritten},
		{name: "unreadable after", first: one, secondErr: unreadable},
		{name: "gitlinks that cannot be read whole", first: one, second: one, linksErr: unreadable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.reduced(time.Minute)
			f.warm()
			var reads atomic.Int32
			f.r.IndexID = func(path string) (gitinfo.IndexID, error) {
				if path != filepath.Join(f.repo.GitDir, "index") {
					t.Errorf("read %s", path)
				}
				f.hub.note("index")
				if reads.Add(1) == 1 {
					return tc.first, nil
				}
				return tc.second, tc.secondErr
			}
			f.r.Gitlinks = func(context.Context, string) ([]string, error) {
				f.hub.note("gitlinks")
				return []string{"lib"}, tc.linksErr
			}
			out, state := f.run(f.quickGit(map[string]string{"a.txt": "??"}), time.Hour)
			if !isAllow(out) {
				t.Fatalf("%s", out.Stdout)
			}
			stage, err := state.snapshot()
			if !tc.sent {
				if len(f.hub.scopedOneCall) != 0 || stage != "shell scope" || failureText(err) != shellScopeUnknown || !(Failure{Stage: stage, Error: failureText(err)}).Degraded() {
					t.Fatalf("sent %d, stage %q: %v", len(f.hub.scopedOneCall), stage, err)
				}
				return
			}
			if len(f.hub.scopedOneCall) != 1 || err != nil {
				t.Fatalf("sent %d: %v", len(f.hub.scopedOneCall), err)
			}
			// The index is read before the gitlinks and again after the status, so both reads
			// lie between the two.
			if calls := f.hub.calls(); !slices.Equal(calls, []string{"index", "gitlinks", "status reduced", "index", "scoped one-call"}) {
				t.Fatalf("calls %v", calls)
			}
			got := f.hub.scopedOneCall[0]
			if got.Kind != "before" || got.Status["a.txt"] != "??" || got.Scope.Mode != "dirty" || !slices.Equal(got.Scope.Submodules, []string{"lib"}) {
				t.Fatalf("sent %+v", got)
			}
		})
	}
}

// Where the index has no generation to begin with, as on a file system that keeps no change time, the
// same hook takes the full status, which needs none. It makes no difference then whether the breaker
// names an index without submodules (ADR 018).
func TestAnIndexWithoutAGenerationLeavesTheHookFull(t *testing.T) {
	for _, named := range []string{"", "another index"} {
		f := newScopeFixture(t)
		f.reduced(time.Minute)
		f.warm()
		b, _ := f.breaker()
		b.NoSubmodules = named
		setTestBreaker(f.t, f.m, f.key(), b)
		f.r.IndexID = func(string) (gitinfo.IndexID, error) { return gitinfo.IndexID{}, errors.New("no change time") }
		out, state := f.run(f.quickGit(map[string]string{"a.txt": "??"}), time.Hour)
		if stage, err := state.snapshot(); err != nil || !isAllow(out) {
			t.Fatalf("named %q: %s: %v: %s", named, stage, err, out.Stdout)
		}
		if calls := f.hub.calls(); !slices.Equal(calls, []string{"status full", "one-call"}) {
			t.Fatalf("named %q: calls %v", named, calls)
		}
		if b, _ := f.breaker(); b.Scope != scopeFull || b.NoSubmodules != named {
			t.Fatalf("named %q, after a full status that finished: %+v", named, b)
		}
	}
}

// A reduced status past its budget sends nothing and leaves the breaker as it was: only a full
// status is evidence for a trip (ADR 018).
func TestAReducedStatusPastItsBudgetChangesNothing(t *testing.T) {
	f := newScopeFixture(t)
	f.reduced(time.Minute)
	f.warm()
	before, err := os.ReadFile(f.m.breakerFile(f.key()))
	if err != nil {
		t.Fatal(err)
	}
	out, state := f.run(f.slowGit(tripBudget), tripBudget)
	after, err := os.ReadFile(f.m.breakerFile(f.key()))
	if err != nil || string(after) != string(before) {
		t.Fatalf("the breaker changed: %s, then %s: %v", before, after, err)
	}
	if calls := f.hub.calls(); !isAllow(out) || !slices.Equal(calls, []string{"status reduced"}) {
		t.Fatalf("calls %v: %s", calls, out.Stdout)
	}
	if stage, err := state.snapshot(); stage != "shell status" || failureText(err) != shellOverBudget {
		t.Fatalf("stage %q: %v", stage, err)
	}
}

// With the breaker reduced and nothing known of the hub, the hook registers first and lets the
// answer decide: a hub that takes reduced snapshots gets one, an older hub a full one, and a
// scoped request never goes to a hub that has not said it takes one (ADR 018).
func TestAColdCacheRegistersBeforeChoosingTheScope(t *testing.T) {
	f := newScopeFixture(t)
	f.reduced(time.Minute)
	f.run(f.quickGit(map[string]string{"a.txt": "??"}), time.Hour)
	if calls := f.hub.calls(); !slices.Equal(calls, []string{"register", "status reduced", "scoped"}) {
		t.Fatalf("calls %v", calls)
	}
	if got := f.hub.scoped[0]; got.ExecutionID != "ex" || got.Generation != 2 || got.Kind != "before" || got.Scope.Mode != "dirty" || !f.m.Capable(scopeHubURL) {
		t.Fatalf("sent %+v, capable %t", got, f.m.Capable(scopeHubURL))
	}

	older := newScopeFixture(t)
	older.reduced(time.Minute)
	older.hub.incapable = true
	older.run(older.quickGit(map[string]string{"a.txt": "??"}), time.Hour)
	if calls := older.hub.calls(); !slices.Equal(calls, []string{"register", "status full", "reconcile"}) || older.m.Capable(scopeHubURL) {
		t.Fatalf("calls %v", calls)
	}
	// That full status finished, so the worktree runs full again.
	if b, _ := older.breaker(); b.Scope != scopeFull || b.LastFullOKMS != older.now().UnixMilli() {
		t.Fatalf("breaker %+v", b)
	}
	// And one past its budget trips as any full status does, doubling the cooldown.
	slowOlder := newScopeFixture(t)
	slowOlder.reduced(time.Minute)
	slowOlder.at(slowOlder.now().Add(time.Second))
	slowOlder.hub.incapable = true
	out, state := slowOlder.run(slowOlder.slowGit(tripBudget), tripBudget)
	if calls := slowOlder.hub.calls(); !isAllow(out) || !slices.Equal(calls, []string{"register", "status full"}) {
		t.Fatalf("calls %v", calls)
	}
	if b, _ := slowOlder.breaker(); b.Scope != scopeReduced || b.CooldownMS != (2*time.Minute).Milliseconds() {
		t.Fatalf("breaker %+v", b)
	}
	if stage, err := state.snapshot(); stage != "shell status" || failureText(err) != shellOverBudget {
		t.Fatalf("stage %q: %v", stage, err)
	}
	refused := newScopeFixture(t)
	refused.reduced(time.Minute)
	refused.hub.registerErrs = []error{errors.New("connection refused")}
	out, state = refused.run(refused.quickGit(nil), time.Hour)
	if calls := refused.hub.calls(); !isAllow(out) || !slices.Equal(calls, []string{"register"}) {
		t.Fatalf("calls %v", calls)
	}
	if stage, err := state.snapshot(); stage != "shell session" || err == nil {
		t.Fatalf("stage %q: %v", stage, err)
	}
}

// A scoped request that fails is never sent again on a plain route, which would read the reduced
// map as a full one, in either form: the one call of a hook that knows the hub takes reduced
// snapshots, or the Execution's request after a registration said so. A refusal like an older
// hub's forgets the capability, lost repairs the proof and drops the snapshot, and any other
// failure keeps the capability (ADR 018).
func TestAFailedScopedRequestIsNeverResentAsFull(t *testing.T) {
	cases := []struct {
		name                   string
		err                    error
		wait, forgets, repairs bool
	}{
		{name: "not_found", err: &hubclient.Error{Code: "not_found"}, forgets: true},
		{name: "a bare 404", err: &hubclient.StatusError{Path: "/v1/shell/scoped", Code: 404, Status: "404 Not Found"}, forgets: true},
		{name: "bad_request", err: &hubclient.Error{Code: "bad_request"}, forgets: true},
		{name: "lost", err: &hubclient.Error{Code: "lost"}, repairs: true},
		{name: "another failure", err: errors.New("connection refused")},
		{name: "past the budget", wait: true},
	}
	for _, form := range []string{"one call", "after a registration"} {
		for _, tc := range cases {
			t.Run(form+"/"+tc.name, func(t *testing.T) {
				f := newScopeFixture(t)
				f.reduced(time.Minute)
				want, stage := []string{"status reduced", "scoped one-call"}, "shell session"
				if form == "one call" {
					f.warm()
				} else {
					want, stage = []string{"register", "status reduced", "scoped"}, "shell reconcile"
				}
				if tc.repairs {
					want = append(want, "register")
				}
				f.hub.scopedErrs, f.hub.waitScoped = []error{tc.err}, tc.wait
				budget := time.Hour
				if tc.wait {
					budget = tripBudget
				}
				out, state := f.run(f.quickGit(map[string]string{"a.txt": "??"}), budget)
				if calls := f.hub.calls(); !isAllow(out) || !slices.Equal(calls, want) {
					t.Fatalf("calls %v: %s", calls, out.Stdout)
				}
				if f.m.Capable(scopeHubURL) == tc.forgets {
					t.Fatalf("capable %t", f.m.Capable(scopeHubURL))
				}
				got, err := state.snapshot()
				if tc.repairs && err != nil || !tc.repairs && (got != stage || err == nil) {
					t.Fatalf("stage %q: %v", got, err)
				}
			})
		}
	}
}

// A scoped request answered lost repairs the session's proof as a registration does and drops
// that snapshot: nothing goes on a plain route, and the next hook's snapshot carries the new
// proof. A repair that is lost too refuses the command, or warns after it (ADR 018).
func TestALostScopedRequestRepairsTheProof(t *testing.T) {
	lost := lostWithHighest(4)
	f := newScopeFixture(t)
	f.reduced(time.Minute)
	f.warm()
	f.m.Remember(string(f.ev.Client), f.ev.SessionID, 3)
	f.hub.generation = 4
	f.hub.scopedErrs = []error{lost}
	f.hub.registerErrs = []error{lost}
	if out, _ := f.run(f.quickGit(nil), time.Hour); !isAllow(out) {
		t.Fatalf("%s", out.Stdout)
	}
	if calls := f.hub.calls(); !slices.Equal(calls, []string{"status reduced", "scoped one-call", "register", "register"}) {
		t.Fatalf("calls %v", calls)
	}
	if sent, retry := f.hub.registers[1], f.hub.scopedOneCall[0]; retry.Generation != 3 || sent.Generation != 0 || sent.RetryGeneration != 3 {
		t.Fatalf("proofs %d, then %d retrying %d", retry.Generation, sent.Generation, sent.RetryGeneration)
	}
	f.run(f.quickGit(nil), time.Hour)
	if got := f.hub.scopedOneCall[1]; got.Generation != 4 || !f.m.Capable(scopeHubURL) {
		t.Fatalf("the next snapshot's proof %d", got.Generation)
	}

	for _, kind := range []Kind{KindPreTool, KindPostTool} {
		g := newScopeFixture(t)
		g.reduced(time.Minute)
		g.warm()
		g.m.Remember(string(g.ev.Client), g.ev.SessionID, 3)
		g.hub.scopedErrs = []error{lost}
		g.hub.registerErrs = []error{lost, lost}
		g.ev.Kind = kind
		out, _ := g.run(g.quickGit(nil), time.Hour)
		if kind == KindPreTool && !strings.Contains(string(out.Stdout), "refused rather than run unchecked") {
			t.Fatalf("before: %s", out.Stdout)
		}
		if kind == KindPostTool && !strings.Contains(string(out.Stdout), "were not checked or claimed") {
			t.Fatalf("after: %s", out.Stdout)
		}
		if calls := g.hub.calls(); occurrences(calls, "reconcile")+occurrences(calls, "one-call") != 0 {
			t.Fatalf("calls %v", calls)
		}
	}
}

func TestReducedShellKeepsItsProofAcrossARestore(t *testing.T) {
	checkRestoredHookStates(t, "/v1/shell/scoped", reduceNextHook)
}

// The scope is chosen once, before the status runs. A breaker another hook replaces meanwhile
// changes the next hook's choice, not this request (ADR 018).
func TestABreakerReplacedDuringTheStatusDoesNotChangeTheRequest(t *testing.T) {
	f := newScopeFixture(t)
	f.reduced(time.Minute)
	f.warm()
	f.run(func(ctx context.Context, root string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
		setTestBreaker(f.t, f.m, f.key(), breaker{V: 1, Worktree: f.repo.Worktree, Scope: scopeFull})
		return f.quickGit(map[string]string{"a.txt": "??"})(ctx, root, scope, a)
	}, time.Hour)
	if len(f.hub.scopedOneCall) != 1 || len(f.hub.oneCall) != 0 || f.hub.scopedOneCall[0].Scope.Mode != "dirty" {
		t.Fatalf("calls %v", f.hub.calls())
	}

	g := newScopeFixture(t)
	g.warm()
	g.run(func(ctx context.Context, root string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
		g.reduced(time.Minute)
		return g.quickGit(map[string]string{"a.txt": "??"})(ctx, root, scope, a)
	}, time.Hour)
	if len(g.hub.oneCall) != 1 || len(g.hub.scopedOneCall) != 0 {
		t.Fatalf("calls %v", g.hub.calls())
	}
}

// barrierMemory holds a hook at its second read of the breaker, which is the trip's, until the
// test lets it go, so two hooks can be made to read before either writes.
type barrierMemory struct {
	fileMemory
	reads   atomic.Int32
	arrived chan<- struct{}
	proceed <-chan struct{}
}

func (b *barrierMemory) Breaker(worktree string) (breaker, bool) {
	out, ok := b.fileMemory.Breaker(worktree)
	if b.reads.Add(1) == 2 {
		b.arrived <- struct{}{}
		<-b.proceed
	}
	return out, ok
}

// Hooks that run at once read and replace the breaker in no particular order (ADR 018). Two
// that both read it before either writes make one doubling between them, and whichever writes
// last decides. Either way the file is whole, the next hook follows it, and each snapshot
// states the scope it ran with.
func TestConcurrentHooksLeaveABreakerTheNextHookFollows(t *testing.T) {
	t.Run("two trips from one reading", func(t *testing.T) {
		f := newScopeFixture(t)
		// A next try too far away is not trusted, so both hooks run full from this breaker.
		setTestBreaker(f.t, f.m, f.key(), breaker{V: 1, Worktree: f.repo.Worktree, Scope: scopeReduced, NextFullMS: f.now().Add(24 * time.Hour).UnixMilli(), CooldownMS: time.Minute.Milliseconds()})
		arrived, proceed := make(chan struct{}), make(chan struct{})
		var wg sync.WaitGroup
		for range 2 {
			r := f.r
			r.Memory = &barrierMemory{fileMemory: f.m, arrived: arrived, proceed: proceed}
			r.Status, r.ShellDeadline = f.slowGit(tripBudget), tripBudget
			wg.Go(func() { r.reconcile(context.Background(), f.ev, &runState{}) })
		}
		<-arrived
		<-arrived
		close(proceed)
		wg.Wait()
		if b, _ := f.breaker(); b.Scope != scopeReduced || b.CooldownMS != (2*time.Minute).Milliseconds() || !f.reducedDue(f.repo) {
			t.Fatalf("breaker %+v", b)
		}
	})

	t.Run("a full success written after a trip", func(t *testing.T) {
		f := newScopeFixture(t)
		started, release := make(chan struct{}), make(chan struct{})
		late := f.r
		late.ShellDeadline = time.Hour
		late.Status = func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
			f.hub.note(statusEntry(scope))
			a.Begin(ctx, time.Now())
			close(started)
			<-release
			return map[string]string{"a.txt": "??"}, nil
		}
		var wg sync.WaitGroup
		wg.Go(func() { late.reconcile(context.Background(), f.ev, &runState{}) })
		<-started
		f.run(f.slowGit(tripBudget), tripBudget)
		if b, _ := f.breaker(); b.Scope != scopeReduced {
			t.Fatalf("no trip: %+v", b)
		}
		close(release)
		wg.Wait()
		if b, _ := f.breaker(); b.Scope != scopeFull || b.LastFullOKMS != f.now().UnixMilli() || f.reducedDue(f.repo) {
			t.Fatalf("breaker %+v", b)
		}
		if len(f.hub.oneCall) != 1 || len(f.hub.scopedOneCall)+len(f.hub.scoped) != 0 {
			t.Fatalf("calls %v", f.hub.calls())
		}
	})

	t.Run("a trip written after a full success", func(t *testing.T) {
		f := newScopeFixture(t)
		f.warm()
		started, succeeded := make(chan struct{}), make(chan struct{})
		slow := f.r
		slow.ShellDeadline = 500 * time.Millisecond
		// This hook's full status starts first, and is still running at its deadline, which
		// passes only after the other hook's full status has finished and reset the breaker.
		slow.Status = func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
			f.hub.note(statusEntry(scope))
			a.Begin(ctx, time.Now())
			close(started)
			<-succeeded
			passDeadline(ctx)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		var wg sync.WaitGroup
		wg.Go(func() { slow.reconcile(context.Background(), f.ev, &runState{}) })
		<-started
		f.reduced(0)
		after := f.ev
		after.Kind = KindPostTool
		quick := f.r
		quick.Status, quick.ShellDeadline = f.quickGit(map[string]string{"a.txt": "??"}), time.Hour
		quick.reconcile(context.Background(), after, &runState{})
		if b, _ := f.breaker(); b.Scope != scopeFull {
			t.Fatalf("no reset: %+v", b)
		}
		close(succeeded)
		wg.Wait()
		// The trip landed last, so it stands, counted from a full breaker: one minute.
		if b, _ := f.breaker(); b.Scope != scopeReduced || b.CooldownMS != time.Minute.Milliseconds() || !f.reducedDue(f.repo) {
			t.Fatalf("breaker %+v", b)
		}
	})

	t.Run("a reduced snapshot sent after a full success", func(t *testing.T) {
		f := newScopeFixture(t)
		f.reduced(time.Minute)
		f.warm()
		started, release := make(chan struct{}), make(chan struct{})
		slow := f.r
		slow.ShellDeadline = time.Hour
		slow.Status = func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
			f.hub.note(statusEntry(scope))
			close(started)
			<-release
			return map[string]string{"a.txt": "??"}, nil
		}
		var wg sync.WaitGroup
		wg.Go(func() { slow.reconcile(context.Background(), f.ev, &runState{}) })
		<-started
		// Another hook tries full once the cooldown is over, and it finishes.
		after := f.ev
		after.Kind = KindPostTool
		due := f.r
		due.Now = func() time.Time { return f.now().Add(time.Minute) }
		due.Status, due.ShellDeadline = f.quickGit(map[string]string{"a.txt": "??"}), time.Hour
		due.reconcile(context.Background(), after, &runState{})
		close(release)
		wg.Wait()
		if b, _ := f.breaker(); b.Scope != scopeFull || f.reducedDue(f.repo) {
			t.Fatalf("breaker %+v", b)
		}
		if len(f.hub.oneCall) != 0 || len(f.hub.scopedOneCall) != 2 || f.hub.scopedOneCall[1].Kind != "before" || f.hub.scopedOneCall[1].Scope.Mode != "dirty" {
			t.Fatalf("calls %v", f.hub.calls())
		}
	})
}

// Full statuses that ran at the same time and all failed are one trip. A hook leaves a trip alone
// that came since it chose its own full status, also one that is written while it looks. A trip that
// is later than now comes from a clock that moved, and is replaced (ADR 018 decision 4).
func TestFullStatusesThatFailTogetherAreOneTrip(t *testing.T) {
	const looks = 20 * time.Millisecond // from its choice until the slower hook looks at the breaker
	for _, tc := range []struct {
		name     string
		trip     time.Duration // the other hook's trip, from the slower one's choice
		cooldown time.Duration
	}{
		{"before the choice", -time.Millisecond, 2 * time.Minute},
		{"in the same millisecond as the choice", 0, time.Minute},
		{"after the choice", time.Millisecond, time.Minute},
		{"while the slower hook looks", looks + time.Millisecond, time.Minute},
		{"by a clock that went back since", time.Hour, 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			chosen := f.now()
			trip := func() {
				f.at(chosen.Add(tc.trip))
				f.run(f.slowGit(tripBudget), tripBudget)
			}
			slower := f.r
			m := &lookingMemory{fileMemory: f.m}
			slower.Memory, slower.ShellDeadline = m, tripBudget
			slower.Status = func(ctx context.Context, root string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				if tc.trip > looks && tc.trip < time.Hour {
					m.looks = trip
				} else {
					trip()
				}
				f.at(chosen.Add(looks))
				return f.slowGit(tripBudget)(ctx, root, scope, a)
			}
			slower.reconcile(context.Background(), f.ev, &runState{})
			b, _ := f.breaker()
			if b.Scope != scopeReduced || b.CooldownMS != tc.cooldown.Milliseconds() {
				t.Fatalf("breaker %+v, want a cooldown of %v", b, tc.cooldown)
			}
		})
	}
}

// lookingMemory does looks once, when a hook next reads a breaker.
type lookingMemory struct {
	fileMemory
	looks func()
}

func (m *lookingMemory) Breaker(worktree string) (breaker, bool) {
	if looks := m.looks; looks != nil {
		m.looks = nil
		looks()
	}
	return m.fileMemory.Breaker(worktree)
}

// Every client's output stays valid on the reduced path: a warning the hub gives reaches the
// model, whatever becomes of a try that follows, and a snapshot not taken, or a trip, fails open
// (ADR 018, D3).
func TestEveryClientsOutputIsValidInReducedScope(t *testing.T) {
	for _, client := range Clients {
		t.Run(string(client), func(t *testing.T) {
			f := newScopeFixture(t)
			f.reduced(time.Minute)
			f.warm()
			f.ev.Client, f.ev.Kind = client, KindPostTool
			f.hub.message = "Shell edit detected. x.go is held. Iris detects these changes and cannot undo them."
			warned, _ := f.run(f.quickGit(map[string]string{"x.go": " M"}), time.Hour)
			if warned.Exit != 0 || !strings.Contains(string(warned.Stdout), "cannot undo") {
				t.Fatalf("warning: %#v", warned)
			}
			for name, full := range map[string]gitStandIn{
				"finishes":   f.quickGit(nil),
				"is stopped": f.slowGit(time.Hour),
				"panics": func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
					panic("git")
				},
			} {
				f.reduced(0)
				out, state := f.run(f.trying(map[string]string{"x.go": " M"}, full), time.Hour)
				if string(out.Stdout) != string(warned.Stdout) || out.Exit != warned.Exit {
					t.Fatalf("a try that %s: %#v", name, out)
				}
				if _, err := state.snapshot(); err != nil {
					t.Fatalf("a try that %s was recorded as a failure: %v", name, err)
				}
				if seen := state.observations(); (name == "panics") != slices.Equal(seen, []string{string(failPanicShell)}) || name != "panics" && len(seen) != 0 {
					t.Fatalf("a try that %s: observed %v", name, seen)
				}
			}
			allow := Encode(f.ev, Decision{Action: ActionAllow})
			f.reduced(time.Minute)
			var reads atomic.Int64 // each of them sees another index
			f.r.IndexID = func(string) (gitinfo.IndexID, error) { return gitinfo.IndexID{Size: reads.Add(1)}, nil }
			if out, _ := f.run(f.quickGit(nil), time.Hour); string(out.Stdout) != string(allow.Stdout) || out.Exit != allow.Exit {
				t.Fatalf("no snapshot: %#v", out)
			}
			setTestBreaker(f.t, f.m, f.key(), breaker{V: 1, Worktree: f.repo.Worktree, Scope: scopeFull})
			if out, _ := f.run(f.slowGit(tripBudget), tripBudget); string(out.Stdout) != string(allow.Stdout) || out.Exit != allow.Exit {
				t.Fatalf("a trip: %#v", out)
			}
			if b, _ := f.breaker(); b.Scope != scopeReduced || b.CooldownMS != time.Minute.Milliseconds() {
				t.Fatalf("breaker %+v", b)
			}
		})
	}
}

// What a hub said about reduced snapshots is kept for that hub only, and an answer that does
// not name the capability clears it again (ADR 018).
func TestTheCapabilityIsKeptPerHub(t *testing.T) {
	f := newScopeFixture(t)
	const other = "https://iris.example"
	f.m.SetCapable(other, true)
	if f.m.Capable(scopeHubURL) || !f.m.Capable(other) {
		t.Fatal("one hub's capability was read as another's")
	}
	if _, err := f.r.register(context.Background(), &runState{}, f.ev, f.repo); err != nil || !f.m.Capable(scopeHubURL) {
		t.Fatalf("a registration answer was not kept: %v", err)
	}
	// The same answer again writes nothing.
	const kept = "shell_scope\nas it was"
	if err := os.WriteFile(f.m.capability(scopeHubURL), []byte(kept), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.register(context.Background(), &runState{}, f.ev, f.repo); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(f.m.capability(scopeHubURL)); err != nil || string(raw) != kept {
		t.Fatalf("an answer that was known was written again: %q, %v", raw, err)
	}
	// An answer without the capability clears it, also when the file cannot be read in that moment.
	f.hub.incapable = true
	readSessionTextFile = func(string) ([]byte, error) { return nil, errors.New("locked") }
	t.Cleanup(func() { readSessionTextFile = os.ReadFile })
	f.m.SetCapable(scopeHubURL, false)
	readSessionTextFile = os.ReadFile
	if f.m.Capable(scopeHubURL) {
		t.Fatal("an answer without the capability left it")
	}
	f.m.SetCapable(scopeHubURL, true)
	if _, err := f.r.register(context.Background(), &runState{}, f.ev, f.repo); err != nil || f.m.Capable(scopeHubURL) || !f.m.Capable(other) {
		t.Fatalf("an answer without the capability: %v", err)
	}
	// A one-call answer is kept as a registration's is.
	f.hub.incapable = false
	f.run(f.quickGit(nil), time.Hour)
	if !f.m.Capable(scopeHubURL) {
		t.Fatal("a one-call answer was not kept")
	}
}

// A worktree has one breaker whichever path reaches it, because it is named by device and
// inode. Where those could not be read, its path names it.
func TestABreakerBelongsToTheWorktreeNotThePath(t *testing.T) {
	f := newScopeFixture(t)
	f.run(f.slowGit(tripBudget), tripBudget)
	through := f.repo
	through.Worktree = filepath.Join(t.TempDir(), "link")
	if !f.reducedDue(through) {
		t.Fatal("the worktree reached through another path has no breaker")
	}
	g := newScopeFixture(t)
	g.repo.WorktreeID = ""
	g.run(g.slowGit(tripBudget), tripBudget)
	if b, ok := g.m.Breaker(g.repo.Worktree); !ok || b.Scope != scopeReduced {
		t.Fatalf("a worktree without an identity: %+v", b)
	}
}

// A hook can replace a breaker while another one reads it, and does not have to wait for that. The
// reader has the one it opened, whole.
func TestABreakerIsReplacedWhileAHookReadsIt(t *testing.T) {
	f := newScopeFixture(t)
	f.reduced(time.Minute)
	f.m.pause = func(time.Duration) { t.Error("the replacement waited for the reader") }
	open := generationFileOpen
	t.Cleanup(func() { generationFileOpen = open })
	generationFileOpen = func(path string) (*os.File, error) {
		generationFileOpen = open
		file, err := open(path)
		setFullScope(f.m, f.repo, time.UnixMilli(7), "")
		return file, err
	}
	if b, ok := f.breaker(); !ok || b.Scope != scopeReduced || b.Reason != "tripped" {
		t.Fatalf("read during the replacement: %+v", b)
	}
	if b, ok := f.breaker(); !ok || b.Scope != scopeFull || b.LastFullOKMS != 7 {
		t.Fatalf("read after it: %+v", b)
	}
}

// Doctor's hints are the breakers hooks keep, sorted by worktree and read as a hook reads them:
// a file a hook would ignore is left out, a reduced worktree is never shown as full, reduced scope
// is suggested only while a hook there would run reduced, a try is due only once its cooldown is
// over, and an index without submodules is mentioned (ADR 018 decision 6).
func TestScopeHintsAreWhatTheNextHookActsOn(t *testing.T) {
	token := filepath.Join(t.TempDir(), "hub.token")
	if hints := ScopeHints(token, time.Now()); hints != nil {
		t.Fatalf("before any memory: %v", hints)
	}
	m := fileMemory{dir: filepath.Join(filepath.Dir(token), "sessions"), now: time.Now, restrict: func(string) error { return nil }}
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return time.UnixMilli(now.Add(d).UnixMilli()).UTC() }
	const reason = "a full git status passed its 300ms budget"
	setTestBreaker(t, m, "b", breaker{V: 1, Worktree: "/b", Scope: scopeReduced, Reason: reason, NextFullMS: at(time.Minute).UnixMilli(), CooldownMS: 60000, LastFullOKMS: at(-time.Hour).UnixMilli()})
	setTestBreaker(t, m, "a", breaker{V: 1, Worktree: "/a", Scope: scopeFull, LastFullOKMS: at(-time.Minute).UnixMilli()})
	setTestBreaker(t, m, "c", breaker{V: 1, Worktree: "/c", Scope: scopeReduced, Reason: reason, NextFullMS: at(-time.Second).UnixMilli()})
	setTestBreaker(t, m, "d", breaker{V: 1, Worktree: "/d", Scope: scopeReduced, Reason: reason, NextFullMS: at(breakerCap + time.Second).UnixMilli()})
	due := breaker{V: 1, Worktree: "/e", Scope: scopeReduced, Reason: reason, NextFullMS: at(-time.Hour).UnixMilli()}
	setTestBreaker(t, m, "e", due)
	m.NoteFullDue("e", due, at(-breakerCap))
	setTestBreaker(t, m, "f", breaker{V: 1, Worktree: "/f", Scope: scopeReduced, Reason: reason, NextFullMS: at(-time.Hour).UnixMilli(), WaitingMS: at(-breakerCap + time.Millisecond).UnixMilli()})
	setTestBreaker(t, m, "g", breaker{V: 1, Worktree: "/g", Scope: scopeReduced, Reason: reason, NextFullMS: at(time.Minute).UnixMilli(), NoSubmodules: "an index"})
	if err := os.WriteFile(filepath.Join(m.dir, "breaker-cut"), []byte(`{"v":1,"scope":"redu`), 0o600); err != nil {
		t.Fatal(err)
	}
	m.Remember("claude", "s", 3)
	want := []ScopeHint{
		{Worktree: "/a", LastFullOK: at(-time.Minute)},
		{Worktree: "/b", Reduced: true, Suggested: true, Reason: reason, NextFull: at(time.Minute), LastFullOK: at(-time.Hour)},
		{Worktree: "/c", Reduced: true, Suggested: true, Due: true, Reason: reason, NextFull: at(-time.Second)},
		{Worktree: "/d", Reduced: true, Reason: reason, NextFull: at(breakerCap + time.Second)},
		{Worktree: "/e", Reduced: true, Due: true, Reason: reason, NextFull: at(-time.Hour)},
		{Worktree: "/f", Reduced: true, Suggested: true, Due: true, Reason: reason, NextFull: at(-time.Hour)},
		{Worktree: "/g", Reduced: true, Suggested: true, NoSubmodules: true, Reason: reason, NextFull: at(time.Minute)},
	}
	if got := ScopeHints(token, now); !reflect.DeepEqual(got, want) {
		t.Fatalf("hints\n%+v\nwant\n%+v", got, want)
	}
}

// stallMemory holds the first breaker write until it is released, then makes it.
type stallMemory struct {
	fileMemory
	entered chan<- time.Time
	release <-chan struct{}
	wrote   chan<- struct{}
	once    sync.Once
}

func (s *stallMemory) hold(write func()) {
	wrote := func() {}
	s.once.Do(func() {
		s.entered <- time.Now()
		<-s.release
		wrote = func() { close(s.wrote) }
	})
	write()
	wrote()
}

func (s *stallMemory) SetBreaker(worktree string, b breaker) (err error) {
	s.hold(func() { err = s.fileMemory.SetBreaker(worktree, b) })
	return err
}

func (s *stallMemory) NoteFullDue(worktree string, b breaker, at time.Time) {
	s.hold(func() { s.fileMemory.NoteFullDue(worktree, b, at) })
}

type stallCapabilityMemory struct{ *stallMemory }

func (s stallCapabilityMemory) SetCapable(hub string, capable bool) {
	s.hold(func() { s.fileMemory.SetCapable(hub, capable) })
}

type stallWaitingReadMemory struct{ *stallMemory }

func (s stallWaitingReadMemory) FullDueSince(worktree string, b breaker) (since int64) {
	s.hold(func() { since = s.fileMemory.FullDueSince(worktree, b) })
	return since
}

func TestAStalledWaitingNoteReadDoesNotHoldTheAfterSnapshot(t *testing.T) {
	f := newScopeFixture(t)
	f.warm()
	f.waiting(time.Minute)
	f.ev.Kind = KindPostTool
	f.hub.message = "Shell edit detected."
	budget := f.budget()
	entered := make(chan time.Time, 1)
	release, read, finished, returned := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	goOn := sync.OnceFunc(func() { close(release) })
	defer goOn()
	f.r.shellFinished = finished
	f.r.Memory = stallWaitingReadMemory{&stallMemory{fileMemory: f.m, entered: entered, release: release, wrote: read}}

	var out Output
	var state *runState
	go func() {
		defer close(returned)
		out, state = f.run(f.quickGit(map[string]string{"a.txt": "??"}), time.Hour)
	}()
	select {
	case <-entered:
	case <-time.After(time.Minute):
		t.Fatal("a minute passed without reading the waiting note")
	}
	waitFor(t, finished, "the reduced snapshot and answer while the note read is blocked")
	passDeadline(*budget)
	waitFor(t, returned, "the hook's answer")
	if _, err := state.snapshot(); out.Exit != 0 || err != nil || !strings.Contains(string(out.Stdout), f.hub.message) {
		t.Fatalf("after answer: %#v, error %v", out, err)
	}
	if calls := f.hub.calls(); !slices.Equal(calls, []string{"status reduced", "scoped one-call"}) {
		t.Fatalf("calls %v", calls)
	}
	goOn()
	waitFor(t, read, "the waiting note read")
}

// A breaker write that stalls cannot hold the hook past its own deadline: the output is valid,
// and returns before the trip is written. In a hook process, which exits right after, the trip
// is then lost (ADR 018, D3).
func TestAStalledBreakerWriteStillReturnsValidOutput(t *testing.T) {
	f := newScopeFixture(t)
	entered, release, wrote := make(chan time.Time), make(chan struct{}), make(chan struct{})
	r := f.r
	r.Memory = &stallMemory{fileMemory: f.m, entered: entered, release: release, wrote: wrote}
	r.ClientName, r.EventName = "claude", "PreToolUse"
	r.Stdin = strings.NewReader(fmt.Sprintf(`{"session_id":"s","cwd":%q,"tool_name":"Bash","tool_input":{"command":"make"}}`, f.repo.Worktree))
	r.Status, r.ShellDeadline = f.slowGit(tripBudget), tripBudget
	// The hook's own deadline fires once the write has stalled.
	r.after = func(time.Duration) <-chan time.Time { return entered }
	r.logAfter = never
	assertAllow(t, ClientClaude, r.Run())
	if _, found := f.breaker(); found {
		t.Fatal("the hook waited for the stalled write")
	}
	// The write that was held is the trip.
	close(release)
	<-wrote
	if b, _ := f.breaker(); b.Scope != scopeReduced {
		t.Fatalf("the held write: %+v", b)
	}
}

// The booking of a full status that runs in place of a reduced one can stall as well. The hook is
// then late in its work on the scope and not in git, and that is no trip (ADR 018 decision 4).
func TestAStalledBookingOfAFullStatusIsNoTrip(t *testing.T) {
	f := newScopeFixture(t)
	before := f.waiting(breakerCap)
	entered, release, finished := make(chan time.Time), make(chan struct{}), make(chan struct{})
	f.r.Memory = &stallMemory{fileMemory: f.m, entered: entered, release: release, wrote: make(chan struct{})}
	budget := f.budget()
	f.r.shellFinished = finished
	var state *runState
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		_, state = f.run(f.quickGit(nil), time.Hour)
	}()
	select {
	case <-entered:
	case <-time.After(time.Minute):
		t.Fatal("a minute passed without a booking")
	}
	passDeadline(*budget)
	waitFor(t, returned, "the hook's answer")
	if stage, err := state.snapshot(); stage != "shell scope" || failureText(err) != shellOverBudget {
		t.Fatalf("late in %q: %v", stage, err)
	}
	close(release)
	waitFor(t, finished, "the held booking")
	if b, _ := f.breaker(); b != before.booked(f.now()) {
		t.Fatalf("breaker %+v", b)
	}
}

func TestAStalledBreakerResetDoesNotHoldTheFullSnapshot(t *testing.T) {
	for _, route := range []string{"split", "combined", "cold cache"} {
		t.Run(route, func(t *testing.T) {
			f := newScopeFixture(t)
			// A next try too far away is not trusted, so the hook runs full from this breaker.
			f.reduced(24 * time.Hour)
			f.ev.Kind = KindPostTool
			f.hub.message = "Shell edit detected."
			wantCalls := []string{"register", "status full", "reconcile"}
			switch route {
			case "split":
				f.r.Hub = struct {
					Hub
					shellHub
				}{f.hub, f.hub}
			case "combined":
				wantCalls = []string{"status full", "one-call"}
			case "cold cache":
				f.reduced(time.Minute)
				f.hub.incapable = true
			}

			budget := f.budget()
			entered := make(chan time.Time, 1)
			release, finished, wrote, returned := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			goOn := sync.OnceFunc(func() { close(release) })
			defer goOn()
			f.r.shellFinished = finished
			f.r.Memory = &stallMemory{fileMemory: f.m, entered: entered, release: release, wrote: wrote}
			var out Output
			var state *runState
			go func() {
				defer close(returned)
				out, state = f.run(f.quickGit(map[string]string{"a.txt": "??"}), time.Hour)
			}()

			select {
			case <-entered:
			case <-time.After(time.Minute):
				t.Fatal("the reset never started")
			}
			waitFor(t, finished, "the full snapshot and answer while its reset is blocked")
			passDeadline(*budget)
			waitFor(t, returned, "the hook's answer")
			if _, err := state.snapshot(); err != nil || !strings.Contains(string(out.Stdout), f.hub.message) {
				t.Fatalf("full answer: %#v, error %v", out, err)
			}
			if got := f.m.Recall("claude", "s"); got != f.hub.generation {
				t.Errorf("published generation %d, want %d", got, f.hub.generation)
			}
			if b, _ := f.breaker(); b.Scope != scopeReduced {
				t.Fatalf("the reset was not blocked: %+v", b)
			}
			goOn()
			waitFor(t, wrote, "the reset")
			if b, _ := f.breaker(); b.Scope != scopeFull || b.LastFullOKMS != f.now().UnixMilli() {
				t.Fatalf("breaker after reset: %+v", b)
			}

			if calls := f.hub.calls(); !slices.Equal(calls, wantCalls) {
				t.Errorf("calls %v, want %v", calls, wantCalls)
			}
		})
	}
}

func TestShellPublishesProofAndAnswerBeforeLearningScope(t *testing.T) {
	for _, scope := range []string{scopeFull, scopeReduced} {
		t.Run(scope, func(t *testing.T) {
			f := newScopeFixture(t)
			f.ev.Kind = KindPostTool
			f.hub.message = "Shell edit detected."
			if scope == scopeReduced {
				f.warm()
				f.reduced(time.Minute)
			}
			budget := f.budget()
			entered := make(chan time.Time, 1)
			release, wrote, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
			goOn := sync.OnceFunc(func() { close(release) })
			defer goOn()
			f.r.Memory = stallCapabilityMemory{&stallMemory{fileMemory: f.m, entered: entered, release: release, wrote: wrote}}
			var out Output
			go func() {
				defer close(returned)
				out, _ = f.run(f.quickGit(nil), time.Hour)
			}()
			select {
			case <-entered:
			case <-time.After(time.Minute):
				t.Fatal("the capability update never started")
			}
			if got := f.m.Recall("claude", "s"); got != f.hub.generation {
				t.Errorf("published generation %d before learning scope, want %d", got, f.hub.generation)
			}
			passDeadline(*budget)
			waitFor(t, returned, "the answer while learning scope is blocked")
			if out.Exit != 0 || !strings.Contains(string(out.Stdout), f.hub.message) {
				t.Fatalf("shell answer: %#v", out)
			}
			goOn()
			waitFor(t, wrote, "the capability update")
			if !f.m.Capable(scopeHubURL) {
				t.Fatal("the hub's capability was not kept")
			}
		})
	}
}

// hookGit runs git with no user or system configuration.
func hookGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "protocol.file.allow=always"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

const scopeRemote = "https://example.com/team/scope.git"

// realScope is a repository with a submodule, submod, and the client of a scratch hub at url.
func realScope(t *testing.T) (super string, client *hubclient.Client, url string) {
	t.Helper()
	base := t.TempDir()
	sub := filepath.Join(base, "sub")
	super = filepath.Join(base, "super")
	for _, dir := range []string{sub, super} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		hookGit(t, dir, "init", "-q")
	}
	for path, body := range map[string]string{filepath.Join(sub, "inner.txt"): "inner\n", filepath.Join(super, "top.txt"): "top\n"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hookGit(t, sub, "add", "inner.txt")
	hookGit(t, sub, "commit", "-qm", "inner")
	hookGit(t, super, "add", "top.txt")
	hookGit(t, super, "submodule", "-q", "add", sub, "submod")
	hookGit(t, super, "commit", "-qm", "submod")
	hookGit(t, super, "remote", "add", "origin", scopeRemote)

	database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = hub.New(database, "secret", []string{server.Listener.Addr().String()})
	server.Start()
	t.Cleanup(server.Close)
	return super, &hubclient.Client{Config: hubURL(server.URL)}, server.URL
}

// A reduced reconcile against a real hub and real git. The snapshot goes on the scoped route with
// the submodule set; a tracked edit inside the submodule is left out, as reduced scope says, and
// an edit beside it is still seen. Repair remembers the new proof after a lost answer. A fresh
// command can then compare against its own reduced baseline.
func TestAReducedReconcileAgainstTheRealHub(t *testing.T) {
	super, client, url := realScope(t)
	ctx := context.Background()
	holder, err := client.RegisterSession(ctx, hubclient.SessionRequest{Client: "codex", SessionID: "holder", Host: "testhost", CWD: "/other", Worktree: "/other", RemoteURL: scopeRemote})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.Touch(ctx, hubclient.TouchRequest{ExecutionID: holder.ExecutionID, Generation: holder.Generation, ToolCallID: "held", Paths: []string{"shared.txt", "submod", "later.txt", "followup.txt"}}); err != nil {
		t.Fatal(err)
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
	setTestBreaker(t, m, worktreeKey(repo), breaker{V: 1, Worktree: repo.Worktree, Scope: scopeReduced, NextFullMS: time.Now().Add(breakerCap / 2).UnixMilli(), CooldownMS: time.Minute.Milliseconds()})
	ev := Event{Client: ClientClaude, Kind: KindPreTool, SessionID: "shell", CWD: super, ToolClass: ClassShell}
	if out := r.reconcile(ctx, ev, &runState{}); !isAllow(out) || !m.Capable(url) {
		t.Fatalf("before: capable %t: %s", m.Capable(url), out.Stdout)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(super, path), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("submod/inner.txt", "changed inside the submodule\n")
	write("shared.txt", "shell edit\n")
	ev.Kind = KindPostTool
	out := r.reconcile(ctx, ev, &runState{})
	if text := string(out.Stdout); !strings.Contains(text, "Shell edit detected") || !strings.Contains(text, "shared.txt") || strings.Contains(text, "submod") {
		t.Fatalf("after: %s", text)
	}

	// Another process registers a new generation and keeps a baseline. The hook still has its
	// previous proof, so it learns the new generation and drops the rejected snapshot.
	req, err := r.sessionReq(ev, repo)
	if err != nil {
		t.Fatal(err)
	}
	old, err := client.RegisterSession(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.EndExecution(ctx, old.ExecutionID, old.Generation); err != nil {
		t.Fatal(err)
	}
	taken, err := r.status(ctx, super, gitinfo.ReducedScope, &gitinfo.Attempt{})
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := client.ReconcileScopedSession(ctx, hubclient.ScopedSessionRequest{
		ShellSessionRequest: hubclient.ShellSessionRequest{SessionRequest: req, Kind: "before", Status: taken},
		Scope:               hubclient.Scope{Mode: "dirty", Submodules: []string{"submod"}},
	})
	if err != nil || baseline.Session.Generation <= old.Generation {
		t.Fatalf("new generation baseline: %+v, %v", baseline, err)
	}
	write("later.txt", "made before the lost answer\n")
	if out = r.reconcile(ctx, ev, &runState{}); !isAllow(out) || m.Recall(string(ev.Client), ev.SessionID) != baseline.Session.Generation {
		t.Fatalf("repair: proof %d: %s", m.Recall(string(ev.Client), ev.SessionID), out.Stdout)
	}
	// The new Execution's baseline exists, but this hook has no receipt from it.
	if out = r.reconcile(ctx, ev, &runState{}); !isAllow(out) {
		t.Fatalf("unpaired hook after proof repair: %s", out.Stdout)
	}
	ev.Kind = KindPreTool
	if out = r.reconcile(ctx, ev, &runState{}); !isAllow(out) {
		t.Fatalf("new before hook after proof repair: %s", out.Stdout)
	}
	write("followup.txt", "made after a matching before snapshot\n")
	ev.Kind = KindPostTool
	out = r.reconcile(ctx, ev, &runState{})
	if text := string(out.Stdout); !strings.Contains(text, "followup.txt") || strings.Contains(text, "later.txt") || strings.Contains(text, "shared.txt") {
		t.Fatalf("after the repair: %s", text)
	}
}

// A try that finishes leaves the next command in full scope from its first snapshot, here with a
// real hub and real git. The first command runs reduced, so nothing sees its edit inside the
// submodule. The next one starts from a full snapshot that has it. That one is not compared with
// the reduced one before it, so the edit is not taken for the second command's (ADR 018).
func TestATryThatFinishesLeavesTheNextCommandInFullScope(t *testing.T) {
	super, client, url := realScope(t)
	ctx := context.Background()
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
	setTestBreaker(t, m, worktreeKey(repo), breaker{V: 1, Worktree: repo.Worktree, Scope: scopeReduced, NextFullMS: time.Now().UnixMilli(), CooldownMS: time.Minute.Milliseconds()})
	ev := Event{Client: ClientClaude, SessionID: "shell", CWD: super, ToolClass: ClassShell}
	hook := func(kind Kind) {
		t.Helper()
		ev.Kind = kind
		state := &runState{}
		out := r.reconcile(ctx, ev, state)
		if stage, err := state.snapshot(); err != nil || !isAllow(out) {
			t.Fatalf("%s: %s: %v: %s", kind, stage, err, out.Stdout)
		}
	}
	// command is a command that writes files, with its two hooks, and gives what is claimed then.
	command := func(files ...string) []string {
		t.Helper()
		hook(KindPreTool)
		for _, file := range files {
			if err := os.WriteFile(filepath.Join(super, file), []byte("changed\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		hook(KindPostTool)
		seen, err := client.RegisterSession(ctx, hubclient.SessionRequest{Client: "codex", SessionID: "watcher", Host: "testhost", CWD: "/other", Worktree: "/other", RemoteURL: scopeRemote})
		if err != nil {
			t.Fatal(err)
		}
		var claimed []string
		for _, claim := range seen.Claims {
			claimed = append(claimed, claim.Path)
		}
		slices.Sort(claimed)
		return claimed
	}
	if claimed := command("top.txt", "submod/inner.txt"); !slices.Equal(claimed, []string{"top.txt"}) {
		t.Fatalf("claimed after the reduced command: %v", claimed)
	}
	if b, _ := m.Breaker(worktreeKey(repo)); b.Scope != scopeFull || b.LastFullOKMS == 0 {
		t.Fatalf("the try did not finish: %+v", b)
	}
	if claimed := command("second.txt"); !slices.Equal(claimed, []string{"second.txt", "top.txt"}) {
		t.Fatalf("claimed after the first full command: %v", claimed)
	}
	// Full scope sees inside the submodule again: its edit goes away, and comes back.
	hookGit(t, filepath.Join(super, "submod"), "checkout", "-q", "inner.txt")
	command()
	if claimed := command("submod/inner.txt"); !slices.Equal(claimed, []string{"second.txt", "submod", "top.txt"}) {
		t.Fatalf("claimed after an edit inside the submodule: %v", claimed)
	}
}

func TestScopedShellRegistrationUsesStrictEndFloor(t *testing.T) {
	for _, response := range []int64{2, 3} {
		t.Run(fmt.Sprintf("reply G%d", response), func(t *testing.T) {
			m := newFileMemory(t)
			m.Remember("claude", "s", 2)
			m.Forget("claude", "s", 2)
			hub := &scopeHub{generation: int(response)}
			r := Runner{Memory: m}
			ev := Event{Client: ClientClaude, SessionID: "s", Kind: KindPreTool, CWD: "/repo"}
			state := &runState{}
			ctx := context.Background()
			call := shellCall{attempt: r.newRegistrationAttempt(ctx, state, ev, "shell session")}
			_, err := r.reconcileScopedSession(ctx, state, hub, ev, gitinfo.Repo{Worktree: "/repo"}, map[string]string{}, hubclient.Scope{Mode: "dirty"}, "dirty:", call)
			if len(hub.scopedOneCall) != 1 {
				t.Fatalf("scoped registrations = %+v", hub.scopedOneCall)
			}
			req := hub.scopedOneCall[0]
			if req.Generation != 0 || req.RetryGeneration != 2 || req.EndedThrough != 2 {
				t.Fatalf("scoped registration = %+v, want G0 with ended_through G2", req)
			}
			if response == 2 {
				marker := m.name("claude", "s") + ".ended"
				want := []string{endedProof(marker).Error()} // gitleaks:allow (a test observation token and path, not a credential)
				if err != errEndedGeneration || !slices.Equal(state.observations(), want) || m.Recall("claude", "s") != 0 {
					t.Fatalf("equal reply was used: err %v, observations %v, proof G%d", err, state.observations(), m.Recall("claude", "s"))
				}
				return
			}
			if err != nil || m.Recall("claude", "s") != 3 {
				t.Fatalf("successor above the marker was not remembered: G%d, %v", m.Recall("claude", "s"), err)
			}
		})
	}
}

func TestSplitShellRechecksEndMarkerAfterSnapshot(t *testing.T) {
	for _, incapable := range []bool{false, true} {
		name := "separate scoped reconcile"
		if incapable {
			name = "separate full reconcile"
		}
		t.Run(name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.reduced(time.Minute)
			f.hub.incapable = incapable
			git := func(ctx context.Context, _ string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				f.hub.note(statusEntry(scope))
				a.Begin(ctx, time.Now())
				f.m.Forget("claude", "s", 2)
				return map[string]string{}, nil
			}
			out, state := f.run(git, time.Hour)
			if !strings.Contains(string(out.Stdout), `"permissionDecision":"deny"`) {
				t.Fatalf("split shell after SessionEnd output %q, want confirmed-end denial", out.Stdout)
			}
			if len(f.hub.scoped) != 0 || len(f.hub.plain) != 0 || len(f.hub.scopedOneCall) != 0 {
				t.Fatalf("separate reconcile used ended G2: scoped %+v, plain %+v, combined %+v", f.hub.scoped, f.hub.plain, f.hub.scopedOneCall)
			}
			marker := f.m.name("claude", "s") + ".ended"
			want := []string{endedProof(marker).Error()} // gitleaks:allow (a test observation token and path, not a credential)
			if !slices.Equal(state.observations(), want) {
				t.Fatalf("split-shell observations = %v, want %v", state.observations(), want)
			}
			if generation, err := readGeneration(marker); generation != 2 || err != nil {
				t.Fatalf("end marker = G%d, %v", generation, err)
			}
		})
	}
}
