package binding

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestAntigravityWakeBindsOnlyMatchingSingleSessionExecutionWithoutRegistering(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = hub.New(s, "secret", []string{srv.Listener.Addr().String()})
	srv.Start()
	defer srv.Close()

	const (
		convA = "11111111-2222-3333-4444-555555555555"
		convB = "66666666-7777-8888-9999-aaaaaaaaaaaa"
	)

	r := NewAntigravityWake(&hubclient.Client{Config: config{srv.URL}}, convA, proc.Ancestor{PID: 42, StartMS: 100, Name: "agy"}, nil)
	r.Host = "host"
	r.CWD = "/repo"

	// When no hook has registered the conversation yet, LookupWake stays unbound and never registers a fallback.
	if target, ok := r.LookupWake(context.Background()); ok {
		t.Fatalf("unbound LookupWake returned target: %+v", target)
	}

	// An Execution for convA on another PID must not satisfy convA's helper for PID 42.
	if _, err := s.Call(context.Background(), "sessions", store.Request{
		Client: "antigravity", SessionID: convB, Host: "host", Cwd: "/repo2", Source: "hook",
		ClientPID: 99, ClientPIDStartMS: 200, SingleSession: true,
	}); err != nil {
		t.Fatal(err)
	}
	if target, ok := r.LookupWake(context.Background()); ok {
		t.Fatalf("other-PID session satisfied LookupWake: %+v", target)
	}

	// An MCP fallback (or retired conversation) alone on PID 42 has the wrong session_id and must be rejected.
	if _, err := s.Call(context.Background(), "sessions", store.Request{
		Client: "antigravity", SessionID: "mcp-42-100", Host: "host", Cwd: "/repo", Source: "mcp",
		ClientPID: 42, ClientPIDStartMS: 100, SingleSession: true,
	}); err != nil {
		t.Fatal(err)
	}
	if target, ok := r.LookupWake(context.Background()); ok {
		t.Fatalf("MCP fallback satisfied LookupWake: %+v", target)
	}

	// Registering convA on PID 42 alongside mcp-42-100 makes Rung 3 ambiguous, which LookupWake disambiguates by session_id.
	registered, err := s.Call(context.Background(), "sessions", store.Request{
		Client: "antigravity", SessionID: convA, Host: "host", Cwd: "/repo", Source: "hook",
		ClientPID: 42, ClientPIDStartMS: 100, SingleSession: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	target, ok := r.LookupWake(context.Background())
	if !ok || target.Client != "antigravity" || target.SessionID != convA || target.Bound.ExecutionID != registered["execution_id"] || target.Bound.Rung != 3 {
		t.Fatalf("disambiguated Antigravity wake target: %+v, %t", target, ok)
	}

	// Ending mcp-42-100 leaves a single Rung 3 match on PID 42, which a fresh helper binds directly.
	rSingle := NewAntigravityWake(&hubclient.Client{Config: config{srv.URL}}, convA, proc.Ancestor{PID: 42, StartMS: 100, Name: "agy"}, nil)
	rSingle.Host = "host"
	rSingle.CWD = "/repo"
	// End the fallback so Rung 3 returns one match directly.
	if _, err := s.Call(context.Background(), "sessions", store.Request{
		Client: "antigravity", SessionID: convA, Host: "host", Cwd: "/repo", Source: "hook",
		ClientPID: 55, ClientPIDStartMS: 300, SingleSession: true,
	}); err != nil {
		t.Fatal(err)
	}
	rDirect := NewAntigravityWake(&hubclient.Client{Config: config{srv.URL}}, convB, proc.Ancestor{PID: 99, StartMS: 200, Name: "antigravity"}, nil)
	rDirect.Host = "host"
	rDirect.CWD = "/repo2"
	directTarget, ok := rDirect.LookupWake(context.Background())
	if !ok || directTarget.SessionID != convB || directTarget.Bound.Rung != 3 {
		t.Fatalf("direct Rung 3 Antigravity wake target: %+v, %t", directTarget, ok)
	}
	started := 0
	if ok, err := rDirect.StartIfPrimary(directTarget, func() error { started++; return nil }); !ok || err != nil || started != 1 {
		t.Fatalf("StartIfPrimary: %t, %v, starts %d", ok, err, started)
	}
}

func TestAntigravityWakeRejectsInvalidAncestorsAndNonHelperBindings(t *testing.T) {
	plain := New(nil, "antigravity")
	if _, ok := plain.LookupWake(context.Background()); ok {
		t.Fatal("ordinary MCP resolver returned a wake target")
	}

	invalidAnc := NewAntigravityWake(nil, "11111111-2222-3333-4444-555555555555", proc.Ancestor{PID: 42, StartMS: 100, Name: "bash"}, nil)
	invalidAnc.Host = "host"
	if _, ok := invalidAnc.LookupWake(context.Background()); ok {
		t.Fatal("non-antigravity ancestor satisfied LookupWake")
	}

	for _, tc := range []struct {
		name  string
		setup func(*Resolver)
	}{
		{"undecided", func(r *Resolver) { r.decided.Store(nil) }},
		{"ordinary mcp without wakeSession", func(r *Resolver) { r.wakeSession = "" }},
		{"fallback own", func(r *Resolver) { r.own = true }},
		{"wrong session id", func(r *Resolver) { r.bound.SessionID = "other" }},
		{"handle rung", func(r *Resolver) { r.bound.Rung = 4 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Resolver{
				Client:      "antigravity",
				Host:        "host",
				Getenv:      func(string) string { return "" },
				wakeSession: "11111111-2222-3333-4444-555555555555",
				bound:       Bound{ExecutionID: "ex_1", Generation: 1, SessionID: "11111111-2222-3333-4444-555555555555", Rung: 3},
			}
			r.decided.Store(decide("", ""))
			tc.setup(r)
			noWakeTarget(t, r)
		})
	}
}

func TestAntigravityWakeUsesPinnedHostID(t *testing.T) {
	const session = "11111111-2222-3333-4444-555555555555"
	ancestor := proc.Ancestor{PID: 42, StartMS: 100, Name: "agy"}
	for _, tc := range []struct {
		name        string
		profile     string
		host        string
		useFallback bool
	}{
		{"configured", `{"hub_url":"http://127.0.0.1","host_id":"Desk-İ"}`, "Desk-İ", false},
		{"legacy", `{"hub_url":"http://127.0.0.1"}`, "local-host", true},
		{"invalid", `{"hub_url":"http://127.0.0.1","host_id":null}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pinned := hubclient.PinnedConfig{
				ConfigDir: func() (string, error) { return dir, nil },
				ReadFile: func(path string) ([]byte, error) {
					if filepath.Base(path) == "client.json" {
						return []byte(tc.profile), nil
					}
					return []byte("synthetic-token\n"), nil
				},
			}
			profile, _, _ := pinned.Load()
			h := &tickHub{reply: func(_ *http.Request, body map[string]any) (int, any) {
				if body["host"] != tc.host {
					t.Errorf("bind host = %q, want %q", body["host"], tc.host)
				}
				return found("ex_pinned", 1, session)
			}}
			client := h.client()
			client.Config = profile
			calledFallback := false
			resolver := NewAntigravityWake(client, session, ancestor, func() (string, error) {
				calledFallback = true
				return "local-host", nil
			})
			target, ok := resolver.LookupWake(t.Context())
			if calledFallback != tc.useFallback || ok != (tc.host != "") || target.Host != tc.host {
				t.Fatalf("lookup = %+v, %t, hostname fallback called = %t", target, ok, calledFallback)
			}
			if tc.host == "" {
				h.expect(t)
			} else {
				h.expect(t, "bind client_pid=42 client_pid_start_ms=100")
			}
		})
	}
}

func TestAntigravityWakeMaintainBindsRenewsAndStopsWithoutRenewingOnClear(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = hub.New(s, "secret", []string{srv.Listener.Addr().String()})
	srv.Start()
	defer srv.Close()

	const conv = "11111111-2222-3333-4444-555555555555"
	if _, err := s.Call(context.Background(), "sessions", store.Request{
		Client: "antigravity", SessionID: conv, Host: "host", Cwd: "/repo", Source: "hook",
		ClientPID: 42, ClientPIDStartMS: 100, SingleSession: true,
	}); err != nil {
		t.Fatal(err)
	}

	r := NewAntigravityWake(&hubclient.Client{Config: config{srv.URL}}, conv, proc.Ancestor{PID: 42, StartMS: 100, Name: "agy"}, nil)
	r.Host = "host"
	r.CWD = "/repo"

	var alive atomic.Bool
	alive.Store(true)
	var ticks atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		r.Maintain(ctx, "shim", 5*time.Millisecond, func() bool {
			if ticks.Add(1) >= 2 {
				return alive.Load()
			}
			return true
		}, func() {
			cancel()
		})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if target, ok := r.Primary(); ok && target.SessionID == conv {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, ok := r.Primary(); !ok {
		t.Fatal("Maintain did not bind the Antigravity wake session")
	}

	alive.Store(false)
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Maintain did not stop promptly when alive became false")
	}
}

func TestAntigravityWakeMaintainDoesNotHeartbeatWhenStaleDuringLookup(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	var alive atomic.Bool
	alive.Store(true)
	var binds, heartbeats atomic.Int32

	srv := httptest.NewUnstartedServer(nil)
	base := hub.New(s, "secret", []string{srv.Listener.Addr().String()})
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/bind" {
			binds.Add(1)
			// Simulate /clear switching to conversation B while A's /v1/bind response is in flight.
			alive.Store(false)
		}
		if strings.HasSuffix(req.URL.Path, "/heartbeat") {
			heartbeats.Add(1)
		}
		base.ServeHTTP(w, req)
	})
	srv.Start()
	defer srv.Close()

	const conv = "11111111-2222-3333-4444-555555555555"
	if _, err := s.Call(context.Background(), "sessions", store.Request{
		Client: "antigravity", SessionID: conv, Host: "host", Cwd: "/repo", Source: "hook",
		ClientPID: 42, ClientPIDStartMS: 100, SingleSession: true,
	}); err != nil {
		t.Fatal(err)
	}

	r := NewAntigravityWake(&hubclient.Client{Config: config{srv.URL}}, conv, proc.Ancestor{PID: 42, StartMS: 100, Name: "agy"}, nil)
	r.Host = "host"
	r.CWD = "/repo"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		r.Maintain(ctx, "shim", 5*time.Millisecond, alive.Load, cancel)
	}()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Maintain did not stop when session went stale during /v1/bind")
	}
	if binds.Load() == 0 {
		t.Fatal("expected /v1/bind lookup before stale transition")
	}
	if got := heartbeats.Load(); got != 0 {
		t.Fatalf("stale session sent %d heartbeats after /v1/bind", got)
	}
}

func TestOptedAntigravityWakeDisambiguatesTheProcessAndRechecksProof(t *testing.T) {
	live := newLiveHub(t)
	sessions, proof, token := bindingEvidenceFilesFor(t, "antigravity")
	const session = "native"
	ancestor := proc.Ancestor{PID: 42, StartMS: 100, Name: "agy"}
	newWake := func() *Resolver {
		r := NewAntigravityWake(live.client(), session, ancestor, nil)
		r.Host, r.CWD = "host", t.TempDir()
		r.Evidence = sessions
		r.SuccessionEnabled = func(context.Context) bool { return true }
		return r
	}
	r := newWake()
	req := store.Request{
		Client: "antigravity", Host: r.Host, Cwd: r.CWD, SessionID: session,
		Source: "mcp", ClientPID: 42, ClientPIDStartMS: 100, SingleSession: true,
	}
	var generation int64
	live.hook(t, &generation, req)
	if target, ok := r.LookupWake(t.Context()); ok {
		t.Fatalf("hookless fallback armed wake: %+v", target)
	}
	req.Source = "hook"
	registered := live.hook(t, &generation, req)
	for _, other := range []string{"other-one", "other-two"} {
		fallback := req
		fallback.SessionID = other
		var unset int64
		live.hook(t, &unset, fallback)
	}
	target, ok := r.LookupWake(t.Context())
	if !ok || !target.Bound.HookSeen || target.Bound.ExecutionID != registered["execution_id"] {
		t.Fatalf("ambiguous process did not resolve its hooked conversation: %+v, %t", target, ok)
	}
	writeBindingEvidence(t, proof+".execution", "corrupt")
	started, err := r.StartIfPrimary(target, func() error { t.Fatal("damaged exact record armed wake"); return nil })
	if started || err != nil || r.Lost() {
		t.Fatalf("damaged proof should disarm without confirmed loss: started=%t, lost=%t, err=%v", started, r.Lost(), err)
	}
	assertBindingObservation(t, token, "antigravity", hook.DamagedGenerationProof+" at "+proof+".execution")
	if err := os.Remove(proof + ".execution"); err != nil {
		t.Fatal(err)
	}

	req.ClientPID, req.ClientPIDStartMS = 55, 200
	live.hook(t, &generation, req)
	if target, ok := newWake().LookupWake(t.Context()); ok {
		t.Fatalf("ambiguous process bound a conversation that moved: %+v", target)
	}
}

func TestOptedAntigravityWakeRequiresProofOfCombinedMatch(t *testing.T) {
	h := &tickHub{reply: func(_ *http.Request, req map[string]any) (int, any) {
		if req["session_id"] == nil {
			return refused("ambiguous")
		}
		// An older hub can look up a session without applying the tuple.
		return http.StatusOK, map[string]any{"execution_id": "ex_session", "generation": 1, "session_id": "native", "hook_seen": true}
	}}
	r := NewAntigravityWake(h.client(), "native", proc.Ancestor{PID: 42, StartMS: 100, Name: "agy"}, nil)
	r.SuccessionEnabled = func(context.Context) bool { return true }
	if target, ok := r.LookupWake(t.Context()); ok {
		t.Fatalf("unverified combined bind armed wake: %+v", target)
	}
}
