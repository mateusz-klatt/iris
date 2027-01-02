package binding

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
	"github.com/mateusz-klatt/iris/internal/store"
)

// The evidence of a session, as it stands in the body of a request.
const (
	theOverride = `"execution":"ex_override"`
	theSession  = `"session_id":"S"`
	theProcess  = `"client_pid":42,"client_pid_start_ms":100`
	theHandle   = `"execution":"ex_handle"`
)

var (
	overrideSet   = map[string]string{"IRIS_EXECUTION": "ex_override"}
	clientProcess = proc.Ancestor{PID: 42, StartMS: 100, Name: "claude"}
)

// toolCall is what a tool call says of its session.
type toolCall struct{ handle, session, thread string }

// readHub is a hub in memory. finds has the Execution for each evidence, or the code of a refusal. Of the
// rest, a handle is lost, and a session or a process is unbound. A bind and a read get the same answer, so
// that a test can compare them, and every request is kept, so that it sees all that was sent.
type readHub struct {
	mu    sync.Mutex
	finds map[string]string
	// sessions has the session of each Execution that the hub has found by a session's ID. See sessionOf.
	sessions map[string]string
	requests []readRequest
	// script answers a request before finds does, unless its status is 0. It may wait.
	script func(req *http.Request) (status int, answer any)
}

type readRequest struct{ path, evidence, body string }

func (h *readHub) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	evidence := evidenceOf(req.URL.Path, body)
	h.mu.Lock()
	h.requests = append(h.requests, readRequest{req.URL.Path, evidence, string(body)})
	found, known := h.finds[evidence]
	session, script := h.sessionOf(found), h.script
	h.mu.Unlock()
	var status int
	var answer any
	if script != nil {
		status, answer = script(req)
	}
	if err = req.Context().Err(); err != nil {
		return nil, err
	}
	switch {
	case status != 0:
	case strings.HasPrefix(found, "ex_"):
		status, answer = http.StatusOK, map[string]any{"execution_id": found, "generation": 3, "repository_id": "rp_" + found, "session_id": session}
	case known:
		status, answer = refused(found)
	case strings.HasPrefix(evidence, `"execution"`):
		status, answer = refused("lost")
	default:
		status, answer = refused("unbound")
	}
	w := httptest.NewRecorder()
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(answer)
	return w.Result(), nil
}

// sessionOf is the session of an Execution, with mu held: the one whose ID finds it, and it stays that one
// when the ID finds another later. An Execution that no ID has found has a session of its own.
func (h *readHub) sessionOf(execution string) string {
	for evidence, found := range h.finds {
		if id, ok := strings.CutPrefix(evidence, `"session_id":`); ok {
			if h.sessions == nil {
				h.sessions = map[string]string{}
			}
			h.sessions[found], _ = strconv.Unquote(id)
		}
	}
	return cmp.Or(h.sessions[execution], "of_"+execution)
}

// evidenceOf is what a request names. The hub looks at a handle first, then at the session, and at the
// process last. A heartbeat has its Execution in the path.
func evidenceOf(path string, body []byte) string {
	if rest, ok := strings.CutPrefix(path, "/v1/executions/"); ok {
		execution, _, _ := strings.Cut(rest, "/")
		return named("execution", execution)
	}
	var by hubclient.ExistingRequest
	_ = json.Unmarshal(body, &by)
	switch {
	case by.Execution != "":
		return named("execution", by.Execution)
	case by.SessionID != "":
		return named("session_id", by.SessionID)
	}
	return fmt.Sprintf(`"client_pid":%d,"client_pid_start_ms":%d`, by.ClientPID, by.ClientPIDStartMS)
}

func named(field, value string) string { return fmt.Sprintf("%q:%q", field, value) }

func (h *readHub) client() *hubclient.Client {
	return &hubclient.Client{Config: config{"http://127.0.0.1"}, HTTP: &http.Client{Transport: h}}
}

// set changes what the hub finds for an evidence. Without an answer the hub no longer knows it.
func (h *readHub) set(evidence, answer string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.finds == nil {
		h.finds = map[string]string{}
	}
	h.sessionOf("") // keeps the sessions of before
	h.finds[evidence] = answer
	if answer == "" {
		delete(h.finds, evidence)
	}
}

func (h *readHub) answerWith(script func(req *http.Request) (int, any)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.script = script
}

// take is every request since the last take.
func (h *readHub) take() []readRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	taken := h.requests
	h.requests = nil
	return taken
}

// reads are the only requests that a read may send, one for each evidence: the client, the host and this
// evidence, and no other field of bind.
func reads(client string, evidence ...string) []readRequest {
	var requests []readRequest
	for _, e := range evidence {
		requests = append(requests, readRequest{"/v1/bind/existing", e, `{"client":"` + client + `","host":"host",` + e + `}`})
	}
	return requests
}

// foundByRead is what a read knows of an Execution that readHub finds by the evidence in its name. Any other
// name is of the session S, found by its ID.
func foundByRead(execution string) Bound {
	b := Bound{ExecutionID: execution, Generation: 3, RepositoryID: "rp_" + execution, SessionID: "of_" + execution}
	switch execution {
	case "ex_override":
		b.Rung = 1
	case "ex_process":
		b.Rung = 3
	case "ex_handle":
		b.Rung = 4
	case "ex_other":
		b.Rung, b.SessionID = 2, "other"
	default:
		b.Rung, b.SessionID = 2, "S"
	}
	return b
}

// codeOf is the code of a hub's refusal, or "".
func codeOf(err error) string {
	var refusal *hubclient.Error
	if !errors.As(err, &refusal) {
		return ""
	}
	return refusal.Code
}

// stateOf is all that the calls of a process leave in it.
func stateOf(r *Resolver) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return fmt.Sprintf("mode %s, bound %+v, published %+v, unadmitted %+v, last %+v, remembered %+v, lost %v %v %v, own %v, fallback %+v, pending %v, waiting %v, succession %v, seen %q %v %v",
		decidedMode(r), r.bound, loaded(&r.published), loaded(&r.unadmitted), r.last, loaded(&r.remembered), r.lost, r.gone, r.legacyGone, r.own, r.fallback, r.pending, !r.since.IsZero(), r.succession, r.seen, r.twoSeen, r.unusable.Load())
}

