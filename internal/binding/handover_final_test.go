package binding

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
	"github.com/mateusz-klatt/iris/internal/store"
)

// A refusal that no retry can change ends the handover, so the stray fallback is not renewed
// for as long as the process lives. One refusal is no proof: the destination may only just have
// resumed.
func TestARepeatedRefusalSettlesThePendingFallback(t *testing.T) {
	h := &tickHub{reply: func(req *http.Request, _ map[string]any) (int, any) {
		if strings.HasSuffix(req.URL.Path, "/end") {
			return refused("bad_request")
		}
		return found("ex_hook", 1, "S")
	}}
	r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
	r.bound, r.own = Bound{ExecutionID: "ex_f", Generation: 1, Rung: 3, SessionID: "fallback"}, true
	r.adopt(t.Context())
	if r.pending == nil {
		t.Fatal("one refusal dropped the fallback and its mail")
	}
	r.adopt(t.Context())
	if r.pending != nil || r.own || r.bound.ExecutionID != "ex_hook" {
		t.Fatalf("after a repeated refusal: pending=%+v own=%t bound=%+v", r.pending, r.own, r.bound)
	}
	h.expect(t, "bind session_id=S exclude=ex_f", "/v1/executions/ex_f/end", "bind session_id=S exclude=ex_f",
		"/v1/executions/ex_f/end", "bind session_id=S exclude=ex_f")
}

// Only two refusals in a row of the same destination, named by the lookup both times, settle it.
func TestAnInterruptedRefusalDoesNotSettleTheFallback(t *testing.T) {
	type answer struct{ end, named string }
	for _, tc := range []struct {
		name string
		then []answer
	}{
		{"the lookup stops naming it", []answer{{"bad_request", ""}, {"bad_request", "ex_a"}}},
		{"another answer comes between", []answer{{"lost", "ex_a"}, {"bad_request", "ex_a"}}},
		{"a new destination replaces it", []answer{{"bad_request", "ex_b"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := answer{"bad_request", "ex_a"}
			h := &tickHub{reply: func(req *http.Request, _ map[string]any) (int, any) {
				if strings.HasSuffix(req.URL.Path, "/end") {
					return refused(now.end)
				}
				if now.named == "" {
					return refused("unbound")
				}
				return found(now.named, 1, "S")
			}}
			r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
			r.pending = &handover{from: Bound{ExecutionID: "ex_f", Generation: 1}, to: Bound{ExecutionID: "ex_a", Generation: 1}}
			r.adopt(t.Context())
			for _, now = range tc.then {
				if now.named == "ex_b" {
					r.markLostHeld(Bound{ExecutionID: "ex_a", Generation: 1}, false)
				}
				r.adopt(t.Context())
				if r.pending == nil {
					t.Fatalf("settled after %+v", now)
				}
			}
			r.adopt(t.Context())
			if r.pending != nil {
				t.Fatalf("a second refusal in a row did not settle it: %+v", r.pending)
			}
		})
	}
}

// After a hub restart the end route answers lost for a fallback that is only recovering. The
// tick's heartbeat resumes it, and the next tick delivers its mail.
func TestAHandoverSurvivesAHubRestart(t *testing.T) {
	for _, before := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending before the restart %t", before), func(t *testing.T) {
			hub := newLiveHub(t)
			r := tickResolver(hub.client(), "claude", sessionS, proc.Ancestor{PID: 42, StartMS: 77})
			r.CWD = t.TempDir()
			mine, err := r.Resolve(t.Context(), "")
			if err != nil || !r.own {
				t.Fatalf("no fallback: %+v, own=%t, %v", mine, r.own, err)
			}
			call := func(op string, req store.Request) map[string]any {
				t.Helper()
				out, err := hub.s.Call(t.Context(), op, req)
				if err != nil {
					t.Fatalf("%s: %v", op, err)
				}
				return out
			}
			sender := call("sessions", store.Request{Client: "codex", Host: "host", SessionID: "sender", Cwd: r.CWD})
			call("messages", store.Request{ExecutionID: sender["execution_id"].(string), Generation: 1, Key: "m", To: []string{mine.Agent.Name}, Subject: "s", Body: "b"})
			hook := store.Request{Client: "claude", Host: r.Host, Cwd: r.CWD, SessionID: "real", Source: "hook", ClientPID: 42, ClientPIDStartMS: 77}
			if before {
				call("sessions", hook)
				hook.Generation = 1
				base, down := r.Hub.HTTP.Transport, true
				r.Hub.HTTP.Transport = adoptionTransport(func(req *http.Request) (*http.Response, error) {
					if down && strings.HasSuffix(req.URL.Path, "/end") {
						down = false
						return nil, errors.New("handover interrupted before reaching hub")
					}
					return base.RoundTrip(req)
				})
				r.adopt(t.Context())
				if r.pending == nil {
					t.Fatal("the interrupted handover did not stay pending")
				}
			}
			hub.restart(t)
			session := call("sessions", hook)
			ticks := 0
			r.Maintain(t.Context(), "shim", time.Millisecond, func() bool { ticks++; return ticks <= 3 }, func() {})
			got := call("inbox", store.Request{ExecutionID: session["execution_id"].(string)})["deliveries"].([]map[string]any)
			if len(got) != 1 || r.pending != nil || r.Lost() {
				t.Fatalf("%d deliveries reached the session, pending=%+v lost=%t", len(got), r.pending, r.Lost())
			}
		})
	}
}

