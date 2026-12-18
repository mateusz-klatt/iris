package binding

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
	"github.com/mateusz-klatt/iris/internal/store"
)

// A refusal that no retry can change ends the handover, so the stray fallback is not renewed
// for as long as the process lives and a later loss can be looked up again.
func TestAFinalHandoverRefusalSettlesThePendingFallback(t *testing.T) {
	for _, tc := range []struct {
		code string
		want []string
	}{
		{"lost", []string{"bind session_id=S exclude=ex_f", "/v1/executions/ex_f/end"}},
		{"bad_request", []string{"bind session_id=S exclude=ex_f", "/v1/executions/ex_f/end", "bind session_id=S exclude=ex_f"}},
	} {
		t.Run(tc.code, func(t *testing.T) {
			h := &tickHub{reply: func(req *http.Request, _ map[string]any) (int, any) {
				if strings.HasSuffix(req.URL.Path, "/end") {
					return refused(tc.code)
				}
				return found("ex_hook", 1, "S")
			}}
			r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
			r.bound, r.own = Bound{ExecutionID: "ex_f", Generation: 1, Rung: 3, SessionID: "fallback"}, true
			r.adopt(t.Context())
			if r.pending != nil || r.own || r.bound.ExecutionID != "ex_hook" {
				t.Fatalf("after a final refusal: pending=%+v own=%t bound=%+v", r.pending, r.own, r.bound)
			}
			h.expect(t, tc.want...)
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

// With the fallback and the destination both gone there is nothing to hand over, and only
// without a pending handover does the tick look up the session again.
func TestAHandoverWithNeitherEndLeftIsDropped(t *testing.T) {
	h := &tickHub{reply: func(*http.Request, map[string]any) (int, any) { return refused("unbound") }}
	r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
	r.pending = &handover{from: Bound{ExecutionID: "ex_f", Generation: 1}, to: Bound{ExecutionID: "ex_old", Generation: 1}}
	r.markLostHeld(r.pending.from, false)
	r.markLostHeld(r.pending.to, false)
	r.adopt(t.Context())
	if r.pending != nil {
		t.Fatalf("pending=%+v", r.pending)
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