// The hub checks a binding together with the read that uses it. So a process that keeps one doesn't ask
// for its session first, and a part of the call that this process ignores changes nothing.
func TestAReadUsesTheBindingThatItsProcessKeeps(t *testing.T) {
	root := toolCall{session: "S", thread: "S"}
	for _, c := range []struct {
		name, client string
		env          map[string]string
		first        toolCall // binds the process
		mode, keeps  string
		reads        []toolCall
	}{
		{"old chain, by the session of the environment", "claude", sessionS, toolCall{}, "legacy", "ex_session",
			[]toolCall{{}, {handle: "ex_session"}}},
		{"old chain, by a handle", "codex", nil, toolCall{handle: "ex_handle"}, "legacy", "ex_handle",
			[]toolCall{{}, {handle: "ex_handle"}, root}},
		{"Codex root, by its session", "codex", nil, root, "root", "ex_session",
			[]toolCall{root, {}, {handle: "ex_handle"}, {"ex_handle", "S", "S"}, {session: "S", thread: "T"}}},
		{"by the override, and no call has decided the mode", "codex", overrideSet, root, "undecided", "ex_override",
			[]toolCall{{}, {handle: "ex_override"}, {handle: "ex_handle"}, root, {session: "S", thread: "T"}, {session: "other", thread: "other"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &readHub{finds: map[string]string{theOverride: "ex_override", theSession: "ex_session", theHandle: "ex_handle"}}
			r := tickResolver(h.client(), c.client, c.env, proc.Ancestor{})
			if _, _, err := r.ResolveCall(t.Context(), c.first.handle, c.first.session, c.first.thread); err != nil {
				t.Fatal(err)
			}
			kept := boundNow(r)
			if kept.ExecutionID != c.keeps || decidedMode(r) != c.mode {
				t.Fatalf("the process keeps %+v in mode %s", kept, decidedMode(r))
			}
			h.take()
			for _, call := range c.reads {
				b, err := r.ReadCall(t.Context(), call.handle, call.session, call.thread)
				if asked := h.take(); err != nil || b != kept || len(asked) != 0 {
					t.Errorf("%+v read for %+v, %v and asked %v", call, b, err, asked)
				}
			}
		})
	}
}

// Every change of the binding counts for the next read, wherever in the resolver it is made. A binding
// that lags behind would send the read to the hub with a session that is gone.
func TestAReadFollowsEveryChangeOfTheBinding(t *testing.T) {
	call := func(t *testing.T, r *Resolver) error {
		t.Helper()
		session := ""
		if r.Client == "codex" {
			session = "S"
		}
		_, _, err := r.ResolveCall(t.Context(), "", session, session)
		return err
	}
	bind := func(t *testing.T, h *readHub, r *Resolver, execution string) {
		t.Helper()
		h.set(theSession, execution)
		h.set(named("execution", execution), execution)
		if err := call(t, r); err != nil {
			t.Fatal(err)
		}
	}
	lose := func(h *readHub, execution string) {
		h.set(theSession, "")
		h.set(named("execution", execution), "")
	}
	// registering is a process whose hook never ran. It registers a session itself, and meanwhile runs then.
	registering := func(t *testing.T, h *readHub, then func()) *Resolver {
		t.Helper()
		h.answerWith(func(req *http.Request) (int, any) {
			switch req.URL.Path {
			case "/v1/sessions/outside":
				then()
				return http.StatusOK, map[string]any{"execution_id": "ex_own", "generation": 1, "repository_id": "rp_own"}
			case "/v1/executions/ex_own/end":
				return http.StatusOK, map[string]any{}
			}
			return 0, nil
		})
		r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
		r.CWD = t.TempDir()
		return r
	}
	for _, c := range []struct {
		name string
		// change leaves the process with the binding that keeps names, or with none.
		change func(t *testing.T, h *readHub) *Resolver
		keeps  string
	}{
		{"a call binds", func(t *testing.T, h *readHub) *Resolver {
			r := tickResolver(h.client(), "codex", nil, proc.Ancestor{})
			bind(t, h, r, "ex_1")
			return r
		}, "ex_1"},
		{"a call finds its session in another repository", func(t *testing.T, h *readHub) *Resolver {
			r := tickResolver(h.client(), "codex", nil, proc.Ancestor{})
			bind(t, h, r, "ex_1")
			h.answerWith(func(req *http.Request) (int, any) {
				if req.URL.Path != "/v1/bind" {
					return 0, nil
				}
				return http.StatusOK, map[string]any{"execution_id": "ex_1", "generation": 3, "repository_id": "rp_merged"}
			})
			if err := call(t, r); err != nil || boundNow(r).RepositoryID != "rp_merged" {
				t.Fatalf("bound %+v, %v", boundNow(r), err)
			}
			return r
		}, "ex_1"},
		{"a call finds it lost and binds the next", func(t *testing.T, h *readHub) *Resolver {
			r := tickResolver(h.client(), "codex", nil, proc.Ancestor{})
			bind(t, h, r, "ex_1")
			lose(h, "ex_1")
			bind(t, h, r, "ex_2")
			return r
		}, "ex_2"},
		{"a call finds it lost", func(t *testing.T, h *readHub) *Resolver {
			r := tickResolver(h.client(), "codex", nil, proc.Ancestor{})
			bind(t, h, r, "ex_1")
			lose(h, "ex_1")
			if err := call(t, r); err == nil || !r.Lost() {
				t.Fatalf("lost %v, %v", r.Lost(), err)
			}
			return r
		}, ""},
		{"a heartbeat finds it lost", func(t *testing.T, h *readHub) *Resolver {
			r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
			bind(t, h, r, "ex_1")
			lose(h, "ex_1")
			if err := r.Heartbeat(t.Context(), "shim"); !IsCode(err, "lost") {
				t.Fatal(err)
			}
			return r
		}, ""},
		{"a call binds again after a loss", func(t *testing.T, h *readHub) *Resolver {
			r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
			bind(t, h, r, "ex_1")
			lose(h, "ex_1")
			if err := call(t, r); err == nil || !r.Lost() {
				t.Fatalf("lost %v, %v", r.Lost(), err)
			}
			bind(t, h, r, "ex_2")
			return r
		}, "ex_2"},
		// The call that registers keeps the same binding again right after, so this looks at register alone.
		{"the process registers a session itself", func(t *testing.T, h *readHub) *Resolver {
			r := registering(t, h, func() {})
			r.mu.Lock()
			_, err := r.register(t.Context(), "S", proc.Ancestor{}, false, 2, false)
			r.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			return r
		}, "ex_own"},
		{"it gives its own up for the hook's", func(t *testing.T, h *readHub) *Resolver {
			r := registering(t, h, func() {})
			if err := call(t, r); err != nil {
				t.Fatal(err)
			}
			h.set(theSession, "ex_hook")
			r.adopt(t.Context())
			return r
		}, "ex_hook"},
		// The tick binds the successor of a lost session and only then sees that it was lost before.
		{"a tick finds only a session that was lost before", func(t *testing.T, h *readHub) *Resolver {
			h.answerWith(func(req *http.Request) (int, any) {
				if req.URL.Path != "/v1/bind" && req.URL.Path != "/v1/sessions/succeed/exact" {
					return 0, nil
				}
				return http.StatusOK, map[string]any{
					"execution_id": m2eChild, "generation": 2, "session_id": "S", "hook_seen": false, "prior_execution_id": m2ePrior,
					"capabilities": []string{hubclient.SuccessionProofCapability}, "creation_source": "shim", "creation_proof": "shim_succession",
				}
			})
			r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
			r.SuccessionEnabled, r.ParentAlive = enableResolverSuccession, func() bool { return true }
			prior, publisher := hookSnap(1, m2ePrior, 0), &countingPublisher{admitted: true}
			r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{prior, prior, prior, shimSnap(2, m2eChild, m2ePrior)}}
			r.Publisher, r.lost, r.gone = publisher, true, map[string]bool{m2eChild: true}
			r.mu.Lock()
			rebound := r.lookupHeld(t.Context())
			r.mu.Unlock()
			if rebound || publisher.calls != 1 {
				t.Fatalf("rebound %v after %d successions", rebound, publisher.calls)
			}
			return r
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &readHub{}
			r := c.change(t, h)
			kept := boundNow(r)
			if kept.ExecutionID != c.keeps {
				t.Fatalf("the process keeps %+v", kept)
			}
			// Only a read that asks the hub finds this one.
			h.set(theSession, "ex_next")
			h.take()
			want, asked := kept, reads(r.Client)
			if c.keeps == "" {
				want, asked = foundByRead("ex_next"), reads(r.Client, theSession)
			}
			b, err := r.ReadCall(t.Context(), "", "", "")
			if got := h.take(); err != nil || b != want || !slices.Equal(got, asked) {
				t.Fatalf("read for %+v, %v and asked %v\nwant %+v and %v", b, err, got, want, asked)
			}
			// The files of the session count for each of these.
			files := &sessionFiles{session: "S", damaged: true}
			r.Peek = files.peek
			if b, err = r.ReadCall(t.Context(), "", "", ""); b != (Bound{}) || !SessionGone(err) {
				t.Errorf("while the files can't be read, the read was for %+v, %v", b, err)
			}
			files.damaged = false
			if b, err = r.ReadCall(t.Context(), "", "", ""); err != nil || b != want {
				t.Errorf("once the files can be read, the read was for %+v, %v, want %+v", b, err, want)
			}
		})
	}
}

