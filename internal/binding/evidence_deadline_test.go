package binding

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

type scriptedEvidence struct {
	inspect func(client, session string, deadline time.Time, opted, cleanExpired bool) (sessionproof.Snapshot, error)
	advance func(ctx context.Context, client, session string, prior, child sessionproof.Pair, genFloor, endedFloor int, hookWinner bool) (admitted, veto, observed bool, generationFloor, endedFloorOut int, err error)
	refused atomic.Int32
}

func (e *scriptedEvidence) InspectEvidence(client, session string, deadline time.Time, opted, cleanExpired bool) (sessionproof.Snapshot, error) {
	return e.inspect(client, session, deadline, opted, cleanExpired)
}

func (e *scriptedEvidence) ObserveRefusal(string, string, string, bool) {
	e.refused.Add(1)
}

func (e *scriptedEvidence) AdvanceShimEvidence(ctx context.Context, client, session string, prior sessionproof.Record, child sessionproof.Pair, genFloor, endedFloor, _ int, hookWinner bool) (admitted, veto, observed bool, generationFloor, endedFloorOut int, err error) {
	return e.advance(ctx, client, session, prior.Pair(), child, genFloor, endedFloor, hookWinner)
}

func assertEvidenceTimeoutErr(t *testing.T, err error) {
	t.Helper()
	var lostWrap *LostError
	if !errors.Is(err, errEvidenceTimeout) || !IsCode(err, "unavailable") || IsCode(err, "lost") || errors.Is(err, errMalformedGeneration) || errors.As(err, &lostWrap) {
		t.Fatalf("expected transient unavailable evidence timeout (never lost/LostError), got %v", err)
	}
}

