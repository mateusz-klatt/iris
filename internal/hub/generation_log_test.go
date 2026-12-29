package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

// generationClock is a hand-advanced store clock. The hub's stream wakes read it from their own
// goroutine while a test advances it, so every access is locked.
type generationClock struct {
	mu   sync.Mutex
	now  time.Time
	tick int64
}

func TestSlowWriteLogUsesOnlyFixedFields(t *testing.T) {
	var out bytes.Buffer
	h := &Hub{Log: log.New(&out, "", 0)}
	h.logSlowWrite(store.SlowWrite{
		Operation: "heartbeat", Wait: 8 * time.Millisecond, Held: 635 * time.Millisecond,
		Begin: 13 * time.Millisecond, Body: 92 * time.Millisecond, Commit: 504 * time.Millisecond,
		Failed: true,
	})
	want := "write slow: operation=heartbeat lock_wait_ms=8 held_ms=635 begin_ms=13 body_ms=92 commit_ms=504 error=true\n"
	if got := out.String(); got != want {
		t.Fatalf("slow write log = %q, want %q", got, want)
	}
}

func (c *generationClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *generationClock) Tick() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tick
}

func (c *generationClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.tick += d.Milliseconds()
}

func TestLeaseExpiryLogsEveryLostLeaseWithoutWaitingForAReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &generationClock{now: time.Unix(1800000000, 0)}
		h, server := idleMemoryHubClock(t, clock)
		var logs bytes.Buffer
		h.Log = log.New(&logs, "", 0)
		hookOnly := register(t, server, 1)
		clock.advance(840 * time.Second)
		heartbeating := register(t, server, 2)
		request(t, server, "POST", "/v1/executions/"+heartbeating["execution_id"].(string)+"/heartbeat", map[string]any{"generation": 1, "source": "watch"}, http.StatusOK)
		if strings.Contains(logs.String(), "heartbeat slow") {
			t.Fatalf("an immediate heartbeat logged as slow: %s", logs.String())
		}
		_, release := h.subscribeStreams()
		defer release()
		clock.advance(59 * time.Second)
		time.Sleep(time.Second)
		synctest.Wait()
		clock.advance(2 * time.Second)
		time.Sleep(time.Second)
		synctest.Wait()
		got := logs.String()
		for _, line := range []string{
			"session lease expired: execution=" + heartbeating["execution_id"].(string) + " heartbeat_mode=true renewal_age_ms=61000 overdue_ms=1000 expire_gap_ms=2000\n",
			"session lease expired: execution=" + hookOnly["execution_id"].(string) + " heartbeat_mode=false renewal_age_ms=901000 overdue_ms=1000 expire_gap_ms=2000\n",
		} {
			if !strings.Contains(got, line) {
				t.Fatalf("missing %q in %s", line, got)
			}
		}
		if strings.Count(got, "session lease expired:") != 2 || strings.Contains(got, "session generation advanced") {
			t.Fatalf("expiry diagnostics not independent of replacements: %s", got)
		}
	})
}

type gatedHeartbeatClock struct {
	generationClock
	beforeTick func()
}

func (c *gatedHeartbeatClock) Tick() int64 {
	c.beforeTick()
	return c.generationClock.Tick()
}

