package binding

import (
	"context"
	"net/http"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// busySession resolves the session "native", whose files can't be read in time before readable has
// passed. It has the patience of a real shim. Call it in a synctest bubble.
func busySession(client string, readable time.Duration) (*Resolver, *tickHub) {
	hub := &tickHub{reply: func(*http.Request, map[string]any) (int, any) {
		return http.StatusOK, map[string]any{
			"execution_id": admissionPriorID, "generation": 2, "session_id": "native", "repository_id": "rp_1", "hook_seen": true,
			"capabilities":    []string{hubclient.SuccessionProofCapability},
			"creation_source": "hook", "creation_proof": "stale_retry", "prior_execution_id": admissionOtherID,
		}
	}}
	env := map[string]string{}
	if client == "claude" {
		env["CLAUDE_CODE_SESSION_ID"] = "native"
	}
	r := tickResolver(hub.client(), client, env, proc.Ancestor{})
	r.Patience = New(r.Hub, client).Patience
	start := time.Now()
	r.Evidence = &scriptedEvidence{inspect: func(string, string, time.Time, bool, bool) (sessionproof.Snapshot, error) {
		if time.Since(start) < readable {
			return sessionproof.Snapshot{}, os.ErrDeadlineExceeded
		}
		return sessionproof.Snapshot{
			Generation: 2, GenerationState: sessionproof.FileValid,
			Record:      sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: admissionPriorID},
			RecordState: sessionproof.FileValid,
			EndedState:  sessionproof.FileAbsent,
		}, nil
	}}
	r.SuccessionEnabled = func(context.Context) bool { return true }
	r.ParentAlive = func() bool { return true }
	return r, hub
}

// On a busy computer a tool call gave up after one attempt to read the session's files, and the
// agent had to repeat it (#875).
func TestAToolCallBindsOnceTheFilesOfABusySessionCanBeRead(t *testing.T) {
	for _, call := range []struct{ name, client, session, thread string }{
		{"the session of the process", "claude", "", ""},
		{"the id of a root", "codex", "native", "native"},
		{"the id of a sub-agent", "codex", "native", "child"},
	} {
		t.Run(call.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _ := busySession(call.client, time.Second)
				b, _, err := r.ResolveCall(t.Context(), "", call.session, call.thread)
				if err != nil || b.ExecutionID != admissionPriorID || b.Generation != 2 {
					t.Fatalf("the call got %+v, %v", b, err)
				}
			})
		})
	}
}

// The agent gets the timeout while most of the call's ten seconds are left, and at once when the
// call has ended. Any other answer isn't asked for again.
func TestAToolCallDoesNotWaitLongerThanItHelps(t *testing.T) {
	bubble := func(name string, readable time.Duration, test func(t *testing.T, r *Resolver, hub *tickHub)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, hub := busySession("codex", readable)
				test(t, r, hub)
			})
		})
	}
	bubble("the files stay slow", time.Hour, func(t *testing.T, r *Resolver, hub *tickHub) {
		attempts, start := 0, time.Now()
		r.Evidence = &scriptedEvidence{inspect: func(string, string, time.Time, bool, bool) (sessionproof.Snapshot, error) {
			attempts++
			return sessionproof.Snapshot{}, os.ErrDeadlineExceeded
		}}
		_, _, err := r.ResolveCall(t.Context(), "", "native", "native")
		assertEvidenceTimeoutErr(t, err)
		// The pauses grow, so that the call takes the hooks' lock only a few times.
		if waited := time.Since(start); waited < time.Second || waited > 2*time.Second || attempts != 6 {
			t.Errorf("the call waited %v and tried %d times", waited, attempts)
		}
		hub.expect(t)
	})
	bubble("the call ends", time.Hour, func(t *testing.T, r *Resolver, _ *tickHub) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, _, err := r.ResolveCall(ctx, "", "native", "native")
		assertEvidenceTimeoutErr(t, err)
		if waited := time.Since(start); waited != 100*time.Millisecond {
			t.Errorf("the call went on for %v", waited)
		}
	})
	bubble("the hub refuses", 0, func(t *testing.T, r *Resolver, hub *tickHub) {
		hub.reply = func(*http.Request, map[string]any) (int, any) { return refused("unauthorized") }
		if _, _, err := r.ResolveCall(t.Context(), "", "native", "native"); !IsCode(err, "unauthorized") {
			t.Errorf("the call got %v", err)
		}
		hub.expect(t, "bind session_id=native")
	})
}
