package binding

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

// An Execution of its own names the repository it runs in, as a hook's does, so its mail
// and claims land in the right place; and a hub that refuses it is said, not swallowed.
func TestAnOwnExecutionNamesItsRepositoryAndAHubRefusalIsSaid(t *testing.T) {
	hub := &scriptedHub{binds: []string{"unbound"}}
	r := resolverFor(t, hub, "grok", map[string]string{"GROK_SESSION_ID": "s2"}, proc.Ancestor{})
	source := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "trunk"}, {"remote", "add", "origin", source}} {
		if out, err := exec.Command("git", append([]string{"-C", r.CWD}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	if _, err := r.Resolve(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if hub.session.Worktree == "" || hub.session.CommonDir == "" || hub.session.Branch != "trunk" || hub.session.OriginFolder != filepath.ToSlash(source) {
		t.Fatalf("%+v", hub.session)
	}
	refusing := &scriptedHub{binds: []string{"unbound"}, register: "denied"}
	if _, err := resolverFor(t, refusing, "copilot", map[string]string{"COPILOT_AGENT_SESSION_ID": "s3"}, proc.Ancestor{}).Resolve(context.Background(), ""); !IsCode(err, "denied") {
		t.Fatal(err)
	}
}

func TestMCPFallbackUsesOnlyTheHostContextForAnEphemeralCheckout(t *testing.T) {
	checkout := t.TempDir()
	if out, err := exec.Command("git", "-C", checkout, "init", "-q", "-b", "trunk").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	const host = "ephemeral-host"
	for _, tc := range []struct {
		name, value         string
		outside, succession bool
	}{
		{name: "opted in", value: "1", outside: true},
		{name: "opted in with succession", value: "1", outside: true, succession: true},
		{name: "unset"},
		{name: "other value", value: "true"},
		{name: "trailing space", value: "1 "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRestartableBindingHub(t)
			env := map[string]string{"GROK_SESSION_ID": "scratch"}
			if tc.value != "" {
				env["IRIS_EPHEMERAL"] = tc.value
			}
			r := &Resolver{
				Hub:    &hubclient.Client{Config: config{h.srv.URL}},
				Client: "grok", Host: host, CWD: checkout,
				Getenv:            func(key string) string { return env[key] },
				SuccessionEnabled: func(context.Context) bool { return tc.succession },
			}
			b, err := r.Resolve(t.Context(), "")
			if err != nil || b.Outside != tc.outside || b.ExecutionID == "" || b.HookSeen {
				t.Fatalf("MCP fallback = %+v, %v", b, err)
			}
			view, err := h.store.Call(t.Context(), "ui_overview", store.Request{})
			if err != nil {
				t.Fatal(err)
			}
			repos := view["repositories"].([]map[string]any)
			if len(repos) != 1 || repos[0]["id"] != b.RepositoryID {
				t.Fatalf("repositories = %+v, binding = %+v", repos, b)
			}
			requests := h.sessions()
			if len(requests) != 1 {
				t.Fatalf("MCP fallback registrations = %+v", requests)
			}
			req := requests[0]
			if req.SuccessionProof != tc.succession {
				t.Fatalf("MCP fallback sent the wrong succession opt-in: %+v", req)
			}
			if tc.outside {
				if req.Worktree != "" || req.CommonDir != "" || req.Branch != "" || repos[0]["kind"] != "outside" || repos[0]["name"] != "outside git on "+host {
					t.Fatalf("ephemeral fallback registered checkout data: %+v, request = %+v", repos[0], req)
				}
			} else if req.Worktree == "" || req.Branch != "trunk" || repos[0]["kind"] != "repository" {
				t.Fatalf("ordinary fallback lost its checkout: %+v, request = %+v", repos[0], req)
			}
		})
	}
	t.Run("hub without outside registration", func(t *testing.T) {
		h := &scriptedHub{binds: []string{"unbound"}, older: true}
		r := resolverFor(t, h, "grok", map[string]string{"GROK_SESSION_ID": "scratch", "IRIS_EPHEMERAL": "1"}, proc.Ancestor{})
		r.CWD = checkout
		b, err := r.Resolve(t.Context(), "")
		if !hubclient.OlderHub(err) || b.ExecutionID != "" || len(h.routes) != 0 {
			t.Fatalf("legacy hub fallback = %+v, %v, accepted registration routes %v", b, err, h.routes)
		}
	})
}

// The grace period ends with the call that waits in it: a caller that gives up is told Iris is
// still binding and to retry, and nothing is registered.
func TestTheGracePeriodEndsWithItsCaller(t *testing.T) {
	for _, ending := range []string{"cancel", "deadline"} {
		t.Run(ending, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub := &scriptedHub{binds: []string{"unbound", "unbound", "unbound", "unbound", "unbound"}}
				var hubMu sync.Mutex
				// Keep the refusal inside the virtual-time bubble. A real HTTP
				// handshake can consume the caller's deadline before grace begins.
				r := &Resolver{
					Hub: &hubclient.Client{Config: config{"http://127.0.0.1"}, HTTP: &http.Client{Transport: adoptionTransport(func(req *http.Request) (*http.Response, error) {
						hubMu.Lock()
						defer hubMu.Unlock()
						w := httptest.NewRecorder()
						hub.ServeHTTP(w, req)
						return w.Result(), nil
					})}},
					Client: "claude", Grace: time.Minute,
					Getenv: func(key string) string {
						if key == "CLAUDE_CODE_SESSION_ID" {
							return "s"
						}
						return ""
					},
				}
				var ctx context.Context
				var cancel context.CancelFunc
				if ending == "deadline" {
					ctx, cancel = context.WithTimeout(context.Background(), 150*time.Millisecond)
				} else {
					ctx, cancel = context.WithCancel(context.Background())
				}
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, err := r.Resolve(ctx, "")
					done <- err
				}()
				synctest.Wait()
				hubMu.Lock()
				binds := len(hub.bound)
				hubMu.Unlock()
				if binds != 1 {
					t.Fatalf("grace must wait after the initial refusal: %d binds", binds)
				}
				select {
				case err := <-done:
					t.Fatalf("grace ended before its caller: %v registered %+v", err, hub.session)
				default:
				}
				if ending == "deadline" {
					<-ctx.Done()
				} else {
					cancel()
				}
				err := <-done
				if !IsCode(err, "unbound") || !strings.Contains(err.Error(), "still binding this session; retry in a few seconds") || hub.session != nil {
					t.Fatalf("%v registered %+v", err, hub.session)
				}
			})
		})
	}
}