// The hub has a session as soon as this process has registered it. But while the files of that session can't be
// read in time, no call has admitted it, and a read must not be the first to use it: neither as what the process
// keeps nor as what the hub finds. Another session that the hub finds is no such case. The next call or tick
// admits the registration, and then a read uses it as it is.
func TestAReadWaitsUntilItsProcessHasAdmittedARegistration(t *testing.T) {
	admits := map[string]func(ctx context.Context, r *Resolver) error{
		"a call admits it": func(ctx context.Context, r *Resolver) error {
			_, _, err := r.ResolveCall(ctx, "", "", "")
			return err
		},
		"a tick admits it": func(ctx context.Context, r *Resolver) error { return r.Heartbeat(ctx, "shim") },
	}
	for _, c := range []struct {
		name, session string
		env           map[string]string
		process       proc.Ancestor
		rung          int
		handle        string
		asks          string
	}{
		{"the hub finds it by the session", "S", sessionS, proc.Ancestor{}, 2, "", theSession},
		{"a handle doesn't lead past it", "S", sessionS, proc.Ancestor{}, 2, "ex_handle", theSession},
		{"the hub finds it by the process", "mcp-1-2", nil, clientProcess, 3, "", theProcess},
		{"the call names it", "S", nil, proc.Ancestor{}, 2, "ex_own", named("execution", "ex_own")},
	} {
		for how, admit := range admits {
			t.Run(c.name+", "+how, func(t *testing.T) {
				finds, late := "ex_own", false
				h := &readHub{script: func(req *http.Request) (int, any) {
					switch req.URL.Path {
					case "/v1/sessions/outside":
						late = true // the files are slow from here on
					case "/v1/executions/ex_own/heartbeat":
						return leaseGranted()
					}
					return http.StatusOK, map[string]any{"execution_id": finds, "generation": 1, "repository_id": "rp", "session_id": c.session}
				}}
				r := tickResolver(h.client(), "claude", c.env, c.process)
				r.CWD, r.SuccessionEnabled = t.TempDir(), enableResolverSuccession
				r.Evidence = &scriptedEvidence{inspect: func(string, string, time.Time, bool, bool) (sessionproof.Snapshot, error) {
					if late {
						return sessionproof.Snapshot{}, os.ErrDeadlineExceeded
					}
					return sessionproof.Snapshot{}, nil
				}}
				r.mu.Lock()
				_, err := r.register(t.Context(), c.session, c.process, c.rung == 3, c.rung, true)
				r.mu.Unlock()
				assertEvidenceTimeoutErr(t, err)
				if kept := boundNow(r); kept.ExecutionID != "ex_own" {
					t.Fatalf("the process keeps %+v, so it can't finish its registration", kept)
				}
				h.take()

				before := stateOf(r)
				for _, when := range []string{"while the files can't be read", "before a call has looked at them"} {
					b, err := r.ReadCall(t.Context(), c.handle, "", "")
					if asked := h.take(); b != (Bound{}) || !SessionGone(err) || !slices.Equal(asked, reads("claude", c.asks)) {
						t.Errorf("%s the read was for %+v, %v and asked %v", when, b, err, asked)
					}
					late = false
				}
				finds = "ex_next"
				if b, err := r.ReadCall(t.Context(), c.handle, "", ""); err != nil || b.ExecutionID != "ex_next" {
					t.Errorf("with another session at the hub the read was for %+v, %v", b, err)
				}
				if after := stateOf(r); after != before {
					t.Errorf("the reads changed\n%s\nto\n%s", before, after)
				}

				finds = "ex_own"
				if err = admit(t.Context(), r); err != nil {
					t.Fatal(err)
				}
				h.take()
				b, err := r.ReadCall(t.Context(), c.handle, "", "")
				if kept := boundNow(r); err != nil || b != kept || b.ExecutionID != "ex_own" {
					t.Errorf("the process keeps %+v now, and the read was for %+v, %v", kept, b, err)
				}
			})
		}
	}
}

