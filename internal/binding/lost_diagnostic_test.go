package binding

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// A confirmed loss keeps its typed answer, but its retry failure must remain available
// to explain why notifications have not resumed. A retry never registers authority.
func TestLostBindingPreservesItsRetryFailure(t *testing.T) {
	cause := errors.New("the retry connection failed")
	requests := 0
	r := &Resolver{
		Hub: &hubclient.Client{Config: config{"http://127.0.0.1"}, HTTP: &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
			requests++
			if req.URL.Path != "/v1/bind" {
				t.Errorf("lost binding attempted %s", req.URL.Path)
			}
			return nil, cause
		})}},
		Client: "codex", Host: "host", lost: true, gone: map[string]bool{"ex_old": true},
		Getenv: func(key string) string {
			if key == "IRIS_EXECUTION" {
				return "ex_retry"
			}
			return ""
		},
	}
	b, err := r.Resolve(context.Background(), "")
	if !IsCode(err, "lost") || !errors.Is(err, cause) || err.Error() != errLost.Error() || b.ExecutionID != "" || !r.Lost() || requests != 1 {
		t.Fatalf("retry lost its cause or changed authority: bound %+v, error %v, requests %d", b, err, requests)
	}
}

type diagnosticTransport func(*http.Request) (*http.Response, error)

func (f diagnosticTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestLostBindingPreservesSpecificHubResults(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     string
		env      map[string]string
		ancestor proc.Ancestor
	}{
		{"session without process evidence", "unbound", map[string]string{"CLAUDE_CODE_SESSION_ID": "s"}, proc.Ancestor{}},
		{"ambiguous ancestry", "ambiguous", nil, proc.Ancestor{PID: 42, StartMS: 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := &scriptedHub{binds: []string{tc.code, ""}}
			r := resolverFor(t, hub, "claude", tc.env, tc.ancestor)
			r.lost, r.gone = true, map[string]bool{"ex_old": true}
			b, err := r.Resolve(context.Background(), "")
			var lost *LostError
			if !errors.As(err, &lost) || !IsCode(err, "lost") || b.ExecutionID != "" || r.bound.ExecutionID != "" || !r.Lost() || hub.session != nil {
				t.Fatalf("failed retry changed authority or hid loss: %+v %v, bound %+v, registered %+v", b, err, r.bound, hub.session)
			}
			var cause *hubclient.Error
			if !errors.As(lost.Cause, &cause) || cause.Code != tc.code || cause.Message != tc.code {
				t.Fatalf("specific binding failure was replaced: %v", lost.Cause)
			}
			if b, err := r.Resolve(context.Background(), ""); err != nil || b.ExecutionID != "ex_bound" || r.Lost() || hub.session != nil {
				t.Fatalf("a positive replacement did not resume: %+v %v, registered %+v", b, err, hub.session)
			}
		})
	}
}

func TestLostBindingReturnsTheCredentialRefusalDirectly(t *testing.T) {
	hub := &scriptedHub{binds: []string{"unauthorized", ""}}
	r := resolverFor(t, hub, "claude", map[string]string{"IRIS_EXECUTION": "ex_retry"}, proc.Ancestor{})
	r.lost, r.gone = true, map[string]bool{"ex_old": true}
	b, err := r.Resolve(t.Context(), "")
	var typed *hubclient.Error
	if !errors.As(err, &typed) || typed.Code != "unauthorized" || b.ExecutionID != "" || !r.Lost() || len(hub.bound) != 1 || hub.session != nil {
		t.Fatalf("credential refusal changed authority: bound %+v, error %v, binds %d", b, err, len(hub.bound))
	}
	if b, err = r.Resolve(t.Context(), ""); err != nil || b.ExecutionID != "ex_bound" || r.Lost() || hub.session != nil {
		t.Fatalf("positive binding did not resume: %+v %v", b, err)
	}
}