// With no way to look up the client process, that rung is skipped rather than failing.
func TestNoProcessLookupSkipsThatRung(t *testing.T) {
	hub := &scriptedHub{binds: []string{"unbound"}}
	r := resolverFor(t, hub, "codex", nil, proc.Ancestor{})
	r.Ancestor = nil
	if _, err := r.Resolve(context.Background(), ""); !IsCode(err, "unbound") || len(hub.bound) != 0 {
		t.Fatalf("%v, binds %v", err, hub.bound)
	}
}

// Until a hook registers, the heartbeat keeps this process's own Execution: giving it up
// with nothing to move to would leave the session without one.
func TestAnOwnExecutionIsKeptUntilTheHooksAppears(t *testing.T) {
	hub := &scriptedHub{binds: []string{"unbound", "unbound"}}
	r := resolverFor(t, hub, "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "s"}, proc.Ancestor{})
	mine, err := r.Resolve(context.Background(), "")
	if err != nil || !r.own {
		t.Fatalf("%+v %v", mine, err)
	}
	r.adopt(context.Background())
	if !r.own || r.bound != mine {
		t.Fatalf("gave up %+v for nothing: %+v", mine, r.bound)
	}
}

// A directory with no .git above it registers on the outside route; a hub without that route
// takes the same request on the session route and is said once; and a checkout Iris cannot read
// registers nothing (ADR 034).
func TestAnOwnExecutionOutsideGitRegistersOnItsRoute(t *testing.T) {
	hub := &scriptedHub{binds: []string{"unbound"}}
	r := resolverFor(t, hub, "grok", map[string]string{"GROK_SESSION_ID": "s"}, proc.Ancestor{})
	if _, err := r.Resolve(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if len(hub.routes) != 1 || hub.routes[0] != "/v1/sessions/outside" || hub.session.Worktree != "" || hub.session.CommonDir != "" {
		t.Fatalf("%v %+v", hub.routes, hub.session)
	}
	older := &scriptedHub{binds: []string{"unbound", "unbound", "unbound"}, older: true, register: "denied"}
	var said []string
	env := map[string]string{"GROK_SESSION_ID": "s"}
	r = resolverFor(t, older, "grok", env, proc.Ancestor{})
	r.Observe = func(text string) { said = append(said, text) }
	// A legacy registration the hub refuses is not reported as made.
	if _, err := r.Resolve(context.Background(), ""); !IsCode(err, "denied") || len(said) != 0 {
		t.Fatalf("%v, said %v", err, said)
	}
	older.register = ""
	older.routes = nil
	if _, err := r.Resolve(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	// A fresh native session may bootstrap, while the old generation remains process proof
	// for its own session. The hub warning is still said only once per process.
	r.bound = Bound{}
	env["GROK_SESSION_ID"] = "another-session"
	if _, err := r.Resolve(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if len(older.routes) != 2 || older.routes[0] != "/v1/sessions" || older.session.SessionID != "another-session" || len(said) != 1 || said[0] != ObservedOlderHub {
		t.Fatalf("routes %v, said %v", older.routes, said)
	}
	unreadable := &scriptedHub{binds: []string{"unbound"}}
	r = resolverFor(t, unreadable, "grok", map[string]string{"GROK_SESSION_ID": "s"}, proc.Ancestor{})
	if err := os.WriteFile(filepath.Join(r.CWD, ".git"), []byte("not a link\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve(context.Background(), ""); !errors.Is(err, gitinfo.ErrUnreadable) || len(unreadable.routes) != 0 {
		t.Fatalf("%v %v", err, unreadable.routes)
	}
}

// A binding of an Execution outside git says so; a refresh from a hub that omits it, as an older
// one does, clears it.
func TestTheOutsideFlagFollowsTheHub(t *testing.T) {
	var outside bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := map[string]any{"execution_id": "ex", "generation": 1}
		if outside {
			answer["outside_git"] = true
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(srv.Close)
	r := &Resolver{Hub: &hubclient.Client{Config: config{srv.URL}}, Client: "codex", Host: "host", bound: Bound{ExecutionID: "ex", Generation: 1}}
	outside = true
	if b, err := r.refresh(context.Background()); err != nil || !b.Outside {
		t.Fatalf("%+v %v", b, err)
	}
	outside = false
	if b, err := r.refresh(context.Background()); err != nil || b.Outside {
		t.Fatalf("%+v %v", b, err)
	}
}