// Another call holds the resolver's lock while it waits: for the hub, or for the session's hook through
// the whole grace period. That can take longer than a read has, so the read goes on.
func TestAReadGoesOnWhileAnotherCallWaits(t *testing.T) {
	for _, c := range []struct {
		name, client, session string
		env                   map[string]string
		// keeps says that the process has a binding, which the other call is checking.
		keeps bool
		// hook says that the other call waits for the session's hook, and not for the hub.
		hook bool
		want string
		asks []string
	}{
		{name: "a root's first bind waits for the hook", client: "codex", session: "S", hook: true, want: "ex_session", asks: []string{theSession}},
		{name: "the old chain's first bind waits for the hook", client: "claude", env: sessionS, hook: true, want: "ex_session", asks: []string{theSession}},
		{name: "a root's first bind waits for the hub", client: "codex", session: "S", want: "ex_session", asks: []string{theSession}},
		{name: "the old chain's first bind waits for the hub", client: "claude", env: sessionS, want: "ex_session", asks: []string{theSession}},
		{name: "the first call waits for the hub with the override", client: "codex", session: "S", env: overrideSet, want: "ex_override", asks: []string{theOverride}},
		{name: "a root checks its binding", client: "codex", session: "S", keeps: true, want: "ex_session"},
		{name: "the old chain checks its binding", client: "claude", env: sessionS, keeps: true, want: "ex_session"},
		{name: "a call checks the override", client: "codex", session: "S", env: overrideSet, keeps: true, want: "ex_override"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &readHub{finds: map[string]string{theSession: "ex_session", named("execution", "ex_session"): "ex_session", theOverride: "ex_override"}}
			r := tickResolver(h.client(), c.client, c.env, proc.Ancestor{})
			r.Grace = time.Hour
			if c.keeps {
				if _, _, err := r.ResolveCall(t.Context(), "", c.session, c.session); err != nil {
					t.Fatal(err)
				}
			}
			waits := make(chan struct{})
			var once sync.Once
			h.answerWith(func(req *http.Request) (int, any) {
				if req.URL.Path != "/v1/bind" {
					return 0, nil
				}
				once.Do(func() { close(waits) })
				if !c.hook {
					<-req.Context().Done()
				}
				return refused("unbound")
			})
			h.take()
			other, cancel := context.WithCancel(t.Context())
			defer cancel()
			ended := make(chan error, 1)
			go func() {
				_, _, err := r.ResolveCall(other, "", c.session, c.session)
				ended <- err
			}()
			select {
			case <-waits:
			case err := <-ended:
				t.Fatalf("the other call ended first: %v", err)
			}
			type answer struct {
				b   Bound
				err error
			}
			read := make(chan answer, 1)
			go func() {
				b, err := r.ReadCall(t.Context(), "", c.session, c.session)
				read <- answer{b, err}
			}()
			select {
			case got := <-read:
				if got.err != nil || got.b.ExecutionID != c.want || got.b.Generation != 3 || got.b.RepositoryID != "rp_"+c.want {
					t.Errorf("read for %+v, %v", got.b, got.err)
				}
			case <-time.After(hangLimit):
				t.Error("the read waited for the other call")
			}
			if r.mu.TryLock() {
				r.mu.Unlock()
				t.Error("the other call no longer held the lock, so this shows nothing")
			}
			cancel()
			if err := <-ended; err == nil {
				t.Error("the other call didn't wait")
			}
			var asked []readRequest
			for _, request := range h.take() {
				if request.path != "/v1/bind" { // the other call's
					asked = append(asked, request)
				}
			}
			if !slices.Equal(asked, reads(c.client, c.asks...)) {
				t.Errorf("the read asked %v", asked)
			}
		})
	}
}

// withEvidence is a process of the old chain that has this evidence, and the handle on its call.
func withEvidence(h *readHub, evidence ...string) (*Resolver, string) {
	env, process, handle := map[string]string{"IRIS_EPHEMERAL": "1"}, proc.Ancestor{}, ""
	for _, e := range evidence {
		switch e {
		case theOverride:
			env["IRIS_EXECUTION"] = "ex_override"
		case theSession:
			env["CLAUDE_CODE_SESSION_ID"] = "S"
		case theProcess:
			process = clientProcess
		case theHandle:
			handle = "ex_handle"
		}
	}
	return tickResolver(h.client(), "claude", env, process), handle
}

// Without a binding the hub looks for the session, one evidence at a time. The next one counts only if
// the hub has no session for the last. Any other refusal is about a session or a credential that the hub
// knows, and the next evidence could lead past it to the wrong session.
func TestAReadWithoutABindingAsksForOneEvidenceAfterTheOther(t *testing.T) {
	all := []string{theOverride, theSession, theProcess, theHandle}
	usual := all[1:]
	for _, c := range []struct {
		name  string
		has   []string
		finds map[string]string
		asks  []string
		want  string // an Execution, or the code of a refusal
	}{
		{"the override comes first", all, map[string]string{theOverride: "ex_override", theSession: "ex_session"}, all[:1], "ex_override"},
		{"no evidence replaces an override that is lost", all, map[string]string{theSession: "ex_session"}, all[:1], "lost"},
		{"nor one of another client", all, map[string]string{theOverride: "unbound", theSession: "ex_session"}, all[:1], "unbound"},
		{"then the session of the environment", usual, map[string]string{theSession: "ex_session", theProcess: "ex_process"}, usual[:1], "ex_session"},
		{"a refused session ends the search", usual, map[string]string{theSession: "forbidden", theProcess: "ex_process"}, usual[:1], "forbidden"},
		{"so does an ambiguous one", usual, map[string]string{theSession: "ambiguous", theProcess: "ex_process"}, usual[:1], "ambiguous"},
		{"so does one that only a succession may bind", usual, map[string]string{theSession: "lost", theProcess: "ex_process"}, usual[:1], "lost"},
		{"so does a hub without this route", usual, map[string]string{theSession: "not_found"}, usual[:1], "not_found"},
		{"an unbound session goes on to the process", usual, map[string]string{theProcess: "ex_process", theHandle: "ex_handle"}, usual[:2], "ex_process"},
		{"a refused process ends the search", usual, map[string]string{theProcess: "forbidden", theHandle: "ex_handle"}, usual[:2], "forbidden"},
		{"an unbound process goes on to the handle", usual, map[string]string{theHandle: "ex_handle"}, usual, "ex_handle"},
		{"so does an ambiguous one", usual, map[string]string{theProcess: "ambiguous", theHandle: "ex_handle"}, usual, "ex_handle"},
		{"a handle is the last evidence", usual, nil, usual, "lost"},
		{"an ambiguous process without a handle", usual[:2], map[string]string{theProcess: "ambiguous"}, usual[:2], "ambiguous"},
		{"only a session", usual[:1], nil, usual[:1], "unbound"},
		{"only a process", usual[1:2], map[string]string{theProcess: "ex_process"}, usual[1:2], "ex_process"},
		{"only a handle", usual[2:], map[string]string{theHandle: "ex_handle"}, usual[2:], "ex_handle"},
		{"nothing at all", nil, nil, nil, "unbound"},
	} {
		// The hub refuses a request with the proof of a succession, so the setting changes nothing.
		for _, succession := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, succession %v", c.name, succession), func(t *testing.T) {
				h := &readHub{finds: c.finds}
				r, handle := withEvidence(h, c.has...)
				r.SuccessionEnabled = func(context.Context) bool { return succession }
				b, err := r.ReadCall(t.Context(), handle, "", "")
				want, code := foundByRead(c.want), ""
				if !strings.HasPrefix(c.want, "ex_") {
					want, code = Bound{}, c.want
				}
				if b != want || codeOf(err) != code || (err == nil) != (code == "") {
					t.Errorf("read for %+v, %v", b, err)
				}
				if asked := h.take(); !slices.Equal(asked, reads("claude", c.asks...)) {
					t.Errorf("asked %v\nwant %v", asked, reads("claude", c.asks...))
				}
			})
		}
	}
	t.Run("a process without its start time is no evidence", func(t *testing.T) {
		h := &readHub{}
		r := tickResolver(h.client(), "claude", nil, proc.Ancestor{PID: 42})
		if _, err := r.ReadCall(t.Context(), "", "", ""); !IsCode(err, "unbound") || len(h.take()) != 0 {
			t.Errorf("read got %v", err)
		}
	})
}