func TestEvidenceDeadlineON_IsTransientAndRetryable(t *testing.T) {
	deadlineErrors := []struct {
		name string
		err  error
	}{
		{"os.ErrDeadlineExceeded", os.ErrDeadlineExceeded},
		{"context.DeadlineExceeded", context.DeadlineExceeded},
		{"hook.ErrSessionsLocked", hook.ErrSessionsLocked},
	}

	for _, tc := range deadlineErrors {
		t.Run("Resolve_and_Refresh_and_LostRecovery/"+tc.name, func(t *testing.T) {
			var failInspect atomic.Bool
			failInspect.Store(true)
			ev := &scriptedEvidence{
				inspect: func(_, _ string, _ time.Time, _ bool, _ bool) (sessionproof.Snapshot, error) {
					if failInspect.Load() {
						return sessionproof.Snapshot{}, tc.err
					}
					return sessionproof.Snapshot{
						Generation: 2, GenerationState: sessionproof.FileValid,
						Record:      sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: admissionPriorID},
						RecordState: sessionproof.FileValid,
						EndedState:  sessionproof.FileAbsent,
					}, nil
				},
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"execution_id": admissionPriorID, "generation": 2, "session_id": "native",
					"repository_id": "rp_1", "hook_seen": true,
					"capabilities":    []string{hubclient.SuccessionProofCapability},
					"creation_source": "hook", "creation_proof": "stale_retry",
					"prior_execution_id": admissionOtherID,
				})
			}))
			defer srv.Close()

			r := tickResolver(&hubclient.Client{Config: config{srv.URL}}, "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "native"}, proc.Ancestor{})
			r.Grace = 0
			r.Evidence = ev
			r.SuccessionEnabled = func(context.Context) bool { return true }
			r.ParentAlive = func() bool { return true }

			// 1) Initial Resolve hits evidence deadline -> transient unavailable, never lost/malformed.
			if _, err := r.Resolve(t.Context(), ""); err == nil {
				t.Fatal("expected evidence timeout error")
			} else {
				assertEvidenceTimeoutErr(t, err)
			}
			if r.Lost() || ev.refused.Load() != 0 {
				t.Fatalf("evidence timeout marked lost=%t or observed refusal=%d", r.Lost(), ev.refused.Load())
			}

			// 2) Retry once readable succeeds and binds cleanly.
			failInspect.Store(false)
			b, err := r.Resolve(t.Context(), "")
			if err != nil || b.ExecutionID != admissionPriorID || b.Generation != 2 {
				t.Fatalf("retry Resolve failed: b=%+v err=%v", b, err)
			}

			// 3) Cached refresh hitting evidence deadline preserves binding and stays retryable.
			failInspect.Store(true)
			if _, err := r.Resolve(t.Context(), ""); err == nil {
				t.Fatal("expected refresh evidence timeout")
			} else {
				assertEvidenceTimeoutErr(t, err)
			}
			if r.Lost() || ev.refused.Load() != 0 {
				t.Fatalf("refresh timeout marked lost=%t or observed refusal=%d", r.Lost(), ev.refused.Load())
			}

			// 4) Heartbeat & RenewPrimary hitting evidence deadline return unavailable and retryHeartbeat=true.
			hbErr := r.Heartbeat(t.Context(), "shim")
			assertEvidenceTimeoutErr(t, hbErr)
			if !retryHeartbeat(hbErr) || r.Lost() {
				t.Fatalf("heartbeat evidence timeout must be retryable without loss: retry=%t lost=%t", retryHeartbeat(hbErr), r.Lost())
			}
			if _, renewErr := r.RenewPrimary(t.Context(), b); renewErr == nil {
				t.Fatal("expected RenewPrimary evidence timeout")
			} else {
				assertEvidenceTimeoutErr(t, renewErr)
			}

			// 5) Even when r.lost is already true from an earlier loss, Resolve must NOT wrap
			// errEvidenceTimeout in LostError (Code: "lost").
			r.mu.Lock()
			r.bound = Bound{}
			r.lost = true
			r.mu.Unlock()
			_, lostResolveErr := r.Resolve(t.Context(), "")
			if lostResolveErr == nil {
				t.Fatal("expected evidence timeout while r.lost=true")
			}
			assertEvidenceTimeoutErr(t, lostResolveErr)

			// 6) fallbackGenerationError with processGenerationHeld(session) > 0 must still
			// return transient unavailable (never errGenerationFloor / lost) under ON, while
			// preserving refusal behavior under OFF.
			r.mu.Lock()
			r.last = Bound{ExecutionID: admissionPriorID, Generation: 2, SessionID: "native", Rung: 2}
			fbOnErr := r.fallbackGenerationError(t.Context(), "native", true)
			fbOffErr := r.fallbackGenerationError(t.Context(), "native", false)
			r.mu.Unlock()
			assertEvidenceTimeoutErr(t, fbOnErr)
			if !errors.Is(fbOffErr, errGenerationFloor) {
				t.Fatalf("fallbackGenerationError under OFF with process generation should stay errGenerationFloor, got %v", fbOffErr)
			}

			// 7) register and orRegister paths with processGenerationHeld(session) > 0 also
			// preserve errEvidenceTimeout without calling the hub or returning lost.
			var registerHits atomic.Int32
			regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				registerHits.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer regSrv.Close()
			rReg := tickResolver(&hubclient.Client{Config: config{regSrv.URL}}, "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "native"}, proc.Ancestor{PID: 777, StartMS: 888, Name: "claude"})
			rReg.Grace = 0
			rReg.Evidence = ev
			rReg.SuccessionEnabled = func(context.Context) bool { return true }
			rReg.last = Bound{ExecutionID: admissionPriorID, Generation: 2, SessionID: "native", Rung: 2}
			if _, regErr := rReg.register(t.Context(), "native", proc.Ancestor{PID: 777, StartMS: 888}, false, 2, true); regErr == nil {
				t.Fatal("expected register evidence timeout")
			} else {
				assertEvidenceTimeoutErr(t, regErr)
			}
			if _, orErr := rReg.orRegister(t.Context(), "", Bound{}, &hubclient.Error{Code: "unbound", Message: "none"}); orErr == nil {
				t.Fatal("expected orRegister evidence timeout")
			} else {
				assertEvidenceTimeoutErr(t, orErr)
			}
			if registerHits.Load() != 0 {
				t.Fatalf("fallback evidence timeout still contacted hub: hits=%d", registerHits.Load())
			}

			// 8) Non-deadline InspectEvidence error still returns errMalformedGeneration.
			ev.inspect = func(_, _ string, _ time.Time, _ bool, _ bool) (sessionproof.Snapshot, error) {
				return sessionproof.Snapshot{}, errors.New("unexpected io failure")
			}
			if _, err := r.inspectEvidence(t.Context(), "native", true); !errors.Is(err, errMalformedGeneration) {
				t.Fatalf("non-deadline inspect error should stay errMalformedGeneration, got %v", err)
			}
		})
	}
}

