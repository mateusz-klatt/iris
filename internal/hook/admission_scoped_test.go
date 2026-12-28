package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// m2cScopedCombinedHub is an m2cHub that also takes reduced snapshots, in both forms.
type m2cScopedCombinedHub struct {
	*m2cHub
	scopedFn     func(context.Context, hubclient.ScopedRequest) (hubclient.CheckResponse, error)
	scopedCombFn func(context.Context, hubclient.ScopedSessionRequest) (hubclient.ShellResponse, error)
}

func (h m2cScopedCombinedHub) ReconcileScoped(ctx context.Context, r hubclient.ScopedRequest) (hubclient.CheckResponse, error) {
	h.addTrace(fmt.Sprintf("reconcile_scoped:id=%s:gen=%d", r.ExecutionID, r.Generation))
	if h.scopedFn != nil {
		return h.scopedFn(ctx, r)
	}
	return hubclient.CheckResponse{}, nil
}

func (h m2cScopedCombinedHub) ReconcileScopedSession(ctx context.Context, r hubclient.ScopedSessionRequest) (hubclient.ShellResponse, error) {
	h.addTrace(fmt.Sprintf("reconcile_scoped_session:gen=%d:retry=%d:end=%d:opt=%t", r.Generation, r.RetryGeneration, r.EndedThrough, r.SuccessionProof))
	if h.scopedCombFn != nil {
		return h.scopedCombFn(ctx, r)
	}
	return hubclient.ShellResponse{Session: m2cClassifiedSession(m2cExecID(1), 1, "", "hook", "initial", true)}, nil
}

// A reduced snapshot that the hub answers with lost repairs the session's proof. The repair keeps the
// generation that this hook has learnt, and it doesn't retry a second time.
func TestAReducedRepairKeepsItsFloorAndItsRetry(t *testing.T) {
	f := newScopeFixture(t)
	f.reduced(time.Minute)
	f.m.Remember("claude", "s", 4)
	m2cWriteExact(t, f.m, "claude", "s", sessionproof.Record{
		Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 4, ExecutionID: m2cExecID(80),
	})

	h := &m2cScopedCombinedHub{m2cHub: &m2cHub{}}
	regCalls := 0
	h.regFunc = func(_ context.Context, _ hubclient.SessionRequest) (hubclient.SessionResponse, error) {
		regCalls++
		switch regCalls {
		case 1:
			return hubclient.SessionResponse{}, &hubclient.Error{Code: "lost", Details: json.RawMessage(`{"highest_generation":4}`)}
		case 2:
			resp := m2cClassifiedSession(m2cExecID(81), 5, m2cExecID(80), "hook", "stale_retry", true)
			resp.SessionID = "s"
			return resp, nil
		default:
			// Repair path after ReconcileScoped lost must NOT retry a 2nd time!
			return hubclient.SessionResponse{}, &hubclient.Error{Code: "lost", Details: json.RawMessage(`{"highest_generation":5}`)}
		}
	}
	h.scopedFn = func(context.Context, hubclient.ScopedRequest) (hubclient.CheckResponse, error) {
		return hubclient.CheckResponse{}, &hubclient.Error{Code: "lost", Details: json.RawMessage(`{"highest_generation":5}`)}
	}

	f.r.Hub = h
	f.r.Status = func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
		return map[string]string{}, nil
	}
	f.succession(t)
	f.r.ShellDeadline = time.Second
	f.r.reconcile(context.Background(), f.ev, &runState{})

	want := []string{
		"register:gen=4:retry=0:end=0:opt=true",
		"register:gen=0:retry=4:end=0:opt=true",
		fmt.Sprintf("reconcile_scoped:id=%s:gen=5", m2cExecID(81)),
		// Repair receives genFloor=5 from attempt and MUST NOT retry a 2nd time!
		"register:gen=5:retry=0:end=0:opt=true",
	}
	if !slices.Equal(h.trace, want) {
		t.Fatalf("shellReduced repair trace=%v\nwant=%v", h.trace, want)
	}
}

func TestShellEndedChecksAndScopedVetos(t *testing.T) {
	t.Run("plain Reconcile and ReconcileScoped checkEndedRegistration and combined veto branches", func(t *testing.T) {
		for _, mode := range []string{"plain_ended", "scoped_ended", "combined_unusable_no_fallback", "combined_post_veto", "repair_final_veto"} {
			t.Run(mode, func(t *testing.T) {
				f := newScopeFixture(t)
				f.reduced(time.Minute)
				h := &m2cScopedCombinedHub{m2cHub: &m2cHub{}}
				switch mode {
				case "plain_ended":
					h.regFunc = func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
						return m2cClassifiedSession(m2cExecID(90), 1, "", "hook", "initial", true, "file_claims", hubclient.SuccessionProofCapability), nil
					}
					h.reconcileFn = func(context.Context, hubclient.ReconcileRequest) (hubclient.CheckResponse, error) {
						f.m.Forget("claude", "s", 1)
						return hubclient.CheckResponse{}, nil
					}
				case "scoped_ended":
					h.regFunc = func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
						return m2cClassifiedSession(m2cExecID(91), 1, "", "hook", "initial", true), nil
					}
					h.scopedFn = func(context.Context, hubclient.ScopedRequest) (hubclient.CheckResponse, error) {
						f.m.Forget("claude", "s", 1)
						return hubclient.CheckResponse{}, nil
					}
				case "combined_unusable_no_fallback":
					f.warm()
					h.scopedCombFn = func(context.Context, hubclient.ScopedSessionRequest) (hubclient.ShellResponse, error) {
						return hubclient.ShellResponse{Session: hubclient.SessionResponse{ExecutionID: m2cExecID(92), Generation: 1, Capabilities: []string{"shell_scope", "file_claims", hubclient.SuccessionProofCapability}}}, nil
					}
				case "combined_post_veto":
					f.warm()
					h.scopedCombFn = func(context.Context, hubclient.ScopedSessionRequest) (hubclient.ShellResponse, error) {
						f.m.Forget("claude", "s", 1)
						return hubclient.ShellResponse{Session: m2cClassifiedSession(m2cExecID(93), 1, "", "hook", "initial", true)}, nil
					}
				case "repair_final_veto":
					f.warm()
					h.scopedCombFn = func(context.Context, hubclient.ScopedSessionRequest) (hubclient.ShellResponse, error) {
						return hubclient.ShellResponse{}, &hubclient.Error{Code: "lost"}
					}
					h.regFunc = func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
						f.m.Forget("claude", "s", 1)
						return m2cClassifiedSession(m2cExecID(94), 1, "", "hook", "initial", true), nil
					}
				}
				f.r.Hub = h
				f.r.Status = func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
					return map[string]string{}, nil
				}
				f.succession(t)
				f.r.ShellDeadline = time.Second
				out := f.r.reconcile(context.Background(), f.ev, &runState{})
				if mode == "combined_unusable_no_fallback" {
					assertAllow(t, ClientClaude, out)
					if len(h.trace) != 1 || !strings.HasPrefix(h.trace[0], "reconcile_scoped_session") {
						t.Fatalf("%s fell back unexpectedly: %v", mode, h.trace)
					}
					return
				}
				if !strings.Contains(string(out.Stdout), string(ActionDeny)) {
					t.Fatalf("%s: expected PreToolUse Deny after ended veto, got %s trace=%v", mode, out.Stdout, h.trace)
				}
			})
		}
	})
}