// A read must not reach another session than the agent's other calls do. So every evidence is left out or
// gets each of the hub's answers, and the read has to ask for what ResolveCall asks for, in the same
// order, and to end where that ends.
func TestAReadFindsTheSessionThatACallBinds(t *testing.T) {
	evidence := []string{theOverride, theSession, theProcess, theHandle}
	found := []string{"ex_override", "ex_session", "ex_process", "ex_handle"}
	answers := []string{"", "found", "unbound", "ambiguous", "lost", "forbidden", "unauthorized"}
	asked := func(path string, requests []readRequest) (order []string) {
		for _, request := range requests {
			if request.path == path {
				order = append(order, request.evidence)
			}
		}
		return order
	}
	for n := range len(answers) * len(answers) * len(answers) * len(answers) {
		finds, has := map[string]string{}, []string(nil)
		for i, rest := 0, n; i < len(evidence); i, rest = i+1, rest/len(answers) {
			answer := answers[rest%len(answers)]
			if answer == "" {
				continue
			}
			if answer == "found" {
				answer = found[i]
			}
			has, finds[evidence[i]] = append(has, evidence[i]), answer
		}
		// Without a session ResolveCall would register one. The hub refuses that here.
		h := &readHub{finds: finds, script: func(req *http.Request) (int, any) {
			if req.URL.Path == "/v1/sessions/outside" {
				return refused("unbound")
			}
			return 0, nil
		}}
		r, handle := withEvidence(h, has...)
		read, readErr := r.ReadCall(t.Context(), handle, "", "")
		readAsked := asked("/v1/bind/existing", h.take())
		bound, _, callErr := r.ResolveCall(t.Context(), handle, "", "")
		callAsked := asked("/v1/bind", h.take())
		if read != bound || codeOf(readErr) != codeOf(callErr) || !slices.Equal(readAsked, callAsked) {
			t.Fatalf("with %v\na read asked %v and got %+v, %v\na call asked %v and got %+v, %v", finds, readAsked, read, readErr, callAsked, bound, callErr)
		}
	}
}

// Codex names the session on each call, and then nothing else counts: no handle, no client process and no
// override that is gone. A call without a session belongs to the root in a root's process. In a
// sub-agent's process nobody can tell, so the hub isn't asked.
func TestAReadThatNamesItsSessionAsksForNothingElse(t *testing.T) {
	root, subagent := decide("S", "S"), decide("S", "T")
	for _, c := range []struct {
		name            string
		process         *callMode
		session, thread string
		asks, want      string
	}{
		{"the root's own session", root, "S", "S", "S", "ex_session"},
		{"the root's session from another thread", root, "S", "T", "S", "ex_session"},
		{"no session in a root's process", root, "", "", "S", "ex_session"},
		{"another session in a root's process", root, "other", "other", "other", "ex_other"},
		{"the root's session in a sub-agent's process", subagent, "S", "T", "S", "ex_session"},
		{"another session in a sub-agent's process", subagent, "other", "T", "other", "ex_other"},
		{"a session that the hub doesn't know", root, "unknown", "unknown", "unknown", ""},
		{"no session in a sub-agent's process", subagent, "", "", "", ""},
	} {
		for _, handle := range []string{"", "ex_handle"} {
			t.Run(fmt.Sprintf("%s, handle %q", c.name, handle), func(t *testing.T) {
				h := &readHub{finds: map[string]string{theSession: "ex_session", named("session_id", "other"): "ex_other", theProcess: "ex_process", theHandle: "ex_handle"}}
				r := tickResolver(h.client(), "codex", overrideSet, clientProcess)
				r.gone = map[string]bool{"ex_override": true}
				r.decided.Store(c.process)
				before := stateOf(r)
				r.SuccessionEnabled = enableResolverSuccession
				b, err := r.ReadCall(t.Context(), handle, c.session, c.thread)
				r.SuccessionEnabled = nil
				want, asks := Bound{}, reads("codex")
				if c.want != "" {
					want = foundByRead(c.want)
				}
				if c.asks != "" {
					asks = reads("codex", named("session_id", c.asks))
				} else if err != errNoSession {
					t.Errorf("without a session the read got %v", err)
				}
				if b != want || (err == nil) != (c.want != "") || err != nil && !IsCode(err, "unbound") {
					t.Errorf("read for %+v, %v", b, err)
				}
				if asked := h.take(); !slices.Equal(asked, asks) {
					t.Errorf("asked %v\nwant %v", asked, asks)
				}
				if after := stateOf(r); after != before {
					t.Errorf("the read changed\n%s\nto\n%s", before, after)
				}
				if bound, _, _ := r.ResolveCall(t.Context(), handle, c.session, c.thread); bound.ExecutionID != b.ExecutionID {
					t.Errorf("a call binds %s, and the read was for %s", bound.ExecutionID, b.ExecutionID)
				}
			})
		}
	}
}

// A read for another session than the one that the process keeps asks the hub, as a call does. But only a
// call may replace the binding, so the next read without a handle is for the process's own session again.
func TestAReadForAnotherSessionLeavesTheKeptBindingAlone(t *testing.T) {
	root := toolCall{session: "S", thread: "S"}
	for _, c := range []struct {
		name, client string
		env          map[string]string
		first, read  toolCall
		keeps, asks  string
		want         string
	}{
		{"old chain, another handle", "codex", nil, toolCall{handle: "ex_kept"}, toolCall{handle: "ex_handle"}, "ex_kept", theHandle, "ex_handle"},
		{"old chain, another handle that is lost", "codex", nil, toolCall{handle: "ex_kept"}, toolCall{handle: "ex_gone"}, "ex_kept", named("execution", "ex_gone"), ""},
		{"old chain, the session of the environment comes before a handle", "claude", sessionS, toolCall{}, toolCall{handle: "ex_handle"}, "ex_session", theSession, "ex_session"},
		{"Codex root, another session", "codex", nil, root, toolCall{session: "other", thread: "other"}, "ex_session", named("session_id", "other"), "ex_other"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &readHub{finds: map[string]string{
				theOverride: "ex_override", theSession: "ex_session", named("session_id", "other"): "ex_other",
				theHandle: "ex_handle", named("execution", "ex_kept"): "ex_kept",
			}}
			r := tickResolver(h.client(), c.client, c.env, proc.Ancestor{})
			if _, _, err := r.ResolveCall(t.Context(), c.first.handle, c.first.session, c.first.thread); err != nil || boundNow(r).ExecutionID != c.keeps {
				t.Fatalf("the process keeps %+v, %v", boundNow(r), err)
			}
			h.take()
			before := stateOf(r)
			b, err := r.ReadCall(t.Context(), c.read.handle, c.read.session, c.read.thread)
			want := Bound{}
			if c.want != "" {
				want = foundByRead(c.want)
			}
			if asked := h.take(); b != want || SessionGone(err) != (c.want == "") || !slices.Equal(asked, reads(c.client, c.asks)) {
				t.Errorf("read for %+v, %v and asked %v", b, err, asked)
			}
			if after := stateOf(r); after != before {
				t.Errorf("the read changed\n%s\nto\n%s", before, after)
			}
			own, err := r.ReadCall(t.Context(), "", c.first.session, c.first.thread)
			if asked := h.take(); err != nil || own != boundNow(r) || len(asked) != 0 {
				t.Errorf("the next read was for %+v, %v and asked %v", own, err, asked)
			}
			if bound, _, _ := r.ResolveCall(t.Context(), c.read.handle, c.read.session, c.read.thread); bound.ExecutionID != b.ExecutionID {
				t.Errorf("a call binds %s, and the read was for %s", bound.ExecutionID, b.ExecutionID)
			}
		})
	}
}