func TestHeartbeatOutlivesClientCancelButNotItsOwnWriterBudget(t *testing.T) {
	for _, tc := range []struct {
		name, op, timing string
		queue            bool
		held             time.Duration
		status           int
	}{
		{"queued heartbeat", "heartbeat", "lock_wait_ms=3000 total_ms=3000", true, 3 * time.Second, http.StatusOK},
		{"slow under the lock", "heartbeat", "lock_wait_ms=0 total_ms=3000", false, 3 * time.Second, http.StatusOK},
		{"writer outlasts budget", "heartbeat", "lock_wait_ms=30000 total_ms=30000", true, 31 * time.Second, http.StatusBadRequest},
		{"ordinary write stays canceled", "end", "", true, 3 * time.Second, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clock := &gatedHeartbeatClock{generationClock: generationClock{now: time.Unix(1800000000, 0)}, beforeTick: func() {}}
				h, server := idleMemoryHubClock(t, clock)
				var logs bytes.Buffer
				h.Log = log.New(&logs, "", 0)
				bound := register(t, server, 1)
				ex := bound["execution_id"].(string)
				path := "/v1/executions/" + ex
				request(t, server, "POST", path+"/heartbeat", map[string]any{"generation": 1, "source": "shim"}, http.StatusOK)
				clock.advance(40 * time.Second)

				locked, release := make(chan struct{}), make(chan struct{})
				clock.beforeTick = sync.OnceFunc(func() { close(locked); <-release })
				unlock := sync.OnceFunc(func() { close(release) })
				defer unlock()
				writerDone := make(chan error, 1)
				if tc.queue {
					go func() {
						_, err := h.store.Call(context.Background(), "status", store.Request{})
						writerDone <- err
					}()
					<-locked
				}
				arrived := make(chan struct{})
				h.call = func(ctx context.Context, op string, req store.Request) (map[string]any, error) {
					close(arrived)
					return h.store.Call(ctx, op, req)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1"+path+"/"+tc.op, strings.NewReader(`{"generation":1,"source":"shim"}`))
				req.Header.Set("Authorization", "Bearer test-secret")
				w := httptest.NewRecorder()
				done := make(chan struct{})
				go func() { h.ServeHTTP(w, req); close(done) }()
				<-arrived
				if !tc.queue {
					<-locked
				}
				synctest.Wait()
				cancel()
				time.Sleep(tc.held)
				if tc.status != http.StatusOK {
					synctest.Wait()
					select {
					case <-done:
					default:
						t.Error("canceled write did not leave the writer queue")
					}
				}
				unlock()
				<-done
				if tc.queue {
					if err := <-writerDone; err != nil {
						t.Fatal(err)
					}
				}
				if w.Code != tc.status {
					t.Fatalf("status %d, want %d: %s", w.Code, tc.status, w.Body)
				}
				got := logs.String()
				if tc.timing != "" {
					if strings.Count(got, "heartbeat slow:") != 1 || !strings.Contains(got, tc.timing) || !strings.Contains(got, `execution="`+ex+`"`) {
						t.Fatalf("wrong slow-heartbeat evidence: %s", got)
					}
				} else if strings.Contains(got, "heartbeat slow:") {
					t.Fatalf("ordinary write logged as a heartbeat: %s", got)
				}
				authority := store.Request{ExecutionID: ex, Generation: 1}
				if _, err := h.store.Call(t.Context(), "validate", authority); err != nil {
					t.Fatalf("the generation was ended before its lease: %v", err)
				}
				clock.advance(21 * time.Second)
				_, err := h.store.Call(t.Context(), "validate", authority)
				if tc.status == http.StatusOK {
					if err != nil {
						t.Fatalf("canceled client failed to renew its lease: %v", err)
					}
				} else if obsolete, ok := err.(*store.Error); !ok || obsolete.Code != "lost" {
					t.Fatalf("uncommitted heartbeat renewed the lease: %v", err)
				}
			})
		})
	}
}