func TestEvidenceDeadlineON_PostHTTPAdmitDoesNotTriggerSucceed(t *testing.T) {
	for _, mode := range []string{"resolve", "codex_call"} {
		t.Run(mode, func(t *testing.T) {
			var inspectCount, succeedCalls atomic.Int32
			ev := &scriptedEvidence{
				inspect: func(_, _ string, _ time.Time, _ bool, _ bool) (sessionproof.Snapshot, error) {
					if inspectCount.Add(1) == 1 {
						// Pre-HTTP snapshot sees predecessor hook G2.
						return sessionproof.Snapshot{
							Generation: 2, GenerationState: sessionproof.FileValid,
							Record:      sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: admissionPriorID},
							RecordState: sessionproof.FileValid,
							EndedState:  sessionproof.FileAbsent,
						}, nil
					}
					// Post-HTTP admission inspect hits a read deadline.
					return sessionproof.Snapshot{}, os.ErrDeadlineExceeded
				},
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/sessions/succeed/exact" {
					succeedCalls.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				// Hub returns immediate hookless child G3 of G2.
				_ = json.NewEncoder(w).Encode(admissionWireCandidate(true))
			}))
			defer srv.Close()

			client := "claude"
			env := map[string]string{"CLAUDE_CODE_SESSION_ID": "native"}
			if mode == "codex_call" {
				client = "codex"
				env = nil
			}
			r := tickResolver(&hubclient.Client{Config: config{srv.URL}}, client, env, proc.Ancestor{})
			r.Grace = 0
			r.Evidence = ev
			r.Publisher = ev
			r.SuccessionEnabled = func(context.Context) bool { return true }
			r.ParentAlive = func() bool { return true }

			var err error
			if mode == "codex_call" {
				_, _, err = r.ResolveCall(t.Context(), "", "native", "native")
			} else {
				_, err = r.Resolve(t.Context(), "")
			}
			assertEvidenceTimeoutErr(t, err)
			if succeedCalls.Load() != 0 || ev.refused.Load() != 0 {
				t.Fatalf("post-HTTP evidence timeout triggered succeed=%d or refusal=%d", succeedCalls.Load(), ev.refused.Load())
			}
		})
	}
}