// The first ordinary call decides for the whole life of the process how its calls bind. A read before it
// finds its session, but it must not decide that, and it leaves nothing else either. So every kind of
// first call then ends as it would have without the read, whether the hub found a session for it or not.
func TestAReadBeforeTheFirstCallLeavesNoTrace(t *testing.T) {
	none, handle := toolCall{}, toolCall{handle: "ex_handle"}
	root, subagent := toolCall{session: "S", thread: "S"}, toolCall{session: "S", thread: "T"}
	first := func(r *Resolver, h *readHub, call toolCall) string {
		b, primary, err := r.ResolveCall(t.Context(), call.handle, call.session, call.thread)
		return fmt.Sprintf("%+v primary %v, %v\nasked %v\n%s", b, primary, err, h.take(), stateOf(r))
	}
	for _, c := range []struct {
		name string
		env  map[string]string
		read toolCall
		asks []string
		want string
	}{
		{"nothing named", nil, none, nil, ""},
		{"a handle", nil, handle, []string{theHandle}, "ex_handle"},
		{"the root's session", nil, root, []string{theSession}, "ex_session"},
		{"a sub-agent's session", nil, subagent, []string{theSession}, "ex_session"},
		{"the override, nothing named", overrideSet, none, []string{theOverride}, "ex_override"},
		{"the override, a handle", overrideSet, handle, []string{theOverride}, "ex_override"},
		{"the override, the root's session", overrideSet, root, []string{theOverride}, "ex_override"},
		{"the override, a sub-agent's session", overrideSet, subagent, []string{theOverride}, "ex_override"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, knows := range []bool{true, false} {
				h, want := &readHub{}, Bound{}
				if knows {
					h.finds = map[string]string{theOverride: "ex_override", theSession: "ex_session", theHandle: "ex_handle"}
				}
				if knows && c.want != "" {
					want = foundByRead(c.want)
				}
				for _, call := range []toolCall{none, handle, root, subagent} {
					r := tickResolver(h.client(), "codex", c.env, proc.Ancestor{})
					var seen observations
					r.Observe = seen.add
					before := stateOf(r)
					b, err := r.ReadCall(t.Context(), c.read.handle, c.read.session, c.read.thread)
					if asked := h.take(); b != want || (err == nil) != (want != Bound{}) || err != nil && !SessionGone(err) || !slices.Equal(asked, reads("codex", c.asks...)) {
						t.Errorf("the hub knows it %v: read for %+v, %v and asked %v", knows, b, err, asked)
					}
					if after := stateOf(r); after != before || decidedMode(r) != "undecided" || len(seen.list()) != 0 {
						t.Errorf("the hub knows it %v: the read changed\n%s\nto\n%s\nand observed %v", knows, before, after, seen.list())
					}
					other := tickResolver(h.client(), "codex", c.env, proc.Ancestor{}) // without a read
					if got, want := first(r, h, call), first(other, h, call); got != want {
						t.Errorf("the hub knows it %v: after the read the first call %+v got\n%s\nwant\n%s", knows, call, got, want)
					}
				}
			}
		})
	}
}

// A heartbeat can find the override lost before any call has. Then the override counts for nothing any more,
// for a read as for a call, although no call has decided yet how the process binds.
func TestAReadPassesAnOverrideThatAHeartbeatFoundLost(t *testing.T) {
	for _, c := range []struct{ name, client, session string }{{"old chain", "claude", ""}, {"Codex root", "codex", "S"}} {
		t.Run(c.name, func(t *testing.T) {
			h := &readHub{finds: map[string]string{theOverride: "ex_override", theSession: "ex_session", named("execution", "ex_session"): "ex_session"}}
			env := map[string]string{"IRIS_EXECUTION": "ex_override", "CLAUDE_CODE_SESSION_ID": "S"}
			r := tickResolver(h.client(), c.client, env, proc.Ancestor{})
			if _, _, err := r.ResolveCall(t.Context(), "", c.session, c.session); err != nil {
				t.Fatal(err)
			}
			h.set(theOverride, "")
			if err := r.Heartbeat(t.Context(), "shim"); !IsCode(err, "lost") {
				t.Fatal(err)
			}
			read := func(when string, asks ...string) {
				t.Helper()
				h.take()
				b, err := r.ReadCall(t.Context(), "", c.session, c.session)
				if asked := h.take(); err != nil || b != foundByRead("ex_session") || !slices.Equal(asked, reads(c.client, asks...)) {
					t.Fatalf("%s the read was for %+v, %v and asked %v", when, b, err, asked)
				}
			}
			read("after the heartbeat", theSession)
			r.mu.Lock()
			r.lookupHeld(t.Context()) // as on the next tick, which looks up no session for Codex
			r.mu.Unlock()
			if c.client == "claude" {
				read("after the tick")
			}
			if decidedMode(r) != "undecided" {
				t.Fatal("a call has decided, so this shows nothing")
			}
			if bound, _, err := r.ResolveCall(t.Context(), "", c.session, c.session); err != nil || bound != foundByRead("ex_session") {
				t.Fatalf("the call bound %+v, %v", bound, err)
			}
			read("after the call")
		})
	}
}

// Once a call has found the override lost, the process binds by its other evidence, and a read has to follow.
// An agent can still name the override's handle, because whoami gave it that one before. If the read asked
// for the override again, it would be refused each time, and another whoami wouldn't help.
func TestAReadDoesNotReturnToAnOverrideThatACallFoundLost(t *testing.T) {
	for _, c := range []struct {
		name, handle string
		// ended says that the session which the process bound next has ended too, and the hub has another.
		ended bool
		want  string
	}{
		{"the override's handle", "ex_override", false, "ex_session"},
		{"another handle", "ex_handle", false, "ex_session"},
		{"no kept binding", "", true, "ex_next"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &readHub{finds: map[string]string{theOverride: "ex_override", theSession: "ex_session", named("execution", "ex_session"): "ex_session"}}
			r := tickResolver(h.client(), "claude", map[string]string{"IRIS_EXECUTION": "ex_override", "CLAUDE_CODE_SESSION_ID": "S"}, proc.Ancestor{})
			for _, execution := range []string{"ex_override", "ex_session"} {
				if bound, _, err := r.ResolveCall(t.Context(), "", "", ""); err != nil || bound.ExecutionID != execution {
					t.Fatalf("the call bound %+v, %v", bound, err)
				}
				h.set(theOverride, "")
			}
			if c.ended {
				h.set(named("execution", "ex_session"), "")
				h.set(theSession, "ex_next")
				if err := r.Heartbeat(t.Context(), "shim"); !IsCode(err, "lost") {
					t.Fatal(err)
				}
			}
			b, err := r.ReadCall(t.Context(), c.handle, "", "")
			if err != nil || b.ExecutionID != c.want || b.Generation != 3 || b.RepositoryID != "rp_"+c.want {
				t.Errorf("read for %+v, %v", b, err)
			}
			if bound, _, err := r.ResolveCall(t.Context(), c.handle, "", ""); err != nil || bound.ExecutionID != c.want {
				t.Errorf("a call bound %+v, %v", bound, err)
			}
		})
	}
}