func TestCredentialRefusalDoesNotChangeBindingOrRetry(t *testing.T) {
	t.Run("id-mode lookup", func(t *testing.T) {
		hub := &scriptedHub{binds: []string{"unauthorized", ""}}
		r := resolverFor(t, hub, "codex", nil, proc.Ancestor{})
		_, _, err := r.ResolveCall(t.Context(), "", "session", "")
		if !IsCode(err, "unauthorized") || len(hub.bound) != 1 || r.Lost() || hub.session != nil {
			t.Fatalf("credential refusal changed binding or retried: %v", err)
		}
	})
	for _, reason := range []string{"", "host_mismatch", "host_binding_required"} {
		t.Run("heartbeat "+reason, func(t *testing.T) {
			r, bound, paths := renewAgainstRefusal(t, reason)
			_, err := r.RenewPrimary(t.Context(), bound)
			seen := paths()
			if !IsCode(err, "unauthorized") || r.Lost() || r.bound != bound || len(seen) != 2 || seen[1] != "/v1/executions/ex_bound/heartbeat" {
				t.Fatalf("credential refusal changed binding or retried: %v, paths=%v", err, seen)
			}
		})
	}
}

// renewAgainstRefusal binds ex_bound through IRIS_EXECUTION on a hub that then refuses every
// heartbeat with unauthorized and this details.reason, which is left out when empty.
func renewAgainstRefusal(t *testing.T, reason string) (*Resolver, Bound, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	details := ""
	if reason != "" {
		details = `,"details":{"reason":"` + reason + `"}`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		paths = append(paths, req.URL.Path)
		mu.Unlock()
		switch req.URL.Path {
		case "/v1/bind":
			_, _ = w.Write([]byte(`{"execution_id":"ex_bound","generation":3}`))
		case "/v1/token-scope":
			// The credential is still bound to this host.
			_, _ = w.Write([]byte(`{"scope":"bound"}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"refused"` + details + `}}`))
		}
	}))
	t.Cleanup(srv.Close)
	r := New(&hubclient.Client{Config: config{srv.URL}}, "codex")
	r.Getenv = func(key string) string {
		if key == "IRIS_EXECUTION" {
			return "ex_bound"
		}
		return ""
	}
	bound, err := r.Resolve(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	return r, bound, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

// A host-bound credential is told execution_unavailable where a legacy one is told lost: the
// Execution is missing at the hub, after a restore or retention, or belongs to another host.
// The binding is lost as it would be under a legacy credential, so a later call binds afresh
// and never binds that Execution again, rather than failing until the process restarts.
func TestExecutionUnavailableLosesTheBinding(t *testing.T) {
	r, bound, paths := renewAgainstRefusal(t, hubclient.ExecutionUnavailableReason)
	_, err := r.RenewPrimary(t.Context(), bound)
	if !IsCode(err, "lost") || IsCode(err, "unauthorized") || !r.Lost() || !r.wasLostHeld("ex_bound") || r.bound.ExecutionID != "" {
		t.Fatalf("unavailable Execution was not lost: %v, lost %v, bound %+v, paths=%v", err, r.Lost(), r.bound, paths())
	}
	var hubErr *hubclient.Error
	if !errors.As(err, &hubErr) || hubErr.Message != "refused" {
		t.Fatalf("the hub's explanation was replaced: %v", err)
	}
}

func TestUnavailableAsLostKeepsOtherAnswers(t *testing.T) {
	other := errors.New("transport")
	for _, err := range []error{nil, other, &hubclient.Error{Code: "unauthorized"}, &hubclient.Error{Code: "lost"}} {
		if got := unavailableAsLost(t.Context(), nil, "host", err); got != err {
			t.Fatalf("unavailableAsLost(%v) = %v", err, got)
		}
	}
}

func TestLostBindingExplainsARejectedStaleResult(t *testing.T) {
	hub := &scriptedHub{}
	r := resolverFor(t, hub, "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "s"}, proc.Ancestor{})
	r.lost, r.gone = true, map[string]bool{"ex_bound": true}
	b, err := r.Resolve(context.Background(), "")
	var lost *LostError
	if !errors.As(err, &lost) || !IsCode(err, "lost") || b.ExecutionID != "" || r.bound.ExecutionID != "" || !r.Lost() || hub.session != nil {
		t.Fatalf("stale result gained authority or hid loss: %+v %v, bound %+v, registered %+v", b, err, r.bound, hub.session)
	}
	var cause *hubclient.Error
	if !errors.As(lost.Cause, &cause) || cause.Code != "lost" || cause.Message != "the binding retry returned an Execution already found lost" {
		t.Fatalf("stale result lost its diagnosis: %v", lost.Cause)
	}
}

func TestLostBindingKeepsHandleMismatchDetail(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests++
		if req.URL.Path != "/v1/bind" {
			t.Errorf("lost binding attempted %s", req.URL.Path)
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"unbound","message":"handle does not match this client and host"}}`))
	}))
	defer srv.Close()
	r := &Resolver{Hub: &hubclient.Client{Config: config{srv.URL}}, Client: "claude", Host: "host", lost: true, gone: map[string]bool{"ex_old": true}, Getenv: func(key string) string {
		if key == "IRIS_EXECUTION" {
			return "ex_other_host"
		}
		return ""
	}}
	_, err := r.Resolve(context.Background(), "")
	var lost *LostError
	if !errors.As(err, &lost) || !IsCode(err, "lost") || !r.Lost() || requests != 1 {
		t.Fatalf("handle mismatch changed authority or hid loss: %v, requests %d", err, requests)
	}
	var cause *hubclient.Error
	if !errors.As(lost.Cause, &cause) || cause.Code != "unbound" || cause.Message != "handle does not match this client and host" {
		t.Fatalf("handle mismatch lost its diagnosis: %v", lost.Cause)
	}
}

func TestLostBindingExplainsASkippedStaleHandle(t *testing.T) {
	for _, source := range []string{"environment", "argument"} {
		t.Run(source, func(t *testing.T) {
			hub := &scriptedHub{}
			env := map[string]string{}
			handle := ""
			if source == "environment" {
				env["IRIS_EXECUTION"] = "ex_old"
			} else {
				handle = "ex_old"
			}
			r := resolverFor(t, hub, "claude", env, proc.Ancestor{})
			r.lost, r.gone = true, map[string]bool{"ex_old": true}
			b, err := r.Resolve(context.Background(), handle)
			if b.ExecutionID != "" || r.bound.ExecutionID != "" || !r.Lost() || !IsCode(err, "lost") || len(hub.bound) != 0 || hub.session != nil {
				t.Fatalf("stale handle was used: %+v %v, bound %+v, requests %+v, registered %+v", b, err, r.bound, hub.bound, hub.session)
			}
			var lost *LostError
			var cause *hubclient.Error
			if !errors.As(err, &lost) || !errors.As(lost.Cause, &cause) || cause.Code != "unbound" || cause.Message != "the execution handle names an Execution already found lost" {
				t.Fatalf("the known-stale handle was not explained: %v", err)
			}
			// A stale handle cannot hide newer positive evidence from the session or process.
			env["CLAUDE_CODE_SESSION_ID"] = "s"
			if b, err := r.Resolve(context.Background(), handle); err != nil || b.ExecutionID != "ex_bound" || b.Rung != 2 || r.Lost() || hub.session != nil {
				t.Fatalf("stale handle prevented session binding: %+v %v, registered %+v", b, err, hub.session)
			}
			if len(hub.bound) != 1 || hub.bound[0]["session_id"] != "s" || hub.bound[0]["execution"] != nil {
				t.Fatalf("session retry reused a stale handle: %+v", hub.bound)
			}
			delete(env, "CLAUDE_CODE_SESSION_ID")
			processHub := &scriptedHub{}
			process := resolverFor(t, processHub, "claude", env, proc.Ancestor{PID: 42, StartMS: 100})
			process.lost, process.gone = true, map[string]bool{"ex_old": true}
			if b, err := process.Resolve(context.Background(), handle); err != nil || b.ExecutionID != "ex_bound" || b.Rung != 3 || process.Lost() || processHub.session != nil {
				t.Fatalf("stale handle prevented process binding: %+v %v, registered %+v", b, err, processHub.session)
			}
			if len(processHub.bound) != 1 || processHub.bound[0]["client_pid"] != float64(42) || processHub.bound[0]["execution"] != nil {
				t.Fatalf("process retry reused a stale handle: %+v", processHub.bound)
			}
		})
	}
}

// A host-bound credential's execution_unavailable must leave the shim exactly where a legacy
// credential's lost does: the Execution lost and never bound again, and the next call taking the
// same recovery path. Before, the bound shim kept answering unauthorized until it restarted.
func TestExecutionUnavailableRecoversLikeLegacyLost(t *testing.T) {
	type outcome struct {
		renew, next error
		lost, gone  bool
		paths       []string
	}
	run := func(refusal string) outcome {
		var mu sync.Mutex
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/v1/token-scope" {
				// Only the bound credential asks, and it is still bound to this host.
				_, _ = w.Write([]byte(`{"scope":"bound"}`))
				return
			}
			mu.Lock()
			paths = append(paths, req.URL.Path)
			first := len(paths) == 1
			mu.Unlock()
			if first {
				_, _ = w.Write([]byte(`{"execution_id":"ex_bound","generation":3}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(refusal))
		}))
		defer srv.Close()
		r := New(&hubclient.Client{Config: config{srv.URL}}, "codex")
		r.CWD = t.TempDir()
		r.Getenv = func(key string) string {
			if key == "IRIS_EXECUTION" {
				return "ex_bound"
			}
			return ""
		}
		r.Ancestor = func() (proc.Ancestor, error) { return proc.Ancestor{}, nil }
		bound, err := r.Resolve(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		_, renewErr := r.RenewPrimary(t.Context(), bound)
		_, nextErr := r.Resolve(t.Context(), "")
		mu.Lock()
		defer mu.Unlock()
		return outcome{renew: renewErr, next: nextErr, lost: r.Lost(), gone: r.wasLostHeld("ex_bound"), paths: append([]string(nil), paths...)}
	}
	legacy := run(`{"error":{"code":"lost","message":"refused"}}`)
	got := run(`{"error":{"code":"unauthorized","message":"refused","details":{"reason":"execution_unavailable"}}}`)
	legacyRenew, legacyLost, legacyGone, legacyNext, legacyPaths := legacy.renew, legacy.lost, legacy.gone, legacy.next, legacy.paths
	renew, lost, gone, next, paths := got.renew, got.lost, got.gone, got.next, got.paths
	if !IsCode(legacyRenew, "lost") || !legacyLost || !legacyGone {
		t.Fatalf("legacy baseline changed: %v lost %v gone %v", legacyRenew, legacyLost, legacyGone)
	}
	if !IsCode(renew, "lost") || lost != legacyLost || gone != legacyGone || !IsCode(next, "lost") || next.Error() != legacyNext.Error() || strings.Join(paths, " ") != strings.Join(legacyPaths, " ") {
		t.Fatalf("bound credential diverged from legacy lost: renew %v lost %v gone %v next %v paths %v; legacy next %v paths %v",
			renew, lost, gone, next, paths, legacyNext, legacyPaths)
	}
}

