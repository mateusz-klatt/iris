package binding

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/sessionproof"
	"github.com/mateusz-klatt/iris/internal/store"
)

// hookRegisters does what a session's hook does after its Execution expired: it registers the
// next generation at the hub and publishes it beside the session's files.
func (f *lostPredecessor) hookRegisters(t *testing.T, generation int) string {
	t.Helper()
	reg := store.Request{Client: f.resolver.Client, Host: "host", SessionID: m2eSession, Cwd: f.resolver.CWD, Worktree: f.resolver.CWD, Source: "hook", RetryGeneration: int64(generation - 1)}
	if f.resolver.Client == "claude" {
		reg.ClientPID, reg.ClientPIDStartMS = 42, 100
	}
	created, err := f.hub.store.Call(t.Context(), "sessions", reg)
	if err != nil {
		t.Fatal(err)
	}
	id := created["execution_id"].(string)
	record, err := sessionproof.EncodeRecord(sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: generation, ExecutionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(f.proof+".execution", record, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(f.proof, []byte(strconv.Itoa(generation)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *lostPredecessor) call(t *testing.T) (Bound, error) {
	t.Helper()
	session := ""
	if f.resolver.Client == "codex" {
		session = m2eSession
	}
	b, _, err := f.resolver.ResolveCall(t.Context(), "", session, session)
	return b, err
}

// boundThenMovedOn returns a shim that still holds generation 2 after a hook registered 3.
func boundThenMovedOn(t *testing.T, client string, expire bool) (*lostPredecessor, Bound, string) {
	t.Helper()
	f := newLostPredecessor(t, client)
	f.hookRegisters(t, 2)
	old, err := f.call(t)
	if err != nil || old.Generation != 2 || !old.HookSeen {
		t.Fatalf("first bind = %+v, %v", old, err)
	}
	if !expire {
		// Only the local file moves: the hub still has generation 2.
		if err := os.WriteFile(f.proof, []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return f, old, ""
	}
	f.hub.clock.Advance(16 * time.Minute)
	if _, err := f.hub.store.Call(t.Context(), "expire", store.Request{}); err != nil {
		t.Fatal(err)
	}
	return f, old, f.hookRegisters(t, 3)
}

func TestCallBindsTheGenerationAHookMovedOnTo(t *testing.T) {
	for _, client := range []string{"claude", "codex"} {
		t.Run(client, func(t *testing.T) {
			f, _, current := boundThenMovedOn(t, client, true)
			b, err := f.call(t)
			if err != nil || b.ExecutionID != current || b.Generation != 3 || !b.HookSeen {
				t.Fatalf("call after the hook moved on = %+v, %v", b, err)
			}
			if countPath(f.requests, "/v1/sessions/succeed/exact") != 0 {
				t.Fatal("the shim created a generation of its own")
			}
		})
	}
}

func TestTickBindsTheGenerationAHookMovedOnTo(t *testing.T) {
	f, _, current := boundThenMovedOn(t, "claude", true)
	if err := f.resolver.Heartbeat(t.Context(), "shim"); !IsCode(err, "lost") || f.resolver.bound.ExecutionID != "" {
		t.Fatalf("first tick = %v, still bound to %+v", err, f.resolver.bound)
	}
	f.resolver.mu.Lock()
	found := f.resolver.lookupHeld(t.Context())
	f.resolver.mu.Unlock()
	if !found || f.resolver.bound.ExecutionID != current {
		t.Fatalf("next tick's lookup = %t, %+v", found, f.resolver.bound)
	}
}

func TestLocalGenerationAloneKeepsTheLiveBinding(t *testing.T) {
	f, old, _ := boundThenMovedOn(t, "claude", false)
	if err := f.resolver.Heartbeat(t.Context(), "shim"); err != errGenerationFloor {
		t.Fatalf("tick = %v", err)
	}
	if _, err := f.call(t); err != errGenerationFloor {
		t.Fatalf("call = %v", err)
	}
	if f.resolver.bound != old {
		t.Fatalf("a local file alone changed the binding: %+v", f.resolver.bound)
	}
}

type answer func(*http.Request) (*http.Response, error)

func (f answer) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestTickAsksTheHubWithoutBlockingCalls(t *testing.T) {
	f, old, _ := boundThenMovedOn(t, "claude", true)
	next := f.resolver.Hub.HTTP.Transport
	asked := false
	f.resolver.Hub.HTTP.Transport = answer(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/bind" {
			return next.RoundTrip(req)
		}
		asked = true
		if !f.resolver.mu.TryLock() {
			t.Error("the tick holds the binding lock while it waits for the hub")
		} else {
			f.resolver.mu.Unlock()
		}
		return nil, errors.New("the hub does not answer")
	})
	if err := f.resolver.Heartbeat(t.Context(), "shim"); err != errGenerationFloor || !asked {
		t.Fatalf("tick = %v, asked the hub: %t", err, asked)
	}
	if f.resolver.bound != old {
		t.Fatalf("an unanswered question dropped the binding: %+v", f.resolver.bound)
	}
}

func TestTickWithSuccessionOffKeepsALiveShimChild(t *testing.T) {
	f := newLostPredecessor(t, "claude")
	child, err := f.call(t)
	if err != nil || !child.Class.IsHooklessSuccession() {
		t.Fatalf("shim child = %+v, %v", child, err)
	}
	f.resolver.SuccessionEnabled = func(context.Context) bool { return false }
	if err := os.WriteFile(f.proof, []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := len(f.requests)
	if err := f.resolver.Heartbeat(t.Context(), "shim"); err != errGenerationFloor {
		t.Fatalf("tick = %v", err)
	}
	if f.resolver.bound != child || len(f.requests) != before {
		t.Fatalf("the live child was dropped: %+v after %+v", f.resolver.bound, f.requests[before:])
	}
}

func TestEndedSessionStaysLostAfterTheBindingIsDropped(t *testing.T) {
	f, _, current := boundThenMovedOn(t, "claude", true)
	if _, err := f.hub.store.Call(t.Context(), "end", store.Request{ExecutionID: current, Generation: 3}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.proof+".ended", []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if b, err := f.call(t); !IsCode(err, "lost") {
			t.Fatalf("call in an ended session = %+v, %v", b, err)
		}
	}
	if n := countPath(f.requests, "/v1/sessions"); n != 0 {
		t.Fatalf("the shim registered %d sessions", n)
	}
}

func TestExecutionOverrideGivesWayAfterTheHookMovedOn(t *testing.T) {
	f := newLostPredecessor(t, "claude")
	override := f.hookRegisters(t, 2)
	env := f.resolver.Getenv
	f.resolver.Getenv = func(key string) string {
		if key == "IRIS_EXECUTION" {
			return override
		}
		return env(key)
	}
	if b, err := f.call(t); err != nil || b.ExecutionID != override {
		t.Fatalf("override = %+v, %v", b, err)
	}
	f.hub.clock.Advance(16 * time.Minute)
	if _, err := f.hub.store.Call(t.Context(), "expire", store.Request{}); err != nil {
		t.Fatal(err)
	}
	current := f.hookRegisters(t, 3)
	if b, err := f.call(t); err != nil || b.ExecutionID != current {
		t.Fatalf("call after the hook moved on = %+v, %v", b, err)
	}
}