// The hub refuses a destination that has just gone in the same words. That is not final: the
// fallback keeps its mail until the session's next Execution can take it.
func TestAHandoverFollowsTheSessionToItsNextExecution(t *testing.T) {
	current, gone := "ex_old", false
	var took []string
	h := &tickHub{}
	h.reply = func(req *http.Request, body map[string]any) (int, any) {
		if strings.HasSuffix(req.URL.Path, "/end") {
			to := body["hand_over"].(string)
			if to != current || gone {
				return refused("bad_request")
			}
			took = append(took, to)
			return leaseGranted()
		}
		if gone {
			return refused("unbound")
		}
		return found(current, 1, "S")
	}
	r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
	from := Bound{ExecutionID: "ex_f", Generation: 1}
	r.bound = Bound{ExecutionID: "ex_old", Generation: 1, Rung: 2, SessionID: "S"}
	r.pending = &handover{from: from, to: r.bound}
	gone = true

	r.adopt(t.Context())
	if r.pending == nil {
		t.Fatal("a destination that has just gone dropped the fallback and its mail")
	}
	r.markLostHeld(r.bound, false)
	r.adopt(t.Context())
	if r.pending == nil || r.pending.from != from {
		t.Fatalf("no session to hand over to, yet pending=%+v", r.pending)
	}
	current, gone = "ex_new", false
	r.adopt(t.Context())
	if r.pending != nil || r.bound.ExecutionID != "ex_new" || r.Lost() || len(took) != 1 || took[0] != "ex_new" {
		t.Fatalf("pending=%+v bound=%+v lost=%t handed to %v", r.pending, r.bound, r.Lost(), took)
	}
}

// Only without a pending handover does the tick look up a lost session again, so one whose
// fallback a heartbeat confirmed gone must end, with or without a destination.
func TestAHandoverWhoseFallbackIsLostIsDropped(t *testing.T) {
	for _, destinationLost := range []bool{false, true} {
		t.Run(fmt.Sprintf("destination lost %t", destinationLost), func(t *testing.T) {
			h := &tickHub{reply: func(req *http.Request, _ map[string]any) (int, any) {
				if strings.HasSuffix(req.URL.Path, "/end") {
					return refused("lost")
				}
				return refused("unbound")
			}}
			r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
			r.pending = &handover{from: Bound{ExecutionID: "ex_f", Generation: 1}, to: Bound{ExecutionID: "ex_hook", Generation: 1}}
			want := "/v1/executions/ex_f/end"
			if destinationLost {
				r.markLostHeld(r.pending.to, false)
				want = "bind session_id=S exclude=ex_f"
			}
			r.adopt(t.Context())
			if r.pending == nil {
				t.Fatal("the fallback and its mail were dropped before a heartbeat confirmed the loss")
			}
			r.markLostHeld(r.pending.from, false)
			r.adopt(t.Context())
			if r.pending != nil {
				t.Fatalf("pending=%+v", r.pending)
			}
			h.expect(t, want, want)
		})
	}
}