// The hub also says execution_unavailable when the credential is bound to another host, which
// happens when the token file is replaced while the process runs. That is a credential failure:
// the binding keeps its Execution and is not lost, so it works again once the right token is
// back. A failed scope read is treated the same way.
func TestExecutionUnavailableForAWrongHostTokenStaysACredentialFailure(t *testing.T) {
	for _, scopeReply := range []string{
		`{"error":{"code":"unauthorized","message":"mismatch","details":{"reason":"host_mismatch"}}}`,
		`{"error":{"code":"unavailable","message":"down"}}`,
	} {
		var mu sync.Mutex
		healed := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			ok := healed
			mu.Unlock()
			switch {
			case req.URL.Path == "/v1/bind" || ok:
				_, _ = w.Write([]byte(`{"execution_id":"ex_bound","generation":3}`))
			case req.URL.Path == "/v1/token-scope":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(scopeReply))
			default:
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"refused","details":{"reason":"execution_unavailable"}}}`))
			}
		}))
		r := New(&hubclient.Client{Config: config{srv.URL}}, "codex")
		r.Getenv = func(key string) string {
			if key == "IRIS_EXECUTION" {
				return "ex_bound"
			}
			return ""
		}
		bound, err := r.Resolve(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.RenewPrimary(t.Context(), bound)
		if !IsCode(err, "unauthorized") || r.Lost() || r.wasLostHeld("ex_bound") || r.bound != bound {
			t.Fatalf("a wrong-host token lost the binding: %v, lost %v, bound %+v", err, r.Lost(), r.bound)
		}
		mu.Lock()
		healed = true
		mu.Unlock()
		if b, err := r.RenewPrimary(t.Context(), bound); err != nil || b.ExecutionID != "ex_bound" || r.Lost() {
			t.Fatalf("the binding did not resume with the right token: %+v %v", b, err)
		}
		srv.Close()
	}
}

// Only the scope "bound" confirms that the refused token still belongs to this host. A legacy
// scope, an empty answer or one without a scope keeps the refusal a credential failure.
func TestExecutionUnavailableNeedsABoundScope(t *testing.T) {
	for _, reply := range []string{`{"scope":"legacy"}`, ``, `{}`, `{"scope":"Bound"}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/v1/bind":
				_, _ = w.Write([]byte(`{"execution_id":"ex_bound","generation":3}`))
			case "/v1/token-scope":
				_, _ = w.Write([]byte(reply))
			default:
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"refused","details":{"reason":"execution_unavailable"}}}`))
			}
		}))
		r := New(&hubclient.Client{Config: config{srv.URL}}, "codex")
		r.Getenv = func(key string) string {
			if key == "IRIS_EXECUTION" {
				return "ex_bound"
			}
			return ""
		}
		bound, err := r.Resolve(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.RenewPrimary(t.Context(), bound)
		if !IsCode(err, "unauthorized") || r.Lost() || r.bound != bound {
			t.Fatalf("scope %q made a loss: %v, lost %v, bound %+v", reply, err, r.Lost(), r.bound)
		}
		srv.Close()
	}
}

// swappedToken answers right, then wrong once, then right again: the token file replaced just
// before a heartbeat and restored just after it.
type swappedToken struct {
	url   string
	reads atomic.Int32
}

func (s *swappedToken) HubURL() string { return s.url }

func (s *swappedToken) Token() (string, error) {
	if s.reads.Add(1) == 2 {
		return "wrong", nil
	}
	return "right", nil
}

// The scope read presents the bearer that was refused, not whatever the token file holds by
// then. A wrong-host token refused on the heartbeat stays a credential failure even when the
// right token is back before the scope read, so the live Execution is not marked lost.
func TestExecutionUnavailableReadsTheRefusedTokensScope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		right := req.Header.Get("Authorization") == "Bearer right"
		switch {
		case req.URL.Path == "/v1/bind":
			_, _ = w.Write([]byte(`{"execution_id":"ex_bound","generation":3}`))
		case req.URL.Path == "/v1/token-scope" && right:
			_, _ = w.Write([]byte(`{"scope":"bound"}`))
		case req.URL.Path == "/v1/token-scope":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"mismatch","details":{"reason":"host_mismatch"}}}`))
		case right:
			_, _ = w.Write([]byte(`{"execution_id":"ex_bound","generation":3}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"refused","details":{"reason":"execution_unavailable"}}}`))
		}
	}))
	defer srv.Close()
	token := &swappedToken{url: srv.URL}
	r := New(&hubclient.Client{Config: token}, "codex")
	r.Getenv = func(key string) string {
		if key == "IRIS_EXECUTION" {
			return "ex_bound"
		}
		return ""
	}
	bound, err := r.Resolve(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.RenewPrimary(t.Context(), bound)
	if !IsCode(err, "unauthorized") || r.Lost() || r.bound != bound || token.reads.Load() != 2 {
		t.Fatalf("a swapped token made a loss: %v, lost %v, bound %+v, reads %d", err, r.Lost(), r.bound, token.reads.Load())
	}
	if b, err := r.RenewPrimary(t.Context(), bound); err != nil || b.ExecutionID != "ex_bound" || r.Lost() {
		t.Fatalf("the binding did not resume with the right token: %+v %v", b, err)
	}
}

func TestPinnedHubKeepsAnUnconfiguredClient(t *testing.T) {
	if pinnedHub(nil) != nil {
		t.Fatal("nil client changed")
	}
	h := &hubclient.Client{}
	if pinnedHub(h) != h {
		t.Fatal("unconfigured client changed")
	}
}