// A handle that the process found lost counts for nothing any more, and a call that names it uses the kept
// binding. So a read has to as well. Otherwise it would be told to call whoami each time, and that wouldn't
// help.
func TestAReadWithAHandleThatACallFoundLostUsesTheKeptBinding(t *testing.T) {
	h := &readHub{finds: map[string]string{named("execution", "ex_old"): "ex_old", named("execution", "ex_new"): "ex_new"}}
	r := tickResolver(h.client(), "claude", nil, proc.Ancestor{})
	for _, c := range []struct{ handle, bound string }{{"ex_old", "ex_old"}, {"ex_old", ""}, {"ex_new", "ex_new"}, {"ex_old", "ex_new"}} {
		if bound, _, err := r.ResolveCall(t.Context(), c.handle, "", ""); bound.ExecutionID != c.bound || (c.bound == "") != IsCode(err, "lost") {
			t.Fatalf("the call for %s bound %+v, %v, want %q", c.handle, bound, err, c.bound)
		}
		h.set(named("execution", "ex_old"), "")
	}
	if b, err := r.ReadCall(t.Context(), "ex_old", "", ""); err != nil || b.ExecutionID != "ex_new" {
		t.Errorf("read for %+v, %v, want the kept binding", b, err)
	}
	if b, err := r.ReadCall(t.Context(), "ex_other", "", ""); !IsCode(err, "lost") {
		t.Errorf("read for %+v, %v, want an unknown handle refused", b, err)
	}
}

// A server that another client runs, or one without a valid host ID, must not act for a session of this
// host. A read is refused as a call is, before the hub hears of it, and a kept binding doesn't help.
func TestAReadIsRefusedLocallyAsACallIs(t *testing.T) {
	for _, c := range []struct {
		name, code string
		spoil      func(r *Resolver)
	}{
		{"another client runs the server", "client_mismatch", func(r *Resolver) { r.mismatch = "cursor" }},
		{"an unidentified agent runs it", "client_mismatch", func(r *Resolver) { r.unidentified = true }},
		{"the host ID is invalid", "bad_request", func(r *Resolver) { r.hostError = errors.New("invalid host ID") }},
	} {
		for _, keeps := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, kept binding %v", c.name, keeps), func(t *testing.T) {
				h := &readHub{finds: map[string]string{theSession: "ex_session"}}
				r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
				if keeps {
					if _, _, err := r.ResolveCall(t.Context(), "", "", ""); err != nil {
						t.Fatal(err)
					}
				}
				c.spoil(r)
				h.take()
				b, err := r.ReadCall(t.Context(), "", "", "")
				if _, _, want := r.ResolveCall(t.Context(), "", "", ""); b != (Bound{}) || !IsCode(err, c.code) || want == nil || err.Error() != want.Error() {
					t.Errorf("read for %+v, %v\na call got %v", b, err, want)
				}
				if asked := h.take(); len(asked) != 0 {
					t.Errorf("asked %v", asked)
				}
			})
		}
	}
}

// A hub that can't be reached says nothing about a session, and neither does a caller that gives up. The
// read ends there with the cause and doesn't try the next evidence.
func TestAReadEndsWithAFailedRequestAndWithItsCaller(t *testing.T) {
	unreachable := errors.New("connection refused")
	h := &readHub{finds: map[string]string{theProcess: "ex_process", theHandle: "ex_handle"}}
	r, handle := withEvidence(h, theSession, theProcess, theHandle)
	r.Hub.HTTP.Transport = adoptionTransport(func(req *http.Request) (*http.Response, error) {
		if _, err := h.RoundTrip(req); err != nil {
			return nil, err
		}
		return nil, unreachable
	})
	b, err := r.ReadCall(t.Context(), handle, "", "")
	if asked := h.take(); b != (Bound{}) || !errors.Is(err, unreachable) || SessionGone(err) || !slices.Equal(asked, reads("claude", theSession)) {
		t.Errorf("without a hub the read got %+v, %v and asked %v", b, err, asked)
	}

	caller, giveUp := context.WithCancel(t.Context())
	defer giveUp()
	h.answerWith(func(req *http.Request) (int, any) {
		giveUp()
		select {
		case <-req.Context().Done():
		case <-time.After(hangLimit):
			t.Error("the request outlived its caller")
		}
		return 0, nil
	})
	b, err = r.ReadCall(caller, handle, "", "")
	if asked := h.take(); b != (Bound{}) || !errors.Is(err, context.Canceled) || SessionGone(err) || !slices.Equal(asked, reads("claude", theSession)) {
		t.Errorf("without a caller the read got %+v, %v and asked %v", b, err, asked)
	}
}

// SessionGone sends the agent to bind in the ordinary way, so it may hold only where that can help. A
// host's own token is told execution_unavailable for a session that the hub no longer has. Any other
// unauthorized is about the token.
func TestSessionGoneHoldsOnlyWhereBindingCanHelp(t *testing.T) {
	refusal := func(code, details string) error {
		return &hubclient.Error{Code: code, Message: "refused", Details: json.RawMessage(details)}
	}
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"lost", refusal("lost", `{}`), true},
		{"unbound", refusal("unbound", `{}`), true},
		{"a call without a session", errNoSession, true},
		{"unavailable to this token", refusal("unauthorized", `{"reason":"execution_unavailable"}`), true},
		{"a token without a reason", refusal("unauthorized", `{}`), false},
		{"a token without details", refusal("unauthorized", ``), false},
		{"a token of another host", refusal("unauthorized", `{"reason":"host_mismatch"}`), false},
		{"a token of no host", refusal("unauthorized", `{"reason":"host_binding_required"}`), false},
		{"another refusal with this reason", refusal("forbidden", `{"reason":"execution_unavailable"}`), false},
		{"ambiguous", refusal("ambiguous", `{}`), false},
		{"forbidden", refusal("forbidden", `{}`), false},
		{"an older hub", refusal("not_found", `{}`), false},
		{"a hub that can't be reached", hubclient.RequestError(errors.New("connection refused")), false},
		{"no error", nil, false},
	} {
		if got := SessionGone(c.err); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
		if c.err == nil {
			continue
		}
		if got := SessionGone(fmt.Errorf("list handoffs: %w", c.err)); got != c.want {
			t.Errorf("%s, wrapped: %v", c.name, got)
		}
	}
}