func TestGenerationBumpLogsItsCauseWithoutSessionContent(t *testing.T) {
	clock := &generationClock{now: time.Unix(1800000000, 0)}
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	h := New(s, "sensitive-token", []string{"127.0.0.1"})
	var logs bytes.Buffer
	h.Log = log.New(&logs, "", 0)
	call := func(method, path string, req map[string]any, want int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer sensitive-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: status %d: %s", path, w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	registration := map[string]any{"client": "sensitive-client", "session_id": "sensitive-session", "host": "sensitive-host", "cwd": "/sensitive-path", "worktree": "/sensitive-path", "source": "hook", "body": "sensitive-body"}
	first := call("POST", "/v1/sessions", registration, 200)
	initialID := first["execution_id"].(string)
	for range 5 {
		call("POST", "/v1/sessions", registration, 200)
	}
	if strings.Contains(logs.String(), "session generation advanced") {
		t.Fatalf("ordinary registration logged a bump: %s", logs.String())
	}
	call("POST", "/v1/executions/"+initialID+"/heartbeat", map[string]any{"generation": 1, "source": "watch"}, 200)
	clock.advance(61 * time.Second)
	registration["generation"] = 1
	call("POST", "/v1/sessions", registration, http.StatusConflict)
	registration["generation"], registration["retry_generation"] = 0, 1
	second := call("POST", "/v1/sessions", registration, 200)
	if second["generation"] != float64(2) || second["execution_id"] == initialID {
		t.Fatalf("replacement: %v", second)
	}
	for range 5 {
		call("POST", "/v1/sessions", registration, 200)
	}
	line := logs.String()
	for _, want := range []string{"session generation advanced", "reason=lease_expired", "proof=stale_retry", "source=hook", "operation=sessions", "previous_generation=1", "generation=2", "previous_execution=" + initialID, "execution=" + second["execution_id"].(string)} {
		if !strings.Contains(line, want) {
			t.Fatalf("missing %q in %s", want, line)
		}
	}
	if strings.Count(line, "session generation advanced") != 1 {
		t.Fatalf("duplicate bump diagnostics: %s", line)
	}
	if strings.Contains(line, "sensitive-") {
		t.Fatalf("session data leaked to diagnostic: %s", line)
	}
	call("POST", "/v1/executions/"+second["execution_id"].(string)+"/end", map[string]any{"generation": 2}, 200)
	delete(registration, "retry_generation") // An older client sends no diagnostic marker.
	registration["source"] = "hook"
	registration["kind"] = "before"
	registration["status"] = map[string]string{}
	third := call("POST", "/v1/shell/reconcile", registration, 200)["session"].(map[string]any)
	if third["generation"] != float64(3) || third["execution_id"] == second["execution_id"] {
		t.Fatalf("shell registration did not replace its ended session: %v", third)
	}
	line = logs.String()
	for _, want := range []string{"operation=reconcile reason=ended proof=absent source=hook", "previous_generation=2", "generation=3"} {
		if !strings.Contains(line, want) {
			t.Fatalf("missing %q in %s", want, line)
		}
	}
	if strings.Count(line, "session generation advanced") != 2 || strings.Contains(line, "sensitive-") {
		t.Fatalf("shell diagnostics duplicated or leaked input: %s", line)
	}
}

func TestRegistrationRoutesReportAndEnforceTheGenerationFloor(t *testing.T) {
	for _, route := range []struct {
		path    string
		outside bool
		shell   bool
		scope   *store.ShellScope
	}{
		{path: "/v1/sessions"},
		{path: "/v1/sessions/outside", outside: true},
		{path: "/v1/shell/reconcile", shell: true},
		{path: "/v1/shell/scoped", shell: true, scope: &store.ShellScope{Mode: "dirty"}},
	} {
		t.Run(route.path, func(t *testing.T) {
			_, server := setup(t)
			registration := store.Request{Client: "claude", SessionID: "session", Host: "host", Cwd: "/project", Worktree: "/project", Source: "hook", Kind: "before", Scope: route.scope}
			if route.outside {
				registration.Worktree = ""
			}
			refuse := func(generation, floor int64, highest float64) {
				t.Helper()
				r := registration
				r.Generation, r.RetryGeneration = generation, floor
				out := request(t, server, http.MethodPost, route.path, r, http.StatusConflict)
				got, _ := out["error"].(map[string]any)
				details, _ := got["details"].(map[string]any)
				if got["code"] != "lost" || details["highest_generation"] != highest {
					t.Fatalf("refused generation %d with floor %d: %v, want lost with highest_generation %v", generation, floor, out, highest)
				}
			}
			register := func(floor int64) map[string]any {
				t.Helper()
				r := registration
				r.RetryGeneration = floor
				out := request(t, server, http.MethodPost, route.path, r, http.StatusOK)
				if route.shell {
					return out["session"].(map[string]any)
				}
				return out
			}
			refuse(3, 0, 0)
			refuse(0, 1, 0)
			first := register(0)
			refuse(3, 0, 1)
			refuse(0, 3, 1)
			if resumed := register(1); resumed["execution_id"] != first["execution_id"] || resumed["generation"] != float64(1) {
				t.Fatalf("equal floor did not preserve the active generation: %v", resumed)
			}
			request(t, server, http.MethodPost, "/v1/executions/"+first["execution_id"].(string)+"/end", authority(first), http.StatusOK)
			refuse(3, 0, 1)
			// Even though the next generation would meet this floor, retained history must meet it too.
			refuse(0, 2, 1)
			status := request(t, server, http.MethodGet, "/v1/status", nil, http.StatusOK)
			if count := status["counts"].(map[string]any)["Execution"]; count != float64(1) {
				t.Fatalf("a refusal created an Execution: %v", status)
			}
			second := register(1)
			if second["execution_id"] == first["execution_id"] || second["generation"] != float64(2) {
				t.Fatalf("a retry with sufficient retained history did not advance: %v", second)
			}
			refuse(1, 0, 2)
			if resumed := register(1); resumed["execution_id"] != second["execution_id"] || resumed["generation"] != float64(2) {
				t.Fatalf("a stale retry below the current generation did not resume it: %v", resumed)
			}
		})
	}
}

func TestEndedThroughFloorIsStrictOnRegistrationRoutes(t *testing.T) {
	for _, route := range []struct {
		path    string
		outside bool
		shell   bool
		scope   *store.ShellScope
	}{
		{path: "/v1/sessions"},
		{path: "/v1/sessions/outside", outside: true},
		{path: "/v1/shell/reconcile", shell: true},
		{path: "/v1/shell/scoped", shell: true, scope: &store.ShellScope{Mode: "dirty"}},
	} {
		t.Run(route.path, func(t *testing.T) {
			_, server := setup(t)
			registration := store.Request{Client: "claude", SessionID: "session", Host: "host", Cwd: "/project", Worktree: "/project", Source: "hook", Kind: "before", Scope: route.scope}
			if route.outside {
				registration.Worktree = ""
			}
			call := func(r store.Request, status int) map[string]any {
				t.Helper()
				return request(t, server, http.MethodPost, route.path, r, status)
			}
			session := func(out map[string]any) map[string]any {
				t.Helper()
				if route.shell {
					return out["session"].(map[string]any)
				}
				return out
			}
			refuse := func(r store.Request, highest float64) {
				t.Helper()
				out := call(r, http.StatusConflict)
				failure := out["error"].(map[string]any)
				details := failure["details"].(map[string]any)
				if failure["code"] != "lost" || details["highest_generation"] != highest || details["reason"] != "ended_through" {
					t.Fatalf("strict-floor refusal = %v, want lost with highest_generation %v and ended_through reason", out, highest)
				}
			}

			first := session(call(registration, http.StatusOK))
			strict := registration
			strict.EndedThrough = 1
			refuse(strict, 1)
			inclusive := registration
			inclusive.RetryGeneration = 1
			if resumed := session(call(inclusive, http.StatusOK)); resumed["execution_id"] != first["execution_id"] || resumed["generation"] != float64(1) {
				t.Fatalf("inclusive retry semantics changed: %v", resumed)
			}
			request(t, server, http.MethodPost, "/v1/executions/"+first["execution_id"].(string)+"/end", authority(first), http.StatusOK)

			tooEarly := registration
			tooEarly.EndedThrough = 2
			refuse(tooEarly, 1)
			successor := registration
			successor.EndedThrough = 1
			second := session(call(successor, http.StatusOK))
			if second["generation"] != float64(2) || second["execution_id"] == first["execution_id"] {
				t.Fatalf("ordinary successor above the marker = %v", second)
			}
			strict.EndedThrough = 2
			refuse(strict, 2)
			negative := registration
			negative.EndedThrough = -1
			call(negative, http.StatusBadRequest)
			status := request(t, server, http.MethodGet, "/v1/status", nil, http.StatusOK)
			if count := status["counts"].(map[string]any)["Execution"]; count != float64(2) {
				t.Fatalf("strict-floor refusals created an Execution: %v", status)
			}
		})
	}
}