func TestEvidenceDeadlineON_SuccessionRefreshAndPublishStayRetryable(t *testing.T) {
	for _, mode := range []string{"claude_resolve", "codex_call"} {
		t.Run(mode, func(t *testing.T) {
			var failStage atomic.Value
			failStage.Store("publish_timeout")
			var succeedCalls atomic.Int32
			var published atomic.Bool

			ev := &scriptedEvidence{
				inspect: func(_, _ string, _ time.Time, _ bool, _ bool) (sessionproof.Snapshot, error) {
					if failStage.Load() == "replay_inspect_timeout" {
						return sessionproof.Snapshot{}, hook.ErrSessionsLocked
					}
					if published.Load() {
						return sessionproof.Snapshot{
							Generation: 3, GenerationState: sessionproof.FileValid,
							Record: sessionproof.Record{
								Version: 1, Origin: sessionproof.OriginShim,
								Generation: 3, ExecutionID: admissionChildID,
								PriorGeneration: 2, PriorExecutionID: admissionPriorID,
							},
							RecordState: sessionproof.FileValid,
							EndedState:  sessionproof.FileAbsent,
						}, nil
					}
					return sessionproof.Snapshot{
						Generation: 2, GenerationState: sessionproof.FileValid,
						Record:      sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: admissionPriorID},
						RecordState: sessionproof.FileValid,
						EndedState:  sessionproof.FileAbsent,
					}, nil
				},
				advance: func(_ context.Context, _, _ string, _, _ sessionproof.Pair, _, _ int, _ bool) (bool, bool, bool, int, int, error) {
					if failStage.Load() == "publish_timeout" {
						return false, false, false, 2, 0, os.ErrDeadlineExceeded
					}
					published.Store(true)
					return true, false, false, 3, 0, nil
				},
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/bind":
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"error":{"code":"lost","message":"gone"}}`))
				case "/v1/sessions":
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"error":{"code":"lost","message":"gone"}}`))
				case "/v1/executions/" + admissionPriorID + "/heartbeat":
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"error":{"code":"lost","message":"gone"}}`))
				case "/v1/sessions/succeed/exact":
					succeedCalls.Add(1)
					_ = json.NewEncoder(w).Encode(admissionWireCandidate(true))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			client := "claude"
			env := map[string]string{"CLAUDE_CODE_SESSION_ID": "native"}
			if mode == "codex_call" {
				client = "codex"
				env = nil
			}
			r := tickResolver(&hubclient.Client{Config: config{srv.URL}}, client, env, proc.Ancestor{})
			r.Grace = 0
			r.Evidence = ev
			r.Publisher = ev
			r.SuccessionEnabled = func(context.Context) bool { return true }
			r.ParentAlive = func() bool { return true }
			if mode == "codex_call" {
				r.decided.Store(decide("native", "native"))
			}
			// Seed bound predecessor G2.
			prior := Bound{ExecutionID: admissionPriorID, Generation: 2, SessionID: "native", Rung: 2, HookSeen: true}
			r.keepHeld(prior)

			callResolve := func() (Bound, error) {
				if mode == "codex_call" {
					b, _, err := r.ResolveCall(t.Context(), "", "native", "native")
					return b, err
				}
				return r.Resolve(t.Context(), "")
			}

			// 1) Refresh sees heartbeat lost -> replaySuccession -> AdvanceShimEvidence times out.
			// Must return transient unavailable (NOT lost / NOT LostError), and retain attempt.
			if _, err := callResolve(); err == nil {
				t.Fatal("expected publish timeout error")
			} else {
				assertEvidenceTimeoutErr(t, err)
			}
			if succeedCalls.Load() != 1 || ev.refused.Load() != 0 {
				t.Fatalf("unexpected succeed=%d refusal=%d", succeedCalls.Load(), ev.refused.Load())
			}

			// 2) Next retry hits lock timeout during inspectEvidence -> still transient unavailable.
			failStage.Store("replay_inspect_timeout")
			if _, err := callResolve(); err == nil {
				t.Fatal("expected inspect lock timeout error")
			} else {
				assertEvidenceTimeoutErr(t, err)
			}

			// 3) Evidence becomes readable and publish succeeds -> child G3 admitted cleanly.
			failStage.Store("ok")
			b, err := callResolve()
			if err != nil || b.ExecutionID != admissionChildID || b.Generation != 3 {
				t.Fatalf("expected succession retry to admit child G3, got b=%+v err=%v", b, err)
			}
			if r.Lost() {
				t.Fatal("resolver remained lost after successful succession retry")
			}
		})
	}
}

func TestEvidenceDeadlineON_WakeInspectionStaysRetryable(t *testing.T) {
	var failInspect atomic.Bool
	failInspect.Store(true)
	ev := &scriptedEvidence{
		inspect: func(_, _ string, _ time.Time, _ bool, _ bool) (sessionproof.Snapshot, error) {
			if failInspect.Load() {
				return sessionproof.Snapshot{}, os.ErrDeadlineExceeded
			}
			return sessionproof.Snapshot{
				Generation: 2, GenerationState: sessionproof.FileValid,
				Record:      sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: admissionPriorID},
				RecordState: sessionproof.FileValid,
				EndedState:  sessionproof.FileAbsent,
			}, nil
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"execution_id": admissionPriorID, "generation": 2, "session_id": "wake-sess",
			"repository_id": "rp_1", "hook_seen": true, "match": "process_session",
			"capabilities":    []string{hubclient.SuccessionProofCapability},
			"creation_source": "hook", "creation_proof": "stale_retry",
			"prior_execution_id": admissionOtherID,
		})
	}))
	defer srv.Close()

	anc := proc.Ancestor{PID: 4242, StartMS: 99999, Name: "antigravity"}
	r := NewAntigravityWake(&hubclient.Client{Config: config{srv.URL}}, "wake-sess", anc, nil)
	r.Host = "h"
	r.CWD = t.TempDir()
	r.Evidence = ev
	r.SuccessionEnabled = func(context.Context) bool { return true }

	// 1) LookupWake during evidence deadline does not arm, does not mark lost, and records zero refusals.
	if _, ok := r.LookupWake(t.Context()); ok {
		t.Fatal("LookupWake armed during evidence deadline")
	}
	if r.Lost() || ev.refused.Load() != 0 {
		t.Fatalf("LookupWake evidence deadline marked lost=%t or refused=%d", r.Lost(), ev.refused.Load())
	}

	// 2) Next LookupWake once readable binds and returns the wake target cleanly.
	failInspect.Store(false)
	target, ok := r.LookupWake(t.Context())
	if !ok || target.Bound.ExecutionID != admissionPriorID || target.SessionID != "wake-sess" {
		t.Fatalf("LookupWake retry failed: ok=%t target=%+v", ok, target)
	}

	// 3) Transient evidence deadline during Primary() returns (_, false) without dropping the binding or marking lost.
	failInspect.Store(true)
	if _, ok := r.Primary(); ok {
		t.Fatal("Primary admitted during evidence deadline")
	}
	if r.Lost() || ev.refused.Load() != 0 {
		t.Fatalf("Primary evidence deadline marked lost=%t or refused=%d", r.Lost(), ev.refused.Load())
	}

	// 4) Once readable again, Primary() immediately returns the same cached target without rebinding.
	failInspect.Store(false)
	target2, ok := r.Primary()
	if !ok || target2 != target {
		t.Fatalf("Primary did not recover after transient evidence deadline: ok=%t got=%+v want=%+v", ok, target2, target)
	}
}