// Reads run beside calls that bind, lose and bind again. Each read is for one whole binding, and never for
// an older one than a call has already returned. One can be refused only while a call finds the Execution
// lost that the hub has just given to the read. The race detector sees here that no lock is missing.
func TestReadsBesideCallsGetWholeAndCurrentBindings(t *testing.T) {
	for _, c := range []struct{ name, client, session string }{{"old chain", "claude", ""}, {"Codex root", "codex", "S"}} {
		t.Run(c.name, func(t *testing.T) {
			h := &readHub{finds: map[string]string{theSession: "ex_0"}}
			r := tickResolver(h.client(), c.client, sessionS, proc.Ancestor{})
			var bound, losses atomic.Int64
			var readers sync.WaitGroup
			done := make(chan struct{})
			for range 4 {
				readers.Go(func() {
					for {
						select {
						case <-done:
							return
						default:
						}
						oldest, before := bound.Load(), losses.Load()
						b, err := r.ReadCall(t.Context(), "", c.session, c.session)
						if SessionGone(err) && losses.Load() != before {
							continue
						}
						number, _ := strconv.ParseInt(strings.TrimPrefix(b.ExecutionID, "ex_"), 10, 64)
						if err != nil || b.Generation != 3 || b.RepositoryID != "rp_"+b.ExecutionID || number < oldest {
							t.Errorf("after ex_%d a read was for %+v, %v", oldest, b, err)
							return
						}
					}
				})
			}
			for number := range int64(100) {
				next := fmt.Sprintf("ex_%d", number)
				h.set(named("execution", next), next)
				h.set(theSession, next)
				losses.Add(1)
				h.set(named("execution", fmt.Sprintf("ex_%d", number-1)), "")
				b, _, err := r.ResolveCall(t.Context(), "", c.session, c.session)
				if err != nil || b.ExecutionID != next {
					t.Errorf("the call bound %+v, %v", b, err)
					break
				}
				bound.Store(number)
				if own, err := r.ReadCall(t.Context(), "", c.session, c.session); err != nil || own != b {
					t.Errorf("after the call a read was for %+v, %v, want %+v", own, err, b)
					break
				}
			}
			close(done)
			readers.Wait()
		})
	}
}

// Against the real hub and store (ADR 057). A read finds a hook's session by its ID, by its client process
// and by its handle, and says so when that session has ended or its lease ran out. And no read changes a
// row of Execution: it registers and renews nothing, and it leaves an expiry to the hub's next write.
func TestReadsAgainstTheHubLeaveItsSessionsAsTheyAre(t *testing.T) {
	file, clock := filepath.Join(t.TempDir(), "hub.db"), newCompatClock(time.Unix(1800000000, 0))
	s, err := store.Open(file, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	// Only a token that is bound to this host may ask.
	token, err := s.AddHostToken(t.Context(), "token", "host")
	if err != nil {
		t.Fatal(err)
	}
	srv := startCompatHub(s)
	defer srv.Close()
	hook := func(operation string, req store.Request) map[string]any {
		t.Helper()
		req.Client, req.Host, req.Cwd, req.Source = "claude", "host", "/repo", "hook"
		out, err := s.Call(t.Context(), operation, req)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	reader := func(session string, process proc.Ancestor) *Resolver {
		env := map[string]string{"CLAUDE_CODE_SESSION_ID": session}
		return tickResolver(&hubclient.Client{Config: compatHubConfig{srv.URL, token}}, "claude", env, process)
	}
	// expect reads with each evidence on its own, and wants the session, or else these refusals.
	expect := func(when, session, execution string, pid int, want Bound, refusals ...string) {
		t.Helper()
		before := executionTable(t, file)
		for i, by := range []struct {
			name, handle string
			r            *Resolver
		}{
			{"its ID", "", reader(session, proc.Ancestor{})},
			// After a resume the environment names another session than the hook did.
			{"its client process", "", reader("resumed", proc.Ancestor{PID: pid, StartMS: 100})},
			{"its handle", execution, reader("", proc.Ancestor{})},
		} {
			clock.Advance(time.Second)
			b, err := by.r.ReadCall(t.Context(), by.handle, "", "")
			if want.Rung = b.Rung; b != want || (err == nil) != (want.ExecutionID != "") {
				t.Errorf("%s, by %s: read for %+v, %v", when, by.name, b, err)
			}
			if err != nil && (codeOf(err) != refusals[i] || !SessionGone(err)) {
				t.Errorf("%s, by %s: the hub answered %v, want %s", when, by.name, err, refusals[i])
			}
		}
		if after := executionTable(t, file); after != before {
			t.Errorf("%s, the reads changed\n%sto\n%s", when, before, after)
		}
	}

	// A hook's lease is 15 minutes, so after 20 the first session has run out of it and the second has not.
	expired := hook("sessions", store.Request{SessionID: "first", ClientPID: 41, ClientPIDStartMS: 100})["execution_id"].(string)
	clock.Advance(10 * time.Minute)
	out := hook("sessions", store.Request{SessionID: "S", ClientPID: 42, ClientPIDStartMS: 100})
	live := Bound{ExecutionID: out["execution_id"].(string), Generation: 1, RepositoryID: out["repository_id"].(string), SessionID: "S"}
	clock.Advance(10 * time.Minute)
	expect("a live session", "S", live.ExecutionID, 42, live)
	expect("a session without a lease", "first", expired, 41, Bound{}, "unbound", "unbound", "lost")
	// A restored hub may not know a handle any more. It says so as if the handle were another host's.
	if _, err := reader("", proc.Ancestor{}).ReadCall(t.Context(), "ex_unknown", "", ""); !IsCode(err, "unauthorized") || !SessionGone(err) {
		t.Errorf("for an unknown handle the hub answered %v", err)
	}

	// An ordinary call for the live session has the hub record that expiry. So the rows do show a write.
	before := executionTable(t, file)
	if _, _, err := reader("S", proc.Ancestor{}).ResolveCall(t.Context(), "", "", ""); err != nil || executionTable(t, file) == before {
		t.Errorf("an ordinary call got %v and left\n%s", err, before)
	}
	hook("sessions_end", store.Request{SessionID: "S", Generation: 1})
	expect("a session that has ended", "S", live.ExecutionID, 42, Bound{}, "unbound", "unbound", "lost")
}

// executionTable is every column of every Execution at the hub.
func executionTable(t *testing.T, file string) string {
	t.Helper()
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query("SELECT * FROM Execution ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var table strings.Builder
	for rows.Next() {
		values, targets := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err = rows.Scan(targets...); err != nil {
			t.Fatal(err)
		}
		for i, column := range columns {
			fmt.Fprintf(&table, "%s=%v ", column, values[i])
		}
		table.WriteByte('\n')
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return table.String()
}