// The hub can still name a destination that a heartbeat has already found lost.
func TestAHandoverDoesNotReturnToALostDestination(t *testing.T) {
	h := &tickHub{reply: func(*http.Request, map[string]any) (int, any) { return found("ex_old", 1, "S") }}
	r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
	r.pending = &handover{from: Bound{ExecutionID: "ex_f", Generation: 1}, to: Bound{ExecutionID: "ex_old", Generation: 1}}
	r.markLostHeld(r.pending.to, false)
	r.adopt(t.Context())
	if r.pending == nil || r.bound.ExecutionID != "" {
		t.Fatalf("pending=%+v bound=%+v", r.pending, r.bound)
	}
	h.expect(t, "bind session_id=S exclude=ex_f")
}

func TestOptedHandoverFollowsAYoungerGeneration(t *testing.T) {
	hub := newLiveHub(t)
	r, mine, _, prefix := optedAdoptionFallback(t, hub)
	first := adoptionHook(t, hub, r)
	base := r.Hub.HTTP.Transport
	interrupt := true
	r.Hub.HTTP.Transport = adoptionTransport(func(req *http.Request) (*http.Response, error) {
		if interrupt && strings.HasSuffix(req.URL.Path, "/end") {
			interrupt = false
			return nil, errors.New("handover interrupted before reaching hub")
		}
		return base.RoundTrip(req)
	})
	r.adopt(t.Context())
	if r.pending == nil || r.pending.to.ExecutionID != first {
		t.Fatalf("the first handover did not stay pending: %+v", r.pending)
	}

	// The session ends and starts again before the handover is retried.
	if _, err := hub.s.Call(t.Context(), "end", store.Request{ExecutionID: first, Generation: 1}); err != nil {
		t.Fatal(err)
	}
	next, err := hub.s.Call(t.Context(), "sessions", store.Request{
		Client: r.Client, Host: r.Host, Cwd: r.CWD, SessionID: adoptionSession, Source: "hook",
		ClientPID: 42, ClientPIDStartMS: 77, EndedThrough: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	second := next["execution_id"].(string)
	exact, err := sessionproof.EncodeRecord(sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: second})
	if err != nil {
		t.Fatal(err)
	}
	writeBindingEvidence(t, prefix, "2\n")
	writeBindingEvidence(t, prefix+".ended", "1\n")
	writeBindingEvidence(t, prefix+".execution", string(exact))

	r.adopt(t.Context())
	if r.pending != nil || r.bound.ExecutionID != second || r.bound.Generation != 2 || r.own {
		t.Fatalf("pending=%+v bound=%+v own=%t", r.pending, r.bound, r.own)
	}
	if _, err := hub.s.Call(t.Context(), "validate", store.Request{ExecutionID: mine.ExecutionID, Generation: 1}); err == nil {
		t.Fatal("the fallback is still live after its handover")
	}
}

// With succession on, a hub restart must not strand mail in a Claude Code MCP fallback:
// 1. pending handover when the hook Execution is already live finishes on tick 1 without resuming;
// 2. pending handover when both fallback and hook are recovering reattaches both and delivers;
// 3. a hook registering between adopt and heartbeat on tick 1 leaves the fallback alive for tick 2;
// 4. a pure no-hook fallback resumes across the restart and keeps reading its mail (#776).
func TestOptedHandoverSurvivesAHubRestart(t *testing.T) {
	registerHookWithEvidence := func(t *testing.T, hub *liveHub, r *Resolver, prefix string) string {
		t.Helper()
		id := adoptionHook(t, hub, r)
		exact, err := sessionproof.EncodeRecord(sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 1, ExecutionID: id,
		})
		if err != nil {
			t.Fatal(err)
		}
		writeBindingEvidence(t, prefix, "1\n")
		writeBindingEvidence(t, prefix+".execution", string(exact))
		return id
	}
	sendMail := func(t *testing.T, hub *liveHub, cwd, to, key string) {
		t.Helper()
		sender, err := hub.s.Call(t.Context(), "sessions", store.Request{Client: "codex", Host: "host", SessionID: "sender-" + key, Cwd: cwd})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := hub.s.Call(t.Context(), "messages", store.Request{
			ExecutionID: sender["execution_id"].(string), Generation: 1, Key: key, To: []string{to}, Subject: key, Body: "body",
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name           string
		pending        bool
		liveAfterStart bool
		hookMidTick    bool
		noHook         bool
		maxTicks       int
	}{
		{name: "pending handover with live destination on tick 1", pending: true, liveAfterStart: true, maxTicks: 1},
		{name: "pending handover with both recovering on tick 1", pending: true, liveAfterStart: false, maxTicks: 3},
		{name: "hook registers between adopt and heartbeat on tick 1", hookMidTick: true, maxTicks: 3},
		{name: "pure no-hook fallback across restart", noHook: true, maxTicks: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := newLiveHub(t)
			r, mine, _, prefix := optedAdoptionFallback(t, hub)
			sendMail(t, hub, r.CWD, mine.Agent.Name, "fallback-mail")
			var hookID string
			if tc.pending {
				hookID = registerHookWithEvidence(t, hub, r, prefix)
				base := r.Hub.HTTP.Transport
				interrupt := true
				r.Hub.HTTP.Transport = adoptionTransport(func(req *http.Request) (*http.Response, error) {
					if interrupt && strings.HasSuffix(req.URL.Path, "/end") {
						interrupt = false
						return nil, errors.New("handover interrupted before reaching hub")
					}
					return base.RoundTrip(req)
				})
				r.adopt(t.Context())
				if r.pending == nil {
					t.Fatal("interrupted handover did not stay pending")
				}
				r.Hub.HTTP.Transport = base
			}
			hub.restart(t)
			if tc.liveAfterStart {
				if _, err := hub.s.Call(t.Context(), "sessions", store.Request{
					Client: r.Client, Host: r.Host, Cwd: r.CWD, SessionID: adoptionSession, Source: "hook",
					ClientPID: 42, ClientPIDStartMS: 77, Generation: 1,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.hookMidTick {
				base := r.Hub.HTTP.Transport
				registered := false
				r.Hub.HTTP.Transport = adoptionTransport(func(req *http.Request) (*http.Response, error) {
					if !registered && req.URL.Path == "/v1/executions/"+mine.ExecutionID+"/heartbeat" {
						registered = true
						hookID = registerHookWithEvidence(t, hub, r, prefix)
					}
					return base.RoundTrip(req)
				})
			}

			ticks := 0
			r.Maintain(t.Context(), "shim", time.Millisecond, func() bool { ticks++; return ticks <= tc.maxTicks }, func() {})
			if r.Lost() {
				t.Fatalf("binding lost after restart: bound=%+v pending=%+v", r.bound, r.pending)
			}
			if tc.noHook {
				if !r.own || r.bound.ExecutionID != mine.ExecutionID {
					t.Fatalf("no-hook fallback changed binding: own=%t bound=%+v", r.own, r.bound)
				}
				out, err := hub.s.Call(t.Context(), "inbox", store.Request{ExecutionID: mine.ExecutionID})
				if err != nil {
					t.Fatal(err)
				}
				if got := out["deliveries"].([]map[string]any); len(got) != 1 || got[0]["subject"] != "fallback-mail" {
					t.Fatalf("no-hook fallback inbox = %+v", got)
				}
				return
			}
			if r.pending != nil || r.own || r.bound.ExecutionID != hookID {
				t.Fatalf("handover did not finish: pending=%+v own=%t bound=%+v want=%s", r.pending, r.own, r.bound, hookID)
			}
			out, err := hub.s.Call(t.Context(), "inbox", store.Request{ExecutionID: hookID})
			if err != nil {
				t.Fatal(err)
			}
			if got := out["deliveries"].([]map[string]any); len(got) != 1 || got[0]["subject"] != "fallback-mail" {
				t.Fatalf("hook inbox = %+v, want fallback-mail", got)
			}
			if _, err := hub.s.Call(t.Context(), "validate", store.Request{ExecutionID: mine.ExecutionID, Generation: 1}); err == nil {
				t.Fatal("fallback is still live after handover")
			}
		})
	}
}

// A tool call (ResolveCall / inbox) arriving right after a hub restart and before the first
// Maintain tick must resume this process's own classified Claude MCP fallback through heartbeat
// and exact-pair rebind without dropping r.own, so mail is readable immediately and a later hook
// registration still completes handover (#776).
func TestOptedFallbackRecoversOnResolveCallBeforeFirstMaintain(t *testing.T) {
	hub := newLiveHub(t)
	r, mine, _, prefix := optedAdoptionFallback(t, hub)
	sender, err := hub.s.Call(t.Context(), "sessions", store.Request{Client: "codex", Host: "host", SessionID: "sender-tool", Cwd: r.CWD})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.s.Call(t.Context(), "messages", store.Request{
		ExecutionID: sender["execution_id"].(string), Generation: 1, Key: "tool-mail", To: []string{mine.Agent.Name}, Subject: "tool-mail", Body: "before first tick",
	}); err != nil {
		t.Fatal(err)
	}

	hub.restart(t)

	// An explicit execution handle pointing at the process's own fallback returns lost without
	// sending a heartbeat, and preserves the cached owned fallback for the next implicit call or tick.
	base := r.Hub.HTTP.Transport
	explicitHeartbeats := 0
	r.Hub.HTTP.Transport = adoptionTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/heartbeat") {
			explicitHeartbeats++
		}
		return base.RoundTrip(req)
	})
	if _, _, err := r.ResolveCall(t.Context(), mine.ExecutionID, "", ""); !IsCode(err, "lost") ||
		explicitHeartbeats != 0 || !r.own || r.Lost() || r.bound.ExecutionID != mine.ExecutionID {
		t.Fatalf("explicit ResolveCall before first Maintain = err %v, heartbeats=%d own=%t lost=%t bound=%+v", err, explicitHeartbeats, r.own, r.Lost(), r.bound)
	}
	r.Hub.HTTP.Transport = base

	got, primary, err := r.ResolveCall(t.Context(), "", "", "")
	if err != nil || !primary || got.ExecutionID != mine.ExecutionID || got.Generation != mine.Generation ||
		!got.Classified || got.Class.CreationSource != "mcp" || got.HookSeen || !r.own || r.Lost() {
		t.Fatalf("ResolveCall before first Maintain = (%+v, primary=%t, err=%v), own=%t lost=%t", got, primary, err, r.own, r.Lost())
	}
	inboxOut, err := hub.s.Call(t.Context(), "inbox", store.Request{ExecutionID: got.ExecutionID})
	if err != nil {
		t.Fatal(err)
	}
	if deliveries := inboxOut["deliveries"].([]map[string]any); len(deliveries) != 1 || deliveries[0]["subject"] != "tool-mail" {
		t.Fatalf("fallback inbox after ResolveCall = %+v, want tool-mail", deliveries)
	}

	// Because r.own stayed true, a later hook registration still hands over remaining unacked mail.
	hookID := adoptionHook(t, hub, r)
	exact, err := sessionproof.EncodeRecord(sessionproof.Record{
		Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 1, ExecutionID: hookID,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeBindingEvidence(t, prefix, "1\n")
	writeBindingEvidence(t, prefix+".execution", string(exact))
	ticks := 0
	r.Maintain(t.Context(), "shim", time.Millisecond, func() bool { ticks++; return ticks <= 2 }, func() {})
	if r.pending != nil || r.own || r.Lost() || r.bound.ExecutionID != hookID {
		t.Fatalf("later handover did not complete: pending=%+v own=%t lost=%t bound=%+v", r.pending, r.own, r.Lost(), r.bound)
	}
	movedOut, err := hub.s.Call(t.Context(), "inbox", store.Request{ExecutionID: hookID})
	if err != nil {
		t.Fatal(err)
	}
	if deliveries := movedOut["deliveries"].([]map[string]any); len(deliveries) != 1 || deliveries[0]["subject"] != "tool-mail" {
		t.Fatalf("hook inbox after handover = %+v, want tool-mail", deliveries)
	}

	// If the fallback was actually ended/lost at the hub, ResolveCall still drops it cleanly.
	hub2 := newLiveHub(t)
	r2, mine2, _, _ := optedAdoptionFallback(t, hub2)
	if _, err := hub2.s.Call(t.Context(), "end", store.Request{ExecutionID: mine2.ExecutionID, Generation: int64(mine2.Generation)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r2.ResolveCall(t.Context(), "", "", ""); !IsCode(err, "lost") || r2.own || !r2.Lost() {
		t.Fatalf("ended fallback ResolveCall = err %v, own=%t lost=%t, want lost", err, r2.own, r2.Lost())
	}
}

// Passing an explicit execution handle while an MCP fallback is active (for example, once the
// session's hook registers on the same process before Maintain runs adopt) must preserve the
// fallback for handover rather than orphaning its mail or handing the hook back to the fallback.
func TestAnExplicitHandleBeforeAdoptStillHandsOverTheFallback(t *testing.T) {
	t.Run("current opted hub", func(t *testing.T) {
		hub := newLiveHub(t)
		sessions, prefix, _ := bindingEvidenceFilesFor(t, "antigravity")
		r := tickResolver(hub.client(), "antigravity", map[string]string{}, proc.Ancestor{PID: 42, StartMS: 77, Name: "agy"})
		r.CWD = t.TempDir()
		r.Evidence = sessions
		r.SuccessionEnabled = func(context.Context) bool { return true }
		r.ParentAlive = func() bool { return true }
		mine, err := r.Resolve(t.Context(), "")
		if err != nil || !r.own || mine.HookSeen || !mine.Classified || mine.SessionID != "mcp-42-77" {
			t.Fatalf("expected an opted antigravity fallback: %+v, own=%t, %v", mine, r.own, err)
		}

		sender, err := hub.s.Call(t.Context(), "sessions", store.Request{Client: "codex", Host: "host", SessionID: "sender-explicit", Cwd: r.CWD})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := hub.s.Call(t.Context(), "messages", store.Request{
			ExecutionID: sender["execution_id"].(string), Generation: 1, Key: "explicit-mail",
			To: []string{mine.Agent.Name}, Subject: "explicit-mail", Body: "before adopt",
		}); err != nil {
			t.Fatal(err)
		}

		// Register the session's hook Execution on the same process (making Rung 3 ambiguous)
		// and a separate sibling Execution on another PID.
		hookOut, err := hub.s.Call(t.Context(), "sessions_outside", store.Request{
			Client: r.Client, Host: r.Host, Cwd: r.CWD, SessionID: "native", Source: "hook",
			ClientPID: 42, ClientPIDStartMS: 77, SingleSession: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		hookID := hookOut["execution_id"].(string)
		exact, err := sessionproof.EncodeRecord(sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 1, ExecutionID: hookID,
		})
		if err != nil {
			t.Fatal(err)
		}
		writeBindingEvidence(t, prefix, "1\n")
		writeBindingEvidence(t, prefix+".execution", string(exact))

		otherOut, err := hub.s.Call(t.Context(), "sessions", store.Request{
			Client: r.Client, Host: r.Host, SessionID: "other-explicit", Cwd: r.CWD,
			Source: "hook", ClientPID: 999, ClientPIDStartMS: 77,
		})
		if err != nil {
			t.Fatal(err)
		}
		otherID := otherOut["execution_id"].(string)
		otherSnap, err := sessions.InspectEvidence(r.Client, "other-explicit", time.Time{}, true, false)
		if err != nil {
			t.Fatal(err)
		}
		otherExact, err := sessionproof.EncodeRecord(sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 1, ExecutionID: otherID,
		})
		if err != nil {
			t.Fatal(err)
		}
		writeBindingEvidence(t, otherSnap.BasePath, "1\n")
		writeBindingEvidence(t, otherSnap.BasePath+".execution", string(otherExact))

		// Explicit handle selects hookID via Rung 4 and RenewExplicit puts hookID in heartbeat mode.
		explicitBound, _, err := r.ResolveCall(t.Context(), hookID, "", "")
		if err != nil || explicitBound.ExecutionID != hookID || explicitBound.Rung != 4 {
			t.Fatalf("explicit ResolveCall(hookID) = %+v, %v", explicitBound, err)
		}
		if _, err := r.RenewExplicit(t.Context(), explicitBound); err != nil {
			t.Fatalf("RenewExplicit(hookID): %v", err)
		}
		if r.own || r.fallback.ExecutionID != mine.ExecutionID {
			t.Fatalf("after explicit hookID: own=%t fallback=%+v, want own=false fallback=%s", r.own, r.fallback, mine.ExecutionID)
		}

		// Re-selecting the fallback itself restores r.own, and selecting another handle preserves mine.
		if back, _, err := r.ResolveCall(t.Context(), mine.ExecutionID, "", ""); err != nil || back.ExecutionID != mine.ExecutionID || !r.own || r.fallback.ExecutionID != "" {
			t.Fatalf("re-selecting fallback = %+v, err=%v, own=%t fallback=%+v", back, err, r.own, r.fallback)
		}
		if _, _, err := r.ResolveCall(t.Context(), hookID, "", ""); err != nil {
			t.Fatal(err)
		}
		if _, _, err := r.ResolveCall(t.Context(), otherID, "", ""); err != nil || r.fallback.ExecutionID != mine.ExecutionID {
			t.Fatalf("second explicit handle overwrote fallback: err=%v fallback=%+v", err, r.fallback)
		}

		// adopt still hands over the original fallback mine to hookID, delivering its mail and ending mine.
		r.adopt(t.Context())
		if r.own || r.fallback.ExecutionID != "" || r.pending != nil || r.bound.ExecutionID != hookID || r.bound.Rung != 3 {
			t.Fatalf("after adopt: own=%t fallback=%+v pending=%+v bound=%+v", r.own, r.fallback, r.pending, r.bound)
		}
		inboxOut, err := hub.s.Call(t.Context(), "inbox", store.Request{ExecutionID: hookID})
		if err != nil {
			t.Fatal(err)
		}
		if deliveries := inboxOut["deliveries"].([]map[string]any); len(deliveries) != 1 || deliveries[0]["subject"] != "explicit-mail" {
			t.Fatalf("hook inbox after handover = %+v, want explicit-mail", deliveries)
		}
		if _, err := hub.s.Call(t.Context(), "validate", store.Request{ExecutionID: mine.ExecutionID, Generation: 1}); err == nil {
			t.Fatal("fallback remained active after handover")
		}
	})

	t.Run("legacy unclassified hub does not reverse handover", func(t *testing.T) {
		var handovers []string
		h := &tickHub{reply: func(req *http.Request, body map[string]any) (int, any) {
			switch {
			case req.URL.Path == "/v1/bind":
				if ex, _ := body["execution"].(string); ex != "" {
					return found(ex, 1, "real")
				}
				if body["exclude"] == "ex_f" {
					return found("ex_hook", 1, "real")
				}
				return refused("ambiguous")
			case strings.HasSuffix(req.URL.Path, "/end"):
				handovers = append(handovers, req.URL.Path+"->"+body["hand_over"].(string))
				return leaseGranted()
			default:
				return leaseGranted()
			}
		}}
		r := tickResolver(h.client(), "claude", map[string]string{}, proc.Ancestor{PID: 42, StartMS: 77})
		r.bound, r.own = Bound{ExecutionID: "ex_f", Generation: 1, Rung: 3, SessionID: "mcp-42-77"}, true

		b, err := r.Resolve(t.Context(), "ex_hook")
		if err != nil || b.ExecutionID != "ex_hook" || b.Rung != 4 {
			t.Fatalf("Resolve(ex_hook) = %+v, %v", b, err)
		}
		if _, err := r.RenewExplicit(t.Context(), b); err != nil {
			t.Fatalf("RenewExplicit: %v", err)
		}
		r.adopt(t.Context())
		if len(handovers) != 1 || handovers[0] != "/v1/executions/ex_f/end->ex_hook" || r.bound.ExecutionID != "ex_hook" || r.own || r.fallback.ExecutionID != "" || r.pending != nil {
			t.Fatalf("legacy handover = %v, bound=%+v own=%t fallback=%+v pending=%+v", handovers, r.bound, r.own, r.fallback, r.pending)
		}
	})
}

// While a displaced fallback waits for the session's hook Execution to register, Maintain keeps
// renewing the fallback's lease until handover or confirmed loss, and lookupHeld waits for adopt.
func TestADisplacedFallbackIsRenewedUntilHandoverOrLoss(t *testing.T) {
	fallbackLost := false
	h := &tickHub{reply: func(req *http.Request, body map[string]any) (int, any) {
		switch {
		case req.URL.Path == "/v1/bind":
			if ex, _ := body["execution"].(string); ex != "" {
				return found(ex, 1, "other")
			}
			return refused("unbound")
		case req.URL.Path == "/v1/executions/ex_f/heartbeat" && fallbackLost:
			return refused("lost")
		default:
			return leaseGranted()
		}
	}}
	r := tickResolver(h.client(), "claude", map[string]string{}, proc.Ancestor{PID: 42, StartMS: 77})
	r.bound, r.own = Bound{ExecutionID: "ex_f", Generation: 1, Rung: 3, SessionID: "mcp-42-77"}, true

	if _, err := r.Resolve(t.Context(), "ex_other"); err != nil {
		t.Fatal(err)
	}
	// If ex_other drops before ex_f is lost, lookupHeld still leaves binding to adopt while r.fallback is live.
	r.dropHeld(Bound{ExecutionID: "ex_other", Generation: 1})
	if r.bound.ExecutionID != "" || r.fallback.ExecutionID != "ex_f" {
		t.Fatalf("after dropping ex_other: bound=%+v fallback=%+v", r.bound, r.fallback)
	}
	ticks := 0
	r.Maintain(t.Context(), "shim", time.Millisecond, func() bool { ticks++; return ticks <= 1 }, func() {})
	if r.fallback.ExecutionID != "ex_f" {
		t.Fatalf("tick 1 lost fallback: %+v", r.fallback)
	}

	// Once ex_f itself answers lost on heartbeat, dropHeld clears r.fallback so adopt stops polling.
	fallbackLost = true
	ticks = 0
	r.Maintain(t.Context(), "shim", time.Millisecond, func() bool { ticks++; return ticks <= 2 }, func() {})
	if r.fallback.ExecutionID != "" {
		t.Fatalf("lost fallback was not cleared: %+v", r.fallback)
	}
	h.expect(t,
		"bind client_pid=42 client_pid_start_ms=77",
		"bind execution=ex_other client_pid=42 client_pid_start_ms=77",
		"bind client_pid=42 client_pid_start_ms=77 exclude=ex_f",
		"beat ex_f 1 shim",
		"bind client_pid=42 client_pid_start_ms=77 exclude=ex_f",
		"beat ex_f 1 shim",
		"bind client_pid=42 client_pid_start_ms=77",
	)
}
