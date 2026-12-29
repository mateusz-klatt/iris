package binding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
	"github.com/mateusz-klatt/iris/internal/store"
)

// The shim's sessions type is the production publisher. The method set has to
// match ShimPublisher or an enabled resolver cannot publish what succeed admits.
var _ ShimPublisher = (*hook.Sessions)(nil)

// M2e transition table. Each row names one test.
//
//	Row 1 lost predecessor, exact create: TestM2eRow1LostPredecessorCreatesExactChild
//	Row 2 dropped reply, identical replay: TestM2eRow2DroppedReplyReplaysSameChild
//	Row 3 competing writers and OriginHook mismatch: TestAdvanceShimEvidenceAdmitsMatchingChild
//	Row 4 local veto and an execution-file rename failure: TestAdvanceShimEvidenceKeepsPredecessor
//	Row 5 generic refusal, proven loss, and an older hub: TestM2eRow5OlderHubResolveStaysLost
//	      live 6deecd0, 02ed40e and 90546a3: TestCompatM2eHistoricalHubsStayLost
//	Row 6 late end marker: TestAdvanceShimEvidenceHonorsEndedFloor
//
// D6 stays off this path: TestM2eFreshHooklessRegistrationDoesNotSucceed.
// M2d recovery stays put when succession does not apply: TestM2eDoesNotSucceedExistingRecovery.

const (
	m2eSession = "native-session"
	m2ePrior   = "ex_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	m2eChild   = "ex_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	m2eOther   = "ex_cccccccccccccccccccccccccccccccc"
	m2eFork    = "ex_dddddddddddddddddddddddddddddddd"
)

type countingPublisher struct {
	admitted, veto, observed bool
	err                      error
	calls                    int
	lastPrior                sessionproof.Pair
	lastChild                sessionproof.Pair
	lastHook                 bool
	lastGenFloor             int
	lastEndedFloor           int
	returnGen                int
	returnEnded              int
}

func (p *countingPublisher) AdvanceShimEvidence(_ context.Context, _, _ string, prior sessionproof.Record, child sessionproof.Pair, genFloor, endedFloor, _ int, hookWinner bool) (bool, bool, bool, int, int, error) {
	p.calls++
	p.lastPrior, p.lastChild = prior.Pair(), child
	p.lastHook = hookWinner
	p.lastGenFloor, p.lastEndedFloor = genFloor, endedFloor
	if p.err != nil {
		return false, false, false, p.returnGen, p.returnEnded, p.err
	}
	return p.admitted, p.veto, p.observed, p.returnGen, p.returnEnded, nil
}

type seqEvidence struct {
	snaps    []sessionproof.Snapshot
	err      error
	calls    int
	refusals int
}

func (e *seqEvidence) InspectEvidence(_, _ string, _ time.Time, _, _ bool) (sessionproof.Snapshot, error) {
	e.calls++
	if e.err != nil {
		return sessionproof.Snapshot{}, e.err
	}
	if len(e.snaps) == 0 {
		return sessionproof.Snapshot{}, nil
	}
	snap := e.snaps[0]
	if len(e.snaps) > 1 {
		e.snaps = e.snaps[1:]
	}
	return snap, nil
}

func (e *seqEvidence) ObserveRefusal(_, _, _ string, _ bool) { e.refusals++ }

// publishingEvidence is both a snapshot source and a shim publisher, so the resolver
// can find the publisher on Evidence when Publisher itself is unset.
type publishingEvidence struct {
	seqEvidence
	countingPublisher
}

func eligibleResolver() *Resolver {
	return &Resolver{
		Client: "claude", Host: "host",
		Getenv: func(key string) string {
			if key == "CLAUDE_CODE_SESSION_ID" {
				return m2eSession
			}
			return ""
		},
		SuccessionEnabled: func(context.Context) bool { return true },
		ParentAlive:       func() bool { return true },
	}
}

func hookSnap(gen int, id string, ended int) sessionproof.Snapshot {
	snap := sessionproof.Snapshot{
		Generation: gen, GenerationState: sessionproof.FileValid,
		Record:      sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: gen, ExecutionID: id},
		RecordState: sessionproof.FileValid,
	}
	if ended > 0 {
		snap.Ended, snap.EndedState = ended, sessionproof.FileValid
	}
	return snap
}

func shimSnap(gen int, id, prior string) sessionproof.Snapshot {
	return sessionproof.Snapshot{
		Generation: gen, GenerationState: sessionproof.FileValid,
		Record: sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim,
			Generation: gen, ExecutionID: id, PriorGeneration: gen - 1, PriorExecutionID: prior,
		},
		RecordState: sessionproof.FileValid,
	}
}

func hookExecution(id string) Bound {
	return Bound{
		ExecutionID: id, Generation: 1, SessionID: m2eSession, Rung: 2, HookSeen: true, Classified: true,
		Class: hubclient.Classification{Kind: hubclient.CandidateOrdinary, HookSeen: true, CreationSource: "hook", CreationProof: "initial"},
	}
}

func hooklessClass(prior string, gen int) hubclient.Classification {
	return hubclient.Classification{
		Kind: hubclient.CandidateShimSuccession, HookSeen: false,
		PriorExecutionID: prior, PriorGeneration: gen, CreationSource: "shim", CreationProof: "shim_succession",
	}
}

func newScriptHub(t *testing.T, fn func(http.ResponseWriter, *http.Request, []byte)) *hubclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		fn(w, r, body)
	}))
	t.Cleanup(srv.Close)
	return &hubclient.Client{Config: config{srv.URL}, HTTP: srv.Client()}
}

func writeHubError(t *testing.T, w http.ResponseWriter, status int, code, message, details string) {
	t.Helper()
	if details == "" {
		details = "{}"
	}
	w.WriteHeader(status)
	if _, err := fmt.Fprintf(w, `{"error":{"code":%q,"message":%q,"details":%s}}`, code, message, details); err != nil {
		t.Errorf("write hub error: %v", err)
	}
}

func writeShimChild(t *testing.T, w http.ResponseWriter, id, session, prior string, gen int, hook bool) {
	t.Helper()
	source, proof, seen := "shim", "shim_succession", "false"
	if hook {
		source, proof, seen = "hook", "absent", "true"
	}
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprintf(w, `{"execution_id":%q,"generation":%d,"session_id":%q,"capabilities":["shell_scope","file_claims","succession_proof"],"prior_execution_id":%q,"creation_source":%q,"creation_proof":%q,"hook_seen":%s,"lease_ms":60000}`,
		id, gen, session, prior, source, proof, seen); err != nil {
		t.Errorf("write successor: %v", err)
	}
}

func countPath(requests []resolverWireRequest, path string) int {
	n := 0
	for _, req := range requests {
		if req.path == path || strings.HasPrefix(req.path, path+"?") {
			n++
		}
	}
	return n
}

func assertNoPlainSucceed(t *testing.T, requests []resolverWireRequest) {
	t.Helper()
	for _, req := range requests {
		if req.path == "/v1/sessions/succeed" || strings.Contains(req.body, `"source":"mcp"`) {
			t.Fatalf("succession fell back to a plain succeed or generation 0: %+v", requests)
		}
	}
}

type lostPredecessor struct {
	hub       *restartableBindingHub
	resolver  *Resolver
	publisher *filePublisher
	requests  []resolverWireRequest
	prior     string
	session   string
	proof     string
}

type filePublisher struct {
	proof    string
	failHash bool
	calls    int
}

func (p *filePublisher) AdvanceShimEvidence(_ context.Context, _, _ string, prior sessionproof.Record, child sessionproof.Pair, _, _, _ int, hookWinner bool) (bool, bool, bool, int, int, error) {
	p.calls++
	record := sessionproof.Record{
		Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim,
		Generation: child.Generation, ExecutionID: child.ExecutionID,
		PriorGeneration: prior.Generation, PriorExecutionID: prior.ExecutionID,
	}
	if hookWinner {
		record = sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: child.Generation, ExecutionID: child.ExecutionID}
	}
	raw, err := sessionproof.EncodeRecord(record)
	if err != nil {
		return false, true, false, 0, 0, err
	}
	if err := os.WriteFile(p.proof+".execution", raw, 0o600); err != nil {
		return false, true, false, 0, 0, err
	}
	if p.failHash {
		return true, false, true, 0, 0, nil
	}
	if err := os.WriteFile(p.proof, []byte(strconv.Itoa(child.Generation)+"\n"), 0o600); err != nil {
		return true, false, true, 0, 0, nil
	}
	return true, false, false, 0, 0, nil
}

func newLostPredecessor(t *testing.T, client string) *lostPredecessor {
	t.Helper()
	h := newRestartableBindingHub(t)
	cwd := t.TempDir()
	reg := store.Request{Client: client, Host: "host", SessionID: m2eSession, Cwd: cwd, Worktree: cwd, Source: "hook"}
	if client == "claude" {
		reg.ClientPID, reg.ClientPIDStartMS = 42, 100
	}
	created, err := h.store.Call(t.Context(), "sessions", reg)
	if err != nil {
		t.Fatal(err)
	}
	prior := created["execution_id"].(string)
	h.clock.Advance(16 * time.Minute)
	if _, err := h.store.Call(t.Context(), "expire", store.Request{}); err != nil {
		t.Fatal(err)
	}
	sessions := pinnedEvidenceSessions(t, filepath.Join(t.TempDir(), "hub.token"))
	snap, err := sessions.InspectEvidence(client, m2eSession, time.Time{}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	record, err := sessionproof.EncodeRecord(sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 1, ExecutionID: prior})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap.BasePath, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap.BasePath+".execution", record, 0o600); err != nil {
		t.Fatal(err)
	}
	httpClient := h.srv.Client()
	f := &lostPredecessor{hub: h, prior: prior, session: m2eSession, proof: snap.BasePath}
	recordResolverRequests(httpClient, &f.requests)
	getenv := func(string) string { return "" }
	var ancestor func() (proc.Ancestor, error)
	if client == "claude" {
		getenv = func(key string) string {
			if key == "CLAUDE_CODE_SESSION_ID" {
				return m2eSession
			}
			return ""
		}
		ancestor = func() (proc.Ancestor, error) { return proc.Ancestor{PID: 42, StartMS: 100, Name: "claude"}, nil }
	}
	f.publisher = &filePublisher{proof: snap.BasePath}
	f.resolver = &Resolver{
		Hub: &hubclient.Client{Config: config{h.srv.URL}, HTTP: httpClient}, Client: client, Host: "host", CWD: cwd,
		Getenv: getenv, Ancestor: ancestor, Evidence: sessions, Publisher: f.publisher,
		SuccessionEnabled: func(context.Context) bool { return true }, ParentAlive: func() bool { return true },
	}
	return f
}

func TestSuccessionEligible(t *testing.T) {
	overrideEnv := func(execution string) func(*Resolver) {
		return func(r *Resolver) {
			r.Getenv = func(key string) string {
				switch key {
				case "IRIS_EXECUTION":
					return execution
				case "CLAUDE_CODE_SESSION_ID":
					return m2eSession
				default:
					return ""
				}
			}
		}
	}
	codex := func(session, thread string) func(*Resolver) {
		return func(r *Resolver) {
			r.Client = "codex"
			r.Getenv = func(string) string { return "" }
			if session != "" || thread != "" {
				r.decided.Store(decide(session, thread))
			}
		}
	}
	for _, tc := range []struct {
		name    string
		session string
		edit    func(*Resolver)
		want    bool
	}{
		{name: "claude session", session: m2eSession, want: true},
		{name: "empty session", want: false},
		{name: "disabled", session: m2eSession, edit: func(r *Resolver) { r.SuccessionEnabled = func(context.Context) bool { return false } }, want: false},
		{name: "unset setting", session: m2eSession, edit: func(r *Resolver) { r.SuccessionEnabled = nil }, want: false},
		{name: "watch", session: m2eSession, edit: func(r *Resolver) { r.HeartbeatSource = "watch" }, want: false},
		{name: "wake", session: m2eSession, edit: func(r *Resolver) { r.wakeSession = m2eSession }, want: false},
		{name: "no parent probe", session: m2eSession, edit: func(r *Resolver) { r.ParentAlive = nil }, want: false},
		{name: "parent dead", session: m2eSession, edit: func(r *Resolver) { r.ParentAlive = func() bool { return false } }, want: false},
		{name: "execution override", session: m2eSession, edit: overrideEnv(m2eOther), want: false},
		{name: "lost override", session: m2eSession, edit: func(r *Resolver) {
			overrideEnv(m2eOther)(r)
			r.gone = map[string]bool{m2eOther: true}
		}, want: true},
		{name: "other session", session: "other", want: false},
		{name: "no environment", session: m2eSession, edit: func(r *Resolver) { r.Getenv = nil }, want: false},
		{name: "codex undecided", session: m2eSession, edit: codex("", ""), want: false},
		{name: "codex subagent", session: m2eSession, edit: codex(m2eSession, "other-thread"), want: false},
		{name: "codex other root", session: m2eSession, edit: codex("other", "other"), want: false},
		{name: "codex root", session: m2eSession, edit: codex(m2eSession, m2eSession), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := eligibleResolver()
			if tc.edit != nil {
				tc.edit(r)
			}
			if got := r.successionEligible(t.Context(), tc.session); got != tc.want {
				t.Fatalf("eligible = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestSuccessionTuple(t *testing.T) {
	ancestor := proc.Ancestor{PID: 42, StartMS: 100, Name: "claude"}
	for _, tc := range []struct {
		name     string
		client   string
		ancestor proc.Ancestor
		single   bool
		wantOK   bool
	}{
		{name: "missing pid", client: "claude", ancestor: proc.Ancestor{StartMS: 100}},
		{name: "missing start", client: "claude", ancestor: proc.Ancestor{PID: 42}},
		{name: "claude", client: "claude", ancestor: ancestor, wantOK: true},
		{name: "copilot", client: "copilot", ancestor: ancestor, wantOK: true},
		{name: "grok", client: "grok", ancestor: ancestor, wantOK: true},
		{name: "codex without single", client: "codex", ancestor: ancestor, wantOK: true},
		{name: "codex single", client: "codex", ancestor: ancestor, single: true, wantOK: true},
		{name: "cursor", client: "cursor", ancestor: ancestor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pid, start, ok := successionTuple(tc.client, tc.ancestor, tc.single)
			if ok != tc.wantOK || ok && (pid != int64(tc.ancestor.PID) || start != tc.ancestor.StartMS) {
				t.Fatalf("tuple = (%d, %d, %t), ancestor %+v", pid, start, ok, tc.ancestor)
			}
			if !ok && (pid != 0 || start != 0) {
				t.Fatalf("rejected tuple carried (%d, %d)", pid, start)
			}
		})
	}
}

func TestSuccessionRequestCarriesProcessTuple(t *testing.T) {
	r := eligibleResolver()
	attempt := &successionAttempt{session: m2eSession, priorGen: 4, priorID: m2ePrior, maxEndedFloor: 2}
	plain := r.successionRequest(attempt)
	if plain.Source != "shim" || plain.PriorGeneration != 4 || plain.PriorExecutionID != m2ePrior || plain.EndedThrough != 2 || plain.ClientPID != 0 || plain.ClientPIDStartMS != 0 || plain.SingleSession {
		t.Fatalf("request without an ancestor = %+v", plain)
	}
	r.Ancestor = func() (proc.Ancestor, error) {
		return proc.Ancestor{PID: 7, StartMS: 9, Name: "claude"}, nil
	}
	withPID := r.successionRequest(attempt)
	if withPID.ClientPID != 7 || withPID.ClientPIDStartMS != 9 || withPID.SingleSession || withPID.EndedThrough != 2 {
		t.Fatalf("claude tuple = %+v", withPID)
	}
	r.Client = "codex"
	r.Ancestor = func() (proc.Ancestor, error) {
		return proc.Ancestor{PID: 7, StartMS: 9, Name: "codex"}, nil
	}
	codex := r.successionRequest(attempt)
	if codex.ClientPID != 7 || codex.ClientPIDStartMS != 9 || codex.SingleSession {
		t.Fatalf("codex id-mode dropped a positive ancestor tuple: %+v", codex)
	}
}

func TestPrepareSuccessionFloorsAndPublishedSuccessor(t *testing.T) {
	r := eligibleResolver()
	ctx := t.Context()
	if attempt, err := r.prepareSuccession(ctx, m2eSession, sessionproof.Snapshot{}, nil); attempt != nil || err != nil {
		t.Fatalf("missing hook record started an attempt: %+v %v", attempt, err)
	}
	damaged := sessionproof.Snapshot{RecordState: sessionproof.FileDamaged}
	if attempt, err := r.prepareSuccession(ctx, m2eSession, damaged, nil); attempt != nil || !errors.Is(err, errMalformedGeneration) {
		t.Fatalf("damage with no attempt = %+v %v", attempt, err)
	}
	first, err := r.prepareSuccession(ctx, m2eSession, hookSnap(2, m2ePrior, 0), nil)
	if err != nil || first.priorGen != 2 || first.priorID != m2ePrior || first.maxGenFloor != 2 || first.maxEndedFloor != 0 {
		t.Fatalf("first attempt = %+v %v", first, err)
	}
	if again, err := r.prepareSuccession(ctx, m2eSession, damaged, nil); again != first || !errors.Is(err, errMalformedGeneration) {
		t.Fatalf("damage did not keep the pinned attempt: %+v %v", again, err)
	}
	raised, err := r.prepareSuccession(ctx, m2eSession, hookSnap(2, m2ePrior, 1), nil)
	if err != nil || raised != first || raised.maxEndedFloor != 1 || raised.maxGenFloor != 2 {
		t.Fatalf("ended floor did not rise inside the predecessor: %+v %v", raised, err)
	}
	if same, err := r.prepareSuccession(ctx, m2eSession, hookSnap(2, m2ePrior, 1), nil); err != nil || same.maxEndedFloor != 1 || same.maxGenFloor != 2 {
		t.Fatalf("a repeated observation moved the floors: %+v %v", same, err)
	}
	veto, err := r.prepareSuccession(ctx, m2eSession, hookSnap(2, m2ePrior, 2), nil)
	if veto != first || !errors.Is(err, errGenerationFloor) || veto.maxEndedFloor != 2 {
		t.Fatalf("ended predecessor was reusable: %+v %v", veto, err)
	}

	current := m2eSession
	r = eligibleResolver()
	r.Getenv = func(key string) string {
		if key == "CLAUDE_CODE_SESSION_ID" {
			return current
		}
		return ""
	}
	pinned, err := r.prepareSuccession(ctx, m2eSession, hookSnap(1, m2ePrior, 0), nil)
	if err != nil || pinned.priorID != m2ePrior {
		t.Fatal(err)
	}
	current = "session-b"
	if attempt, err := r.prepareSuccession(ctx, "session-b", sessionproof.Snapshot{}, nil); attempt != nil || err != nil || r.succession != pinned {
		t.Fatalf("another session without a hook record clobbered the pin: %+v %v", r.succession, err)
	}
	other, err := r.prepareSuccession(ctx, "session-b", hookSnap(3, m2eOther, 0), nil)
	if err != nil || other.session != "session-b" || other.priorID != m2eOther || other == pinned {
		t.Fatalf("the other session did not pin its own predecessor: %+v %v", other, err)
	}

	r = eligibleResolver()
	r.SuccessionEnabled = func(context.Context) bool { return false }
	if attempt, err := r.prepareSuccession(ctx, m2eSession, hookSnap(1, m2ePrior, 0), nil); attempt != nil || err != nil || r.succession != nil {
		t.Fatalf("disabled succession stored an attempt: %+v %v", attempt, err)
	}

	r = eligibleResolver()
	if _, err := r.prepareSuccession(ctx, m2eSession, hookSnap(1, m2ePrior, 0), nil); err != nil {
		t.Fatal(err)
	}
	r.last = Bound{SessionID: m2eSession, Generation: 5}
	if attempt, err := r.prepareSuccession(ctx, m2eSession, hookSnap(1, m2ePrior, 0), nil); !errors.Is(err, errGenerationFloor) || attempt.maxGenFloor != 5 {
		t.Fatalf("process floor did not stick: %+v %v", attempt, err)
	}

	for _, tc := range []struct {
		name      string
		snap      sessionproof.Snapshot
		childID   string
		childHook bool
		ok        bool
	}{
		{name: "origin shim names the predecessor", snap: shimSnap(2, m2eChild, m2ePrior), ok: true},
		{name: "origin shim matches the expected child", snap: shimSnap(2, m2eChild, m2ePrior), childID: m2eChild, ok: true},
		{name: "origin shim is a different child", snap: shimSnap(2, m2eFork, m2ePrior), childID: m2eChild},
		{name: "origin hook winner", snap: hookSnap(2, m2eChild, 0), childID: m2eChild, childHook: true, ok: true},
		{name: "generation-only origin hook", snap: hookSnap(2, m2eOther, 0)},
		{name: "origin hook id mismatch", snap: hookSnap(2, m2eOther, 0), childID: m2eChild, childHook: true},
		{name: "origin hook without child hook", snap: hookSnap(2, m2eChild, 0), childID: m2eChild},
		{name: "hook flag without a child id", snap: hookSnap(2, m2eChild, 0), childHook: true},
		{name: "origin hook names a predecessor", snap: sessionproof.Snapshot{
			Generation: 2, GenerationState: sessionproof.FileValid,
			Record:      sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: m2eChild, PriorGeneration: 1, PriorExecutionID: m2ePrior},
			RecordState: sessionproof.FileValid,
		}, childID: m2eChild, childHook: true},
		{name: "origin hook names only a prior execution", snap: sessionproof.Snapshot{
			Generation: 2, GenerationState: sessionproof.FileValid,
			Record:      sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: m2eChild, PriorExecutionID: m2ePrior},
			RecordState: sessionproof.FileValid,
		}, childID: m2eChild, childHook: true},
		{name: "shim names another predecessor", snap: shimSnap(2, m2eChild, m2eOther)},
		{name: "shim prior generation disagrees", snap: sessionproof.Snapshot{
			Generation: 2, GenerationState: sessionproof.FileValid,
			Record: sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 2, ExecutionID: m2eChild, PriorGeneration: 0, PriorExecutionID: m2ePrior}, RecordState: sessionproof.FileValid,
		}},
		{name: "unknown origin", snap: sessionproof.Snapshot{
			Generation: 2, GenerationState: sessionproof.FileValid,
			Record: sessionproof.Record{Version: sessionproof.FormatVersion, Origin: "other", Generation: 2, ExecutionID: m2eChild}, RecordState: sessionproof.FileValid,
		}},
		{name: "record absent", snap: sessionproof.Snapshot{Generation: 2, GenerationState: sessionproof.FileValid}},
		{name: "record is not the next generation", snap: hookSnap(3, m2eChild, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := eligibleResolver()
			if _, err := r.prepareSuccession(ctx, m2eSession, hookSnap(1, m2ePrior, 0), nil); err != nil {
				t.Fatal(err)
			}
			r.succession.childID = tc.childID
			r.succession.childHook = tc.childHook
			attempt, err := r.prepareSuccession(ctx, m2eSession, tc.snap, nil)
			if tc.ok {
				if err != nil || attempt.maxGenFloor != 2 {
					t.Fatalf("published successor was refused: %+v %v", attempt, err)
				}
				return
			}
			if !errors.Is(err, errGenerationFloor) || attempt.maxGenFloor < 2 {
				t.Fatalf("unpublished higher floor was accepted: %+v %v", attempt, err)
			}
		})
	}
}

func TestSuccessorOf(t *testing.T) {
	record := hookSnap(1, m2ePrior, 0)
	for _, tc := range []struct {
		name string
		snap sessionproof.Snapshot
		b    Bound
		want bool
	}{
		{name: "hookless child", snap: record, b: Bound{ExecutionID: m2eChild, Generation: 2, SessionID: m2eSession, Class: hooklessClass(m2ePrior, 1)}, want: true},
		{name: "hook winner", snap: record, b: Bound{ExecutionID: m2eChild, Generation: 2, SessionID: m2eSession, Class: hubclient.Classification{Kind: hubclient.CandidateOrdinary, HookSeen: true, CreationSource: "hook", PriorExecutionID: m2ePrior, PriorGeneration: 1}}, want: true},
		{name: "absent record", snap: sessionproof.Snapshot{}, b: Bound{Generation: 2, SessionID: m2eSession, Class: hooklessClass(m2ePrior, 1)}},
		{name: "shim record", snap: shimSnap(1, m2ePrior, m2eOther), b: Bound{Generation: 2, SessionID: m2eSession, Class: hooklessClass(m2ePrior, 1)}},
		{name: "wrong generation", snap: record, b: Bound{Generation: 3, SessionID: m2eSession, Class: hooklessClass(m2ePrior, 1)}},
		{name: "unnamed session", snap: record, b: Bound{Generation: 2, Class: hooklessClass(m2ePrior, 1)}},
		{name: "hookless other predecessor", snap: record, b: Bound{Generation: 2, SessionID: m2eSession, Class: hooklessClass(m2eOther, 1)}},
		{name: "hook seen shim class", snap: record, b: Bound{Generation: 2, SessionID: m2eSession, Class: hubclient.Classification{Kind: hubclient.CandidateShimSuccession, HookSeen: true, PriorExecutionID: m2ePrior, PriorGeneration: 1}}},
		{name: "ordinary other predecessor", snap: record, b: Bound{Generation: 2, SessionID: m2eSession, Class: hubclient.Classification{Kind: hubclient.CandidateOrdinary, HookSeen: true, CreationSource: "hook", PriorExecutionID: m2eOther, PriorGeneration: 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := successorOf(tc.snap, tc.b); got != tc.want {
				t.Fatalf("successor = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestShimPublisherSelection(t *testing.T) {
	r := eligibleResolver()
	if r.shimPublisher() != nil {
		t.Fatal("nil evidence produced a publisher")
	}
	evidence := &seqEvidence{}
	r.Evidence = evidence
	if r.shimPublisher() != nil {
		t.Fatal("a snapshot store was treated as a publisher")
	}
	both := &publishingEvidence{}
	r.Evidence = both
	if r.shimPublisher() != both {
		t.Fatal("the evidence publisher was not used")
	}
	explicit := &countingPublisher{}
	r.Publisher = explicit
	if r.shimPublisher() != explicit {
		t.Fatal("an explicit publisher did not take priority")
	}
}

func TestRetireConfirmedKeepsADifferentExecution(t *testing.T) {
	r := eligibleResolver()
	r.succession = &successionAttempt{session: m2eSession, priorGen: 2, priorID: m2eOther}
	r.retireConfirmed(m2eSession, &lostProof{generation: 1, executionID: m2ePrior})
	if !r.gone[m2ePrior] || r.gone[m2eOther] {
		t.Fatalf("confirmed loss retired another execution: %+v", r.gone)
	}
	r = eligibleResolver()
	r.retireConfirmed(m2eSession, nil)
	r.retireConfirmed(m2eSession, &lostProof{})
	if proof := hookLossProof(sessionproof.Snapshot{}, 1); proof != nil || len(r.gone) != 0 {
		t.Fatalf("empty proof retired an execution: %+v proof %+v", r.gone, proof)
	}
	if proof := hookLossProof(shimSnap(2, m2eChild, m2ePrior), 1); proof != nil {
		t.Fatalf("shim record was treated as the lost hook execution: %+v", proof)
	}
	if proof := hookLossProof(hookSnap(1, m2ePrior, 0), 1); proof == nil || proof.executionID != m2ePrior || proof.generation != 1 {
		t.Fatalf("hook loss proof = %+v", proof)
	}
}

func lossProof(proven bool, hint sessionproof.Snapshot, snaps []sessionproof.Snapshot) *lostProof {
	if !proven {
		return nil
	}
	if proof := hookLossProof(hint, hint.Record.Generation); proof != nil {
		return proof
	}
	if len(snaps) > 0 {
		return hookLossProof(snaps[0], snaps[0].Record.Generation)
	}
	return nil
}

func TestM2eReplayRefusals(t *testing.T) {
	type outcome struct {
		name        string
		proven      bool
		wantGone    bool
		wantErr     error
		status      int
		code        string
		message     string
		details     string
		disableAt   int
		hint        sessionproof.Snapshot
		snaps       []sessionproof.Snapshot
		inspectErr  error
		publisher   *countingPublisher
		wantCalls   int
		wantTried   bool
		wantEnded   int
		wantGen     int
		hookReply   bool
		replyGen    int
		replyID     string
		replyPrior  string
		rawReply    string
		otherClient bool
	}
	// disableAt counts SuccessionEnabled calls. 3 stops before HTTP, 4 stops after it.
	cases := []outcome{
		{name: "generic refusal keeps the predecessor", status: http.StatusConflict, code: "lost", message: "mailbox busy", details: `{"reason":"busy"}`, wantTried: true},
		{name: "proven loss retires only the predecessor", proven: true, wantGone: true, status: http.StatusConflict, code: "lost", message: "mailbox busy", details: `{"reason":"busy"}`, wantTried: true},
		{name: "ended through retires the predecessor", wantGone: true, status: http.StatusConflict, code: "lost", message: "ended", details: `{"reason":"ended_through"}`, wantTried: true},
		{name: "older hub maps to lost", wantErr: errLost, status: http.StatusNotFound, code: "not_found", message: "unknown API route", wantTried: true},
		{name: "older hub after proven loss", proven: true, wantGone: true, wantErr: errLost, status: http.StatusNotFound, code: "not_found", message: "unknown API route", wantTried: true},
		{name: "off before dispatch", disableAt: 3, wantErr: errGenerationFloor},
		{name: "off before dispatch after proof", proven: true, disableAt: 3, wantErr: errGenerationFloor, wantGone: true},
		{name: "off after commit", disableAt: 4, wantErr: errGenerationFloor, wantTried: true},
		{name: "off after commit with proof", proven: true, disableAt: 4, wantErr: errGenerationFloor, wantGone: true, wantTried: true},
		{name: "publisher error", publisher: &countingPublisher{err: errors.New("write")}, wantErr: errGenerationFloor, wantCalls: 1, wantTried: true},
		{name: "publisher veto", publisher: &countingPublisher{veto: true}, wantErr: errGenerationFloor, wantCalls: 1, wantTried: true},
		{name: "publisher declines", publisher: &countingPublisher{}, wantErr: errGenerationFloor, wantCalls: 1, wantTried: true},
		{name: "publisher veto after proof does not retire the child", proven: true, publisher: &countingPublisher{veto: true}, wantErr: errGenerationFloor, wantGone: true, wantCalls: 1, wantTried: true},
		{name: "hash observation still admits", publisher: &countingPublisher{admitted: true, observed: true}, wantCalls: 1, wantGone: true, snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), shimSnap(2, m2eChild, m2ePrior)}},
		{name: "stale record rejects the child", publisher: &countingPublisher{admitted: true}, wantErr: errGenerationFloor, wantCalls: 1, wantTried: true, snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0)}},
		{name: "stale record after proof retires the predecessor", proven: true, publisher: &countingPublisher{admitted: true}, wantErr: errGenerationFloor, wantGone: true, wantCalls: 1, wantTried: true, snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0)}},
		{name: "hook winner", hookReply: true, publisher: &countingPublisher{admitted: true}, wantCalls: 1, wantGone: true, snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0)}},
		{name: "wrong generation", replyGen: 3, wantErr: errInvalidCandidate, wantTried: true},
		{name: "wrong predecessor", replyPrior: m2eOther, wantErr: errInvalidCandidate, wantTried: true},
		{name: "other session", otherClient: true, wantErr: errInvalidCandidate, wantTried: true},
		{name: "unclassified reply", rawReply: `{"execution_id":"` + m2eChild + `","generation":2,"capabilities":["succession_proof"]}`, wantErr: errInvalidCandidate, wantTried: true},
		{name: "omitted session id", rawReply: `{"execution_id":"` + m2eChild + `","generation":2,"capabilities":["shell_scope","file_claims","succession_proof"],"prior_execution_id":"` + m2ePrior + `","creation_source":"shim","creation_proof":"shim_succession","hook_seen":false}`, wantErr: errInvalidCandidate, wantTried: true},
		{name: "invalid reply after proof retires the predecessor", proven: true, rawReply: `{"execution_id":"` + m2eChild + `","generation":2,"capabilities":["shell_scope","file_claims","succession_proof"],"prior_execution_id":"` + m2ePrior + `","creation_source":"shim","creation_proof":"shim_succession","hook_seen":false}`, wantErr: errInvalidCandidate, wantGone: true, wantTried: true},
		{name: "ended floor", snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 1)}, wantErr: errGenerationFloor},
		{name: "ended floor after proof", proven: true, snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 1)}, wantErr: errGenerationFloor, wantGone: true},
		{name: "unreadable evidence", inspectErr: errors.New("unreadable"), hint: hookSnap(1, m2ePrior, 0), proven: true, wantErr: errMalformedGeneration, wantGone: true},
		{name: "unreadable evidence without proof", inspectErr: errors.New("unreadable"), wantErr: errMalformedGeneration},
		{name: "unreadable evidence ignores a shim hint", inspectErr: errors.New("unreadable"), hint: shimSnap(2, m2eChild, m2ePrior), proven: true, wantErr: errMalformedGeneration},
		{name: "hint ended is retained", hint: sessionproof.Snapshot{Ended: 1, EndedState: sessionproof.FileValid}, snaps: []sessionproof.Snapshot{hookSnap(2, m2ePrior, 0)}, disableAt: 3, wantEnded: 1, wantErr: errGenerationFloor},
		{name: "absent hint ended is ignored", hint: sessionproof.Snapshot{Ended: 1}, snaps: []sessionproof.Snapshot{hookSnap(2, m2ePrior, 0)}, disableAt: 3, wantErr: errGenerationFloor},
		{name: "damaged hint generation is ignored", hint: sessionproof.Snapshot{Generation: 4, GenerationState: sessionproof.FileDamaged, Record: sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 4, ExecutionID: m2eOther}, RecordState: sessionproof.FileValid}, snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}, disableAt: 3, wantGen: 1, wantErr: errGenerationFloor},
		{name: "hint generation raises the floor", hint: sessionproof.Snapshot{Generation: 3, GenerationState: sessionproof.FileValid}, snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}, wantGen: 3, wantErr: errGenerationFloor},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pub := tc.publisher
			if pub == nil {
				pub = &countingPublisher{admitted: true}
			}
			snaps := tc.snaps
			if snaps == nil && tc.inspectErr == nil {
				snaps = []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), shimSnap(2, m2eChild, m2ePrior)}
			}
			evidence := &seqEvidence{snaps: snaps, err: tc.inspectErr}
			enabled := 0
			r := eligibleResolver()
			r.Evidence = evidence
			r.Publisher = pub
			if tc.disableAt > 0 {
				stop := tc.disableAt
				r.SuccessionEnabled = func(context.Context) bool {
					enabled++
					return enabled < stop
				}
			}
			var paths []string
			r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
				paths = append(paths, req.URL.Path)
				if tc.rawReply != "" {
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, tc.rawReply)
					return
				}
				if tc.status != 0 {
					writeHubError(t, w, tc.status, tc.code, tc.message, tc.details)
					return
				}
				id, prior, gen := m2eChild, m2ePrior, 2
				if tc.replyID != "" {
					id = tc.replyID
				}
				if tc.replyPrior != "" {
					prior = tc.replyPrior
				}
				if tc.replyGen != 0 {
					gen = tc.replyGen
				}
				session := m2eSession
				if tc.otherClient {
					session = "other-session"
				}
				writeShimChild(t, w, id, session, prior, gen, tc.hookReply)
				_ = body
			})
			bound, ok, err := r.replaySuccession(t.Context(), m2eSession, tc.hint, lossProof(tc.proven, tc.hint, snaps), nil)
			if tc.code == "not_found" {
				if !errors.Is(err, errLost) || hubclient.OlderHub(err) || strings.Contains(err.Error(), "not_found") || strings.Contains(err.Error(), "unknown API route") {
					t.Fatalf("older hub error leaked: %v", err)
				}
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || !ok || bound.ExecutionID != "" {
					t.Fatalf("replay = %+v, ok %t, err %v", bound, ok, err)
				}
			} else if tc.status != 0 {
				if err == nil || !ok || bound.ExecutionID != "" {
					t.Fatalf("refusal was admitted: %+v ok %t err %v", bound, ok, err)
				}
			} else if err != nil || !ok || bound.ExecutionID != m2eChild || bound.Generation != 2 || r.Lost() {
				t.Fatalf("child was not admitted: %+v ok %t err %v lost %t", bound, ok, err, r.Lost())
			}
			if tc.wantGone != r.gone[m2ePrior] || r.gone[m2eChild] || r.gone[m2eFork] {
				t.Fatalf("gone = %+v, want predecessor %t and no child", r.gone, tc.wantGone)
			}
			if pub.calls != tc.wantCalls {
				t.Fatalf("publisher calls = %d, want %d", pub.calls, tc.wantCalls)
			}
			if tc.wantTried && (r.succession == nil || !r.succession.tried || r.succession.priorID != m2ePrior) {
				t.Fatalf("attempt was not pinned: %+v", r.succession)
			}
			if !tc.wantTried && r.succession != nil && r.succession.tried {
				t.Fatalf("attempt was marked tried without a dispatch: %+v", r.succession)
			}
			if tc.wantEnded != 0 && (r.succession == nil || r.succession.maxEndedFloor != tc.wantEnded) {
				t.Fatalf("ended floor = %+v, want %d", r.succession, tc.wantEnded)
			}
			if tc.wantGen != 0 && (r.succession == nil || r.succession.maxGenFloor != tc.wantGen) {
				t.Fatalf("generation floor = %+v, want %d", r.succession, tc.wantGen)
			}
			for _, path := range paths {
				if path == "/v1/sessions/succeed" {
					t.Fatalf("plain succeed route was called: %v", paths)
				}
			}
			if tc.hookReply && (bound.HookSeen == false || pub.lastHook == false) {
				t.Fatalf("hook winner was published as a shim child: %+v hook %t", bound, pub.lastHook)
			}
			if tc.wantCalls > 0 && !tc.hookReply && pub.err == nil && tc.wantErr == nil && pub.lastPrior.ExecutionID != m2ePrior {
				t.Fatalf("publisher prior = %+v", pub.lastPrior)
			}
		})
	}
	// The cases above hijack to simulate a dropped reply. A typed transport error
	// still has to retire a proven predecessor and leave the child unmarked.
	t.Run("typed transport error", func(t *testing.T) {
		r := eligibleResolver()
		r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}}
		r.Publisher = &countingPublisher{admitted: true}
		r.Hub = &hubclient.Client{Config: config{"http://127.0.0.1"}, HTTP: &http.Client{Transport: adoptionTransport(func(*http.Request) (*http.Response, error) {
			return nil, errDroppedReply
		})}}
		// ValidateURL accepts 127.0.0.1. The transport fails before a connection.
		if _, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, &lostProof{generation: 1, executionID: m2ePrior}, nil); !ok || !isDroppedReply(err) || !r.gone[m2ePrior] || r.gone[m2eChild] || r.succession == nil || !r.succession.tried {
			t.Fatalf("dropped reply = ok %t err %v gone %+v attempt %+v", ok, err, r.gone, r.succession)
		}
	})
}

func TestM2eReplaySkipsWhenItCannotPublish(t *testing.T) {
	ctx := t.Context()
	r := eligibleResolver()
	r.Hub = newScriptHub(t, func(http.ResponseWriter, *http.Request, []byte) {
		t.Error("succeed was sent without a publisher")
	})
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}}
	if bound, ok, err := r.replaySuccession(ctx, m2eSession, sessionproof.Snapshot{}, &lostProof{generation: 1, executionID: m2ePrior}, nil); ok || err != nil || bound != (Bound{}) || len(r.gone) != 0 {
		t.Fatalf("nil publisher = %+v ok %t err %v gone %+v", bound, ok, err, r.gone)
	}
	r.Publisher = &countingPublisher{admitted: true}
	r.Hub = nil
	if _, ok, err := r.replaySuccession(ctx, m2eSession, sessionproof.Snapshot{}, &lostProof{generation: 1, executionID: m2ePrior}, nil); ok || err != nil || len(r.gone) != 0 {
		t.Fatalf("nil hub = ok %t err %v gone %+v", ok, err, r.gone)
	}
	r.Hub = newScriptHub(t, func(http.ResponseWriter, *http.Request, []byte) {
		t.Error("succeed was sent while succession was off")
	})
	r.SuccessionEnabled = func(context.Context) bool { return false }
	evidence := r.Evidence.(*seqEvidence)
	if _, ok, err := r.replaySuccession(ctx, m2eSession, hookSnap(1, m2ePrior, 0), &lostProof{generation: 1, executionID: m2ePrior}, nil); ok || err != nil || evidence.calls != 0 || len(r.gone) != 0 {
		t.Fatalf("disabled succession read evidence or retired the predecessor: ok %t err %v calls %d gone %+v", ok, err, evidence.calls, r.gone)
	}
	r = eligibleResolver()
	r.Publisher = &countingPublisher{admitted: true}
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{shimSnap(2, m2eChild, m2ePrior)}}
	r.Hub = newScriptHub(t, func(http.ResponseWriter, *http.Request, []byte) {
		t.Error("a shim record started succession")
	})
	if _, ok, err := r.replaySuccession(ctx, m2eSession, sessionproof.Snapshot{}, &lostProof{generation: 1, executionID: m2ePrior}, nil); ok || err != nil || len(r.gone) != 0 {
		t.Fatalf("shim record = ok %t err %v gone %+v", ok, err, r.gone)
	}
}

func TestM2eDiscoveredChildReplaysPinnedPredecessor(t *testing.T) {
	ctx := t.Context()
	discovered := Bound{ExecutionID: m2eChild, Generation: 2, SessionID: m2eSession, Class: hooklessClass(m2ePrior, 1)}
	r := eligibleResolver()
	r.Publisher = &countingPublisher{admitted: true}
	r.Evidence = &seqEvidence{}
	r.Hub = newScriptHub(t, func(http.ResponseWriter, *http.Request, []byte) { t.Error("lookup sent succeed") })
	if bound, ok, err := r.admitDiscoveredChild(ctx, m2eSession, discovered, hookSnap(1, m2ePrior, 0), false); ok || err != nil || bound != (Bound{}) {
		t.Fatalf("closed succession admitted a child: %+v %t %v", bound, ok, err)
	}
	if _, ok, err := r.admitDiscoveredChild(ctx, m2eSession, Bound{Generation: 9, SessionID: m2eSession}, hookSnap(1, m2ePrior, 0), true); ok || err != nil {
		t.Fatalf("unrelated bind entered succession: ok %t err %v", ok, err)
	}
	r.Publisher = nil
	if _, ok, err := r.admitDiscoveredChild(ctx, m2eSession, discovered, hookSnap(1, m2ePrior, 0), true); ok || err != nil {
		t.Fatalf("missing publisher entered succession: ok %t err %v", ok, err)
	}

	r = eligibleResolver()
	r.Publisher = &countingPublisher{admitted: true}
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), shimSnap(2, m2eChild, m2ePrior)}}
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
	})
	bound, ok, err := r.admitDiscoveredChild(ctx, m2eSession, discovered, hookSnap(1, m2ePrior, 0), true)
	if err != nil || !ok || bound.ExecutionID != m2eChild || r.bound.ExecutionID != m2eChild || !r.gone[m2ePrior] || r.gone[m2eChild] {
		t.Fatalf("discovered child = %+v ok %t err %v bound %+v gone %+v", bound, ok, err, r.bound, r.gone)
	}

	r = eligibleResolver()
	r.bound = Bound{ExecutionID: m2eOther, Generation: 1, SessionID: m2eSession}
	r.lost = true
	forkPub := &countingPublisher{admitted: true}
	r.Publisher = forkPub
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), shimSnap(2, m2eFork, m2ePrior)}}
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeShimChild(t, w, m2eFork, m2eSession, m2ePrior, 2, false)
	})
	if _, ok, err := r.admitDiscoveredChild(ctx, m2eSession, discovered, hookSnap(1, m2ePrior, 0), true); !ok || !errors.Is(err, errInvalidCandidate) || forkPub.calls != 0 || r.bound.ExecutionID != m2eOther || !r.lost || len(r.gone) != 0 || r.last.ExecutionID != "" {
		t.Fatalf("fork changed resolver state: ok %t err %v bound %+v lost %t gone %+v last %+v calls %d", ok, err, r.bound, r.lost, r.gone, r.last, forkPub.calls)
	}

	r = eligibleResolver()
	r.Publisher = &countingPublisher{admitted: true}
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}}
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeHubError(t, w, http.StatusConflict, "lost", "mailbox busy", `{"reason":"busy"}`)
	})
	if _, ok, err := r.admitDiscoveredChild(ctx, m2eSession, discovered, hookSnap(1, m2ePrior, 0), true); !ok || err == nil || len(r.gone) != 0 {
		t.Fatalf("generic refusal of a discovered child retired state: ok %t err %v gone %+v", ok, err, r.gone)
	}
}

func TestM2eRefreshAndRenew(t *testing.T) {
	lost := func(w http.ResponseWriter, req *http.Request, _ []byte) {
		if req.URL.Path == "/v1/sessions/succeed" {
			t.Errorf("plain succeed route: %s", req.URL.Path)
		}
		if req.URL.Path == "/v1/bind" || strings.HasSuffix(req.URL.Path, "/heartbeat") {
			writeHubError(t, w, http.StatusConflict, "lost", "expired generations cannot be revived", "")
			return
		}
		if req.URL.Path == "/v1/sessions/succeed/exact" {
			writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
			return
		}
		t.Errorf("unexpected %s", req.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}
	t.Run("refresh publishes", func(t *testing.T) {
		r := eligibleResolver()
		r.Publisher = &countingPublisher{admitted: true}
		r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0), shimSnap(2, m2eChild, m2ePrior)}}
		r.Hub = newScriptHub(t, lost)
		r.bound = hookExecution(m2ePrior)
		got, err := r.refreshFor(t.Context(), true, true)
		if err != nil || got.ExecutionID != m2eChild || got.HookSeen || !got.Class.IsHooklessSuccession() || r.gone[m2eChild] || !r.gone[m2ePrior] || r.Lost() {
			t.Fatalf("refresh = %+v %v gone %+v lost %t", got, err, r.gone, r.Lost())
		}
	})
	t.Run("refresh without a publisher returns the heartbeat loss", func(t *testing.T) {
		r := eligibleResolver()
		r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0)}}
		r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
			if strings.Contains(req.URL.Path, "succeed") {
				t.Errorf("succeed without a publisher: %s", req.URL.Path)
			}
			lost(w, req, body)
		})
		r.bound = hookExecution(m2ePrior)
		if _, err := r.refreshFor(t.Context(), true, true); !IsCode(err, "lost") || !r.gone[m2ePrior] || r.gone[m2eChild] {
			t.Fatalf("refresh without publisher = %v gone %+v", err, r.gone)
		}
	})
	t.Run("refresh while off does not succeed", func(t *testing.T) {
		r := eligibleResolver()
		r.SuccessionEnabled = func(context.Context) bool { return false }
		r.Publisher = &countingPublisher{admitted: true}
		r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}}
		r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
			if strings.Contains(req.URL.Path, "succeed") {
				t.Errorf("succeed while off: %s", req.URL.Path)
			}
			lost(w, req, body)
		})
		r.bound = hookExecution(m2ePrior)
		if _, err := r.refreshFor(t.Context(), true, true); !IsCode(err, "lost") || len(r.gone) != 0 || !r.legacyGone[m2ePrior] {
			t.Fatalf("off refresh = %v gone %+v legacy %+v", err, r.gone, r.legacyGone)
		}
	})
	t.Run("renew publishes", func(t *testing.T) {
		r := eligibleResolver()
		r.Publisher = &countingPublisher{admitted: true}
		r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0), shimSnap(2, m2eChild, m2ePrior)}}
		r.Hub = newScriptHub(t, lost)
		r.bound = hookExecution(m2ePrior)
		if err := r.Heartbeat(t.Context(), "shim"); err != nil || r.bound.ExecutionID != m2eChild || r.gone[m2eChild] || !r.gone[m2ePrior] || r.Lost() {
			t.Fatalf("renew = %v bound %+v gone %+v lost %t", err, r.bound, r.gone, r.Lost())
		}
	})
	t.Run("renew without a publisher", func(t *testing.T) {
		r := eligibleResolver()
		r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}}
		r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
			if strings.Contains(req.URL.Path, "succeed") {
				t.Errorf("succeed without a publisher: %s", req.URL.Path)
			}
			lost(w, req, body)
		})
		r.bound = hookExecution(m2ePrior)
		if err := r.Heartbeat(t.Context(), "shim"); !IsCode(err, "lost") || !r.gone[m2ePrior] {
			t.Fatalf("renew without publisher = %v gone %+v", err, r.gone)
		}
	})
	t.Run("watch heartbeat does not succeed", func(t *testing.T) {
		r := eligibleResolver()
		r.HeartbeatSource = "watch"
		r.Publisher = &countingPublisher{admitted: true}
		r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0)}}
		r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
			if strings.Contains(req.URL.Path, "succeed") {
				t.Errorf("watch sent succeed: %s", req.URL.Path)
			}
			lost(w, req, body)
		})
		r.bound = hookExecution(m2ePrior)
		if err := r.Heartbeat(t.Context(), "watch"); !IsCode(err, "lost") || !r.gone[m2ePrior] || r.gone[m2eChild] {
			t.Fatalf("watch renew = %v gone %+v", err, r.gone)
		}
	})
}

func TestM2eRow1LostPredecessorCreatesExactChild(t *testing.T) {
	f := newLostPredecessor(t, "claude")
	b, err := f.resolver.Resolve(t.Context(), "")
	if err != nil || b.Generation != 2 || b.ExecutionID == f.prior || b.HookSeen || !b.Classified || !b.Class.IsHooklessSuccession() || b.Class.PriorExecutionID != f.prior || b.Class.PriorGeneration != 1 || b.Rung != 2 {
		t.Fatalf("successor = %+v %v", b, err)
	}
	if f.publisher.calls != 1 || f.resolver.gone[b.ExecutionID] || !f.resolver.gone[f.prior] || f.resolver.Lost() {
		t.Fatalf("publication = calls %d gone %+v lost %t", f.publisher.calls, f.resolver.gone, f.resolver.Lost())
	}
	if countPath(f.requests, "/v1/sessions/succeed/exact") != 1 {
		t.Fatalf("succeed requests = %+v", f.requests)
	}
	assertNoPlainSucceed(t, f.requests)
	var succeed hubclient.SucceedRequest
	for _, req := range f.requests {
		if req.path != "/v1/sessions/succeed/exact" {
			continue
		}
		if err := json.Unmarshal([]byte(req.body), &succeed); err != nil {
			t.Fatal(err)
		}
	}
	if succeed.PriorGeneration != 1 || succeed.PriorExecutionID != f.prior || succeed.Source != "shim" || succeed.ClientPID != 42 || succeed.ClientPIDStartMS != 100 || succeed.SingleSession || succeed.SessionID != m2eSession {
		t.Fatalf("succeed body = %+v", succeed)
	}
}

func TestM2eRow1CodexRootCreatesExactChild(t *testing.T) {
	f := newLostPredecessor(t, "codex")
	b, primary, err := f.resolver.ResolveCall(t.Context(), "", f.session, f.session)
	if err != nil || !primary || b.Generation != 2 || b.HookSeen || !b.Class.IsHooklessSuccession() || b.Class.PriorExecutionID != f.prior || decidedMode(f.resolver) != "root" {
		t.Fatalf("codex root = %+v primary %t err %v mode %s", b, primary, err, decidedMode(f.resolver))
	}
	if countPath(f.requests, "/v1/sessions/succeed/exact") != 1 {
		t.Fatalf("requests = %+v", f.requests)
	}
	assertNoPlainSucceed(t, f.requests)
	for _, req := range f.requests {
		if req.path == "/v1/sessions/succeed/exact" && (strings.Contains(req.body, "client_pid") || strings.Contains(req.body, "single_session")) {
			t.Fatalf("codex id-mode sent a process tuple: %s", req.body)
		}
	}
}

func TestM2eRow1GenerationFileOmissionStillAdmits(t *testing.T) {
	f := newLostPredecessor(t, "claude")
	f.publisher.failHash = true
	b, err := f.resolver.Resolve(t.Context(), "")
	if err != nil || b.Generation != 2 || b.HookSeen || !b.Class.IsHooklessSuccession() || f.resolver.gone[b.ExecutionID] || !f.resolver.gone[f.prior] {
		t.Fatalf("child whose generation file was not replaced = %+v %v gone %+v", b, err, f.resolver.gone)
	}
	generation, err := os.ReadFile(f.proof)
	if err != nil || string(generation) != "1\n" {
		t.Fatalf("generation file = %q %v", generation, err)
	}
	raw, err := os.ReadFile(f.proof + ".execution")
	if err != nil {
		t.Fatal(err)
	}
	record, err := sessionproof.DecodeRecord(raw)
	if err != nil || record.Origin != sessionproof.OriginShim || record.ExecutionID != b.ExecutionID || record.PriorExecutionID != f.prior || record.Generation != 2 {
		t.Fatalf("execution record = %+v %v", record, err)
	}
}

// errDroppedReply is a transport failure after the hub may have acted. The client shows it
// only as fixed transport text, so tests find it by identity.
var errDroppedReply = errors.New("dropped reply")

func isDroppedReply(err error) bool {
	return errors.Is(err, errDroppedReply) && strings.Contains(err.Error(), "hub unreachable, or its answer was not valid HTTP") && !strings.Contains(err.Error(), "dropped reply")
}

func TestM2eRow2DroppedReplyReplaysSameChild(t *testing.T) {
	f := newLostPredecessor(t, "claude")
	var dropped atomic.Bool
	var firstChild string
	inner := f.resolver.Hub.HTTP.Transport
	f.resolver.Hub.HTTP.Transport = adoptionTransport(func(req *http.Request) (*http.Response, error) {
		res, err := inner.RoundTrip(req)
		if err != nil || !strings.Contains(req.URL.Path, "succeed/exact") || !dropped.CompareAndSwap(false, true) {
			return res, err
		}
		raw, readErr := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		firstChild, _ = fields["execution_id"].(string)
		return nil, errDroppedReply
	})
	if _, err := f.resolver.Resolve(t.Context(), ""); !isDroppedReply(err) || !f.resolver.gone[f.prior] || f.resolver.Lost() || f.publisher.calls != 0 || f.resolver.succession == nil || !f.resolver.succession.tried || f.resolver.succession.priorID != f.prior {
		t.Fatalf("first reply = %v gone %+v lost %t calls %d attempt %+v", err, f.resolver.gone, f.resolver.Lost(), f.publisher.calls, f.resolver.succession)
	}
	b, err := f.resolver.Resolve(t.Context(), "")
	if err != nil || b.ExecutionID != firstChild || b.Generation != 2 || b.HookSeen || !b.Class.IsHooklessSuccession() || f.publisher.calls != 1 || f.resolver.gone[b.ExecutionID] {
		t.Fatalf("replay = %+v %v child %s calls %d gone %+v", b, err, firstChild, f.publisher.calls, f.resolver.gone)
	}
	if countPath(f.requests, "/v1/sessions/succeed/exact") != 2 {
		t.Fatalf("replay did not send the same route twice: %+v", f.requests)
	}
	assertNoPlainSucceed(t, f.requests)
	var priors []string
	for _, req := range f.requests {
		if req.path != "/v1/sessions/succeed/exact" {
			continue
		}
		var body hubclient.SucceedRequest
		if err := json.Unmarshal([]byte(req.body), &body); err != nil {
			t.Fatal(err)
		}
		priors = append(priors, body.PriorExecutionID)
		if body.PriorGeneration != 1 {
			t.Fatalf("replay changed the predecessor generation: %+v", body)
		}
	}
	if len(priors) != 2 || priors[0] != f.prior || priors[1] != f.prior {
		t.Fatalf("priors = %v", priors)
	}
}

func TestM2eRow5OlderHubResolveStaysLost(t *testing.T) {
	f := newLostPredecessor(t, "claude")
	inner := f.resolver.Hub.HTTP.Transport
	f.resolver.Hub.HTTP.Transport = adoptionTransport(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "succeed/exact") {
			body := `{"error":{"code":"not_found","message":"unknown API route","details":{}}}`
			return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}, nil
		}
		return inner.RoundTrip(req)
	})
	b, err := f.resolver.Resolve(t.Context(), "")
	if b != (Bound{}) || !errors.Is(err, errLost) || hubclient.OlderHub(err) || strings.Contains(err.Error(), "not_found") || strings.Contains(err.Error(), "unknown API route") {
		t.Fatalf("older hub = %+v %v", b, err)
	}
	if !f.resolver.gone[f.prior] || f.publisher.calls != 0 || f.resolver.Lost() {
		t.Fatalf("refusal state calls %d gone %+v lost %t", f.publisher.calls, f.resolver.gone, f.resolver.Lost())
	}
	if countPath(f.requests, "/v1/sessions/succeed/exact") != 0 {
		t.Fatalf("the injected 404 was not the only succeed attempt: %+v", f.requests)
	}
	assertNoPlainSucceed(t, f.requests)
	for _, req := range f.requests {
		if req.path == "/v1/sessions" && strings.Contains(req.body, `"generation":0`) {
			t.Fatalf("generation 0 followed the 404: %s", req.body)
		}
	}
}

func TestM2eSessionEvidencePublishesLostPredecessor(t *testing.T) {
	f := newLostPredecessor(t, "claude")
	sessions := f.resolver.Evidence.(*hook.Sessions)
	// Publisher stays nil: the sessions value is the production publisher. The
	// pinned clock keeps a slow disk inside the 50ms evidence hold.
	f.resolver.Publisher = nil
	sessions.SetPublicationGuards(f.resolver.SuccessionObserved, f.resolver.ParentAlive)
	b, err := f.resolver.Resolve(t.Context(), "")
	if err != nil || b.Generation != 2 || b.HookSeen || !b.Class.IsHooklessSuccession() || b.Class.PriorExecutionID != f.prior || b.Class.PriorGeneration != 1 {
		t.Fatalf("session evidence did not publish the child: %+v %v", b, err)
	}
	if f.resolver.gone[b.ExecutionID] || !f.resolver.gone[f.prior] || f.resolver.Lost() {
		t.Fatalf("gone = %+v lost %t", f.resolver.gone, f.resolver.Lost())
	}
	if countPath(f.requests, "/v1/sessions/succeed/exact") != 1 {
		t.Fatalf("requests = %+v", f.requests)
	}
	assertNoPlainSucceed(t, f.requests)
	raw, err := os.ReadFile(f.proof + ".execution")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := sessionproof.DecodeRecord(raw)
	if err != nil || rec.Origin != sessionproof.OriginShim || rec.ExecutionID != b.ExecutionID || rec.PriorExecutionID != f.prior || rec.Generation != 2 {
		t.Fatalf("published record = %+v %v", rec, err)
	}
}

func TestM2eOffDoesNotSucceed(t *testing.T) {
	f := newLostPredecessor(t, "claude")
	f.resolver.SuccessionEnabled = func(context.Context) bool { return false }
	b, err := f.resolver.Resolve(t.Context(), "")
	if b != (Bound{}) || !IsCode(err, "lost") || f.publisher.calls != 0 || len(f.resolver.gone) != 0 {
		t.Fatalf("off succession = %+v %v calls %d gone %+v", b, err, f.publisher.calls, f.resolver.gone)
	}
	if countPath(f.requests, "/v1/sessions/succeed/exact") != 0 {
		t.Fatalf("off sent succeed: %+v", f.requests)
	}
}

func TestM2eFreshHooklessRegistrationDoesNotSucceed(t *testing.T) {
	h := newRestartableBindingHub(t)
	cwd := t.TempDir()
	sessions := pinnedEvidenceSessions(t, filepath.Join(t.TempDir(), "hub.token"))
	httpClient := h.srv.Client()
	var requests []resolverWireRequest
	recordResolverRequests(httpClient, &requests)
	pub := &countingPublisher{admitted: true}
	r := &Resolver{
		Hub: &hubclient.Client{Config: config{h.srv.URL}, HTTP: httpClient}, Client: "claude", Host: "host", CWD: cwd, Grace: 0,
		Getenv: func(key string) string {
			if key == "CLAUDE_CODE_SESSION_ID" {
				return m2eSession
			}
			return ""
		},
		Evidence: sessions, Publisher: pub, SuccessionEnabled: func(context.Context) bool { return true }, ParentAlive: func() bool { return true },
	}
	b, err := r.Resolve(t.Context(), "")
	if err != nil || b.Generation != 1 || b.ExecutionID == "" || pub.calls != 0 {
		t.Fatalf("fresh registration = %+v %v calls %d", b, err, pub.calls)
	}
	if countPath(requests, "/v1/sessions/succeed/exact") != 0 {
		t.Fatalf("fresh hookless session entered succeed: %+v", requests)
	}
	var registered bool
	for _, req := range requests {
		if (req.path == "/v1/sessions" || req.path == "/v1/sessions/outside") && strings.Contains(req.body, `"source":"mcp"`) {
			registered = true
		}
	}
	if !registered {
		t.Fatalf("fresh session did not register at generation 0: %+v", requests)
	}
}

func TestM2eExcludedCallersDoNotSucceed(t *testing.T) {
	t.Run("codex subagent", func(t *testing.T) {
		f := newLostPredecessor(t, "codex")
		b, primary, err := f.resolver.ResolveCall(t.Context(), "", f.session, "other-thread")
		if b != (Bound{}) || primary || !IsCode(err, "unbound") || f.publisher.calls != 0 || countPath(f.requests, "/v1/sessions/succeed/exact") != 0 {
			t.Fatalf("subagent = %+v primary %t err %v calls %d requests %+v", b, primary, err, f.publisher.calls, f.requests)
		}
	})
	t.Run("watch resolve", func(t *testing.T) {
		f := newLostPredecessor(t, "claude")
		f.resolver.HeartbeatSource = "watch"
		if _, err := f.resolver.Resolve(t.Context(), ""); f.publisher.calls != 0 || countPath(f.requests, "/v1/sessions/succeed/exact") != 0 {
			t.Fatalf("watch resolve err %v calls %d requests %+v", err, f.publisher.calls, f.requests)
		}
	})
	t.Run("lookup", func(t *testing.T) {
		f := newLostPredecessor(t, "claude")
		if _, err := f.resolver.lookup(t.Context(), f.session, f.session); f.publisher.calls != 0 || countPath(f.requests, "/v1/sessions/succeed/exact") != 0 {
			t.Fatalf("lookup err %v calls %d requests %+v", err, f.publisher.calls, f.requests)
		}
	})
}

func TestM2eSessionBindPublishesDiscoveredChild(t *testing.T) {
	bindChild := func(w http.ResponseWriter, req *http.Request, _ []byte) {
		switch req.URL.Path {
		case "/v1/bind":
			writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
		case "/v1/sessions/succeed/exact":
			writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
		default:
			t.Errorf("unexpected %s", req.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
	t.Run("matching child", func(t *testing.T) {
		r := eligibleResolver()
		r.Publisher = &countingPublisher{admitted: true}
		r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0), shimSnap(2, m2eChild, m2ePrior)}}
		r.Hub = newScriptHub(t, bindChild)
		b, err := r.bySessionOrReattachHeld(t.Context(), m2eSession, true)
		if err != nil || b.ExecutionID != m2eChild || b.HookSeen || !b.Class.IsHooklessSuccession() || r.gone[m2eChild] || !r.gone[m2ePrior] {
			t.Fatalf("session bind = %+v %v gone %+v", b, err, r.gone)
		}
	})
	t.Run("publication veto", func(t *testing.T) {
		r := eligibleResolver()
		r.Publisher = &countingPublisher{veto: true}
		r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0)}}
		r.Hub = newScriptHub(t, bindChild)
		b, err := r.bySessionOrReattachHeld(t.Context(), m2eSession, true)
		if b != (Bound{}) || !errors.Is(err, errGenerationFloor) || len(r.gone) != 0 {
			t.Fatalf("vetoed session bind = %+v %v gone %+v", b, err, r.gone)
		}
	})
}

func TestM2eDoesNotSucceedExistingRecovery(t *testing.T) {
	t.Run("published shim child", func(t *testing.T) {
		f := newRung2RecoveryFixture(t, sessionproof.OriginShim)
		pub := &countingPublisher{admitted: true}
		f.resolver.Publisher = pub
		b, err := f.resolver.Resolve(t.Context(), "")
		if err != nil || b.ExecutionID != f.current || pub.calls != 0 || countPath(f.requests, "/v1/sessions/succeed/exact") != 0 || len(f.requests) != 3 {
			t.Fatalf("shim child recovery changed: %+v %v calls %d requests %+v", b, err, pub.calls, f.requests)
		}
	})
	t.Run("in-window hook registration", func(t *testing.T) {
		f := newRung2RecoveryFixture(t, sessionproof.OriginHook)
		pub := &countingPublisher{admitted: true}
		f.resolver.Publisher = pub
		b, err := f.resolver.Resolve(t.Context(), "")
		if err != nil || b.ExecutionID != f.current || !b.HookSeen || pub.calls != 0 || countPath(f.requests, "/v1/sessions/succeed/exact") != 0 || len(f.requests) != 2 {
			t.Fatalf("in-window hook recovery changed: %+v %v calls %d requests %+v", b, err, pub.calls, f.requests)
		}
	})
	t.Run("lost shim child stops", func(t *testing.T) {
		f := newRung2RecoveryFixture(t, sessionproof.OriginShim)
		pub := &countingPublisher{admitted: true}
		f.resolver.Publisher = pub
		f.hub.clock.Advance(3 * time.Minute)
		if _, err := f.hub.store.Call(t.Context(), "expire", store.Request{}); err != nil {
			t.Fatal(err)
		}
		b, err := f.resolver.Resolve(t.Context(), "")
		if !IsCode(err, "lost") || b != (Bound{}) || !f.resolver.gone[f.current] || len(f.resolver.gone) != 1 || pub.calls != 0 || countPath(f.requests, "/v1/sessions/succeed/exact") != 0 {
			t.Fatalf("lost shim child continued: %+v %v gone %+v calls %d requests %+v", b, err, f.resolver.gone, pub.calls, f.requests)
		}
	})
}

// TestM2eD9KeepsAHealthyExecution is the loss that D9 proved for (G, P). A hook
// that publishes a healthy (G+1, Q) before the next evidence read must not make
// replay pin Q, send succeed for Q, or mark Q gone.
func TestM2eD9KeepsAHealthyExecution(t *testing.T) {
	const healthy = m2eOther
	var succeeded []string
	r := eligibleResolver()
	r.Publisher = &countingPublisher{admitted: true}
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(2, healthy, 0)}}
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
		switch req.URL.Path {
		case "/v1/sessions", "/v1/sessions/outside":
			writeHubError(t, w, http.StatusConflict, "lost", "expired generations cannot be revived", "")
		case "/v1/sessions/succeed/exact":
			succeeded = append(succeeded, string(body))
			writeHubError(t, w, http.StatusConflict, "lost", "the session mailbox already has an active Execution", `{"reason":"busy"}`)
		default:
			t.Errorf("unexpected %s", req.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	_, attempted, err := r.reattachByMemoryHeld(t.Context(), m2eSession, 2, sessionproof.Snapshot{}, true)
	if !attempted || !IsCode(err, "lost") || len(succeeded) != 0 || r.gone[healthy] || (r.succession != nil && r.succession.priorID == healthy) {
		t.Fatalf("healthy execution was retired: attempted %t err %v gone %+v attempt %+v succeed %v", attempted, err, r.gone, r.succession, succeeded)
	}
	if r.wasLostHeld(healthy) {
		t.Fatal("the next bind would reject the healthy execution")
	}
}

// TestM2ePrunedProofDoesNotDispatch retries a pinned predecessor after its exact
// record was removed and only the generation file remains.
func TestM2ePrunedProofDoesNotDispatch(t *testing.T) {
	r := eligibleResolver()
	r.Publisher = &countingPublisher{admitted: true}
	r.succession = &successionAttempt{session: m2eSession, priorGen: 1, priorID: m2ePrior, maxGenFloor: 1, tried: true}
	pruned := sessionproof.Snapshot{Generation: 1, GenerationState: sessionproof.FileValid, RecordState: sessionproof.FileAbsent}
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{pruned}}
	r.Hub = newScriptHub(t, func(http.ResponseWriter, *http.Request, []byte) {
		t.Error("succeed was sent after the exact proof disappeared")
	})
	bound, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, &lostProof{generation: 1, executionID: m2ePrior}, nil)
	if ok || err != nil || bound != (Bound{}) || r.gone[m2eOther] || r.succession == nil || r.succession.priorID != m2ePrior {
		t.Fatalf("pruned proof = %+v ok %t err %v gone %+v attempt %+v", bound, ok, err, r.gone, r.succession)
	}
}

// TestM2eGenerationOnlyHookDoesNotDispatch pins a predecessor whose exact record
// is gone. An unrelated OriginHook record at the next generation must not send succeed.
func TestM2eGenerationOnlyHookDoesNotDispatch(t *testing.T) {
	r := eligibleResolver()
	pub := &countingPublisher{admitted: true}
	r.Publisher = pub
	r.succession = &successionAttempt{session: m2eSession, priorGen: 1, priorID: m2ePrior, maxGenFloor: 1, tried: true}
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(2, m2eOther, 0)}}
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
		t.Errorf("generation-only hook sent succeed: %s %s", req.URL.Path, body)
		w.WriteHeader(http.StatusInternalServerError)
	})
	foreign := &Bound{ExecutionID: m2eFork, Generation: 2, SessionID: m2eSession, Class: hooklessClass(m2eOther, 1)}
	rememberExpectedChild(r.succession, nil)
	rememberExpectedChild(r.succession, &Bound{Generation: 2, SessionID: m2eSession, Class: hooklessClass(m2ePrior, 1)})
	rememberExpectedChild(r.succession, &Bound{ExecutionID: m2eChild, Generation: 3, SessionID: m2eSession, Class: hooklessClass(m2ePrior, 1)})
	rememberExpectedChild(r.succession, foreign)
	if r.succession.childID != "" || r.succession.childHook {
		t.Fatal("a non-successor was stored as the expected child")
	}
	bound, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, nil, nil)
	if !ok || !errors.Is(err, errGenerationFloor) || bound != (Bound{}) || pub.calls != 0 || r.succession == nil || r.succession.priorID != m2ePrior || r.succession.childID != "" || r.gone[m2ePrior] {
		t.Fatalf("generation-only hook = %+v ok %t err %v calls %d attempt %+v gone %+v", bound, ok, err, pub.calls, r.succession, r.gone)
	}
}

// TestM2eExpectedHookChildStillDispatches retries after the predecessor file is gone
// when the installed OriginHook record is the attempt's expected child.
func TestM2eExpectedHookChildStillDispatches(t *testing.T) {
	r := eligibleResolver()
	pub := &countingPublisher{admitted: true}
	r.Publisher = pub
	r.succession = &successionAttempt{session: m2eSession, priorGen: 1, priorID: m2ePrior, maxGenFloor: 1, tried: true}
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(2, m2eChild, 0)}}
	var saw atomic.Int32
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, _ []byte) {
		if req.URL.Path != "/v1/sessions/succeed/exact" {
			t.Errorf("unexpected %s", req.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		saw.Add(1)
		writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, true)
	})
	expect := Bound{
		ExecutionID: m2eChild, Generation: 2, SessionID: m2eSession, HookSeen: true,
		Class: hubclient.Classification{Kind: hubclient.CandidateOrdinary, HookSeen: true, CreationSource: "hook", CreationProof: "absent", PriorExecutionID: m2ePrior, PriorGeneration: 1},
	}
	bound, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, nil, &expect)
	if err != nil || !ok || bound.ExecutionID != m2eChild || saw.Load() != 1 || pub.calls != 1 || r.succession != nil {
		t.Fatalf("expected hook child = %+v ok %t err %v saw %d calls %d attempt %+v", bound, ok, err, saw.Load(), pub.calls, r.succession)
	}
	attached := &successionAttempt{session: m2eSession, priorGen: 1, priorID: m2ePrior}
	rememberExpectedChild(attached, &Bound{
		ExecutionID: m2eChild, Generation: 2, SessionID: m2eSession, HookSeen: true,
		Class: hubclient.Classification{Kind: hubclient.CandidateShimSuccession, HookSeen: true, PriorExecutionID: m2ePrior, PriorGeneration: 1},
	})
	if attached.childID != m2eChild || !attached.childHook {
		t.Fatalf("hook-seen shim child was not remembered: %+v", attached)
	}
	hookless := &successionAttempt{session: m2eSession, priorGen: 1, priorID: m2ePrior}
	rememberExpectedChild(hookless, &Bound{ExecutionID: m2eChild, Generation: 2, SessionID: m2eSession, Class: hooklessClass(m2ePrior, 1)})
	if hookless.childID != m2eChild || hookless.childHook {
		t.Fatalf("hookless child was not remembered as shim evidence: %+v", hookless)
	}
}

func TestSuccessionObservationsRecordOff(t *testing.T) {
	ctx := context.Background()
	NoteSuccessionOff(ctx)
	if SawSuccessionOff(ctx) {
		t.Fatal("a context without a record reported an OFF observation")
	}
	ctx = WithSuccessionObservations(ctx)
	again := WithSuccessionObservations(ctx)
	if SawSuccessionOff(again) {
		t.Fatal("a new record reported an OFF observation")
	}
	NoteSuccessionOff(again)
	if !SawSuccessionOff(ctx) || !SawSuccessionOff(again) {
		t.Fatal("the OFF observation was not kept for the call")
	}
}

// TestM2ePostRequestOffCarriesTheObservedSetting disables succession inside the
// exact request. The lost error must carry that observation, not the earlier one,
// and the wrapped floor must stay a local veto rather than a hub loss.
func TestM2ePostRequestOffCarriesTheObservedSetting(t *testing.T) {
	var on atomic.Bool
	on.Store(true)
	var saw atomic.Bool
	r := eligibleResolver()
	pub := &countingPublisher{admitted: true}
	r.Publisher = pub
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}}
	r.SuccessionEnabled = func(context.Context) bool { return on.Load() }
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, _ []byte) {
		if req.URL.Path != "/v1/sessions/succeed/exact" {
			t.Errorf("unexpected %s", req.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		on.Store(false)
		saw.Store(true)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	})
	bound, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, &lostProof{generation: 1, executionID: m2ePrior}, nil)
	observed, known := ObservedSuccession(err)
	if !saw.Load() || on.Load() || !ok || bound != (Bound{}) || !errors.Is(err, errGenerationFloor) || observed || !known || pub.calls != 0 || hubLost(err) {
		t.Fatalf("post-request off = %+v ok %t err %v observed %t known %t calls %d hub %t", bound, ok, err, observed, known, pub.calls, hubLost(err))
	}
	if _, known := ObservedSuccession(errGenerationFloor); known {
		t.Fatal("a floor error without a request observation reported one")
	}
	var hubErr *hubclient.Error
	if !errors.As(err, &hubErr) || hubErr.Code != "lost" || err.Error() != errGenerationFloor.Error() {
		t.Fatalf("wrapped floor is not the lost hub error: %v", err)
	}
}

// TestM2eExplicitCodexRootDoesNotSucceedOrAdmitHookless passes a handle into a
// Codex root. The handle must not be discarded in favour of replay or a hookless child.
func TestM2eExplicitCodexRootDoesNotSucceedOrAdmitHookless(t *testing.T) {
	codex := func() *Resolver {
		r := eligibleResolver()
		r.Client = "codex"
		r.Getenv = func(string) string { return "" }
		r.decided.Store(decide(m2eSession, m2eSession))
		return r
	}
	t.Run("bound handle", func(t *testing.T) {
		r := codex()
		pub := &countingPublisher{admitted: true}
		r.Publisher = pub
		r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0)}}
		r.bound = hookExecution(m2ePrior)
		var succeeded atomic.Int32
		r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
			if strings.Contains(req.URL.Path, "succeed") {
				succeeded.Add(1)
				t.Errorf("explicit Codex root sent succeed: %s %s", req.URL.Path, body)
			}
			writeHubError(t, w, http.StatusConflict, "lost", "expired generations cannot be revived", "")
		})
		b, primary, err := r.ResolveCall(t.Context(), m2ePrior, m2eSession, m2eSession)
		if b != (Bound{}) || !primary || !IsCode(err, "lost") || succeeded.Load() != 0 || pub.calls != 0 {
			t.Fatalf("explicit root = %+v primary %t err %v succeed %d calls %d", b, primary, err, succeeded.Load(), pub.calls)
		}
	})
	t.Run("unbound hookless", func(t *testing.T) {
		r := codex()
		pub := &countingPublisher{admitted: true}
		r.Publisher = pub
		r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{shimSnap(2, m2eChild, m2ePrior)}}
		var succeeded atomic.Int32
		r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
			if strings.Contains(req.URL.Path, "succeed") {
				succeeded.Add(1)
				t.Errorf("explicit Codex root sent succeed: %s %s", req.URL.Path, body)
				return
			}
			if req.URL.Path == "/v1/bind" {
				writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
				return
			}
			t.Errorf("unexpected %s", req.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		})
		b, primary, err := r.ResolveCall(t.Context(), m2ePrior, m2eSession, m2eSession)
		if b != (Bound{}) || !primary || !errors.Is(err, errGenerationFloor) || succeeded.Load() != 0 || pub.calls != 0 || r.bound != (Bound{}) {
			t.Fatalf("explicit root admitted a hookless child: %+v primary %t err %v succeed %d calls %d bound %+v", b, primary, err, succeeded.Load(), pub.calls, r.bound)
		}
	})
}

// TestM2eClearedHandleDoesNotAdmitHookless drops a handle that is already gone.
// The bind that follows is still the call that named the handle, so a published
// hookless child stays refused and no succeed is sent.
func TestM2eClearedHandleDoesNotAdmitHookless(t *testing.T) {
	r := eligibleResolver()
	r.gone = map[string]bool{m2ePrior: true}
	pub := &countingPublisher{admitted: true}
	r.Publisher = pub
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{shimSnap(2, m2eChild, m2ePrior)}}
	var succeeded atomic.Int32
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
		if strings.Contains(req.URL.Path, "succeed") {
			succeeded.Add(1)
			t.Errorf("cleared handle sent succeed: %s %s", req.URL.Path, body)
			return
		}
		if req.URL.Path == "/v1/bind" {
			writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
			return
		}
		t.Errorf("unexpected %s", req.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	b, err := r.Resolve(t.Context(), m2ePrior)
	if b != (Bound{}) || !errors.Is(err, errGenerationFloor) || succeeded.Load() != 0 || pub.calls != 0 || r.bound != (Bound{}) {
		t.Fatalf("cleared handle admitted a hookless child: %+v err %v succeed %d calls %d bound %+v", b, err, succeeded.Load(), pub.calls, r.bound)
	}
}

// TestExplicitCodexRootDoesNotReattachPublishedShim is the recovering session
// whose bind is lost. The explicit root still reaches the published shim record
// and must leave it untouched: no heartbeat, no bind of the child, no succeed.
func TestExplicitCodexRootDoesNotReattachPublishedShim(t *testing.T) {
	r := eligibleResolver()
	r.Client = "codex"
	r.Getenv = func(string) string { return "" }
	r.decided.Store(decide(m2eSession, m2eSession))
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{shimSnap(2, m2eChild, m2ePrior)}}
	var paths []string
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
		paths = append(paths, req.URL.Path)
		if strings.Contains(req.URL.Path, "succeed") || strings.HasSuffix(req.URL.Path, "/heartbeat") || req.URL.Path == "/v1/sessions" {
			t.Errorf("explicit Codex root resumed a hookless child: %s %s", req.URL.Path, body)
		}
		writeHubError(t, w, http.StatusConflict, "lost", "the session is recovering", "")
	})
	b, primary, err := r.ResolveCall(t.Context(), m2ePrior, m2eSession, m2eSession)
	if b != (Bound{}) || !primary || !errors.Is(err, errGenerationFloor) || r.bound != (Bound{}) || r.gone[m2eChild] || len(paths) != 1 || paths[0] != "/v1/bind" {
		t.Fatalf("explicit root reattached %+v primary %t err %v bound %+v paths %v", b, primary, err, r.bound, paths)
	}
}

// TestKnownGoneHandleDoesNotReattachPublishedShim is the legacy call whose handle
// was cleared as already gone. The unbound session bind still recalls the published
// shim child, and that recall must not heartbeat or admit it.
func TestKnownGoneHandleDoesNotReattachPublishedShim(t *testing.T) {
	r := eligibleResolver()
	r.gone = map[string]bool{m2ePrior: true}
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{shimSnap(2, m2eChild, m2ePrior)}}
	var paths []string
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
		paths = append(paths, req.URL.Path)
		if strings.Contains(req.URL.Path, "succeed") || strings.HasSuffix(req.URL.Path, "/heartbeat") || req.URL.Path == "/v1/sessions" {
			t.Errorf("known-gone handle resumed a hookless child: %s %s", req.URL.Path, body)
		}
		writeHubError(t, w, http.StatusConflict, "unbound", "no live execution", "")
	})
	b, err := r.Resolve(t.Context(), m2ePrior)
	if b != (Bound{}) || !errors.Is(err, errGenerationFloor) || r.bound != (Bound{}) || r.gone[m2eChild] || !r.gone[m2ePrior] || len(paths) != 1 || paths[0] != "/v1/bind" {
		t.Fatalf("known-gone handle reattached %+v err %v bound %+v paths %v", b, err, r.bound, paths)
	}
}

// TestNativeCallStillAdmitsPublishedShimChild is the empty-handle caller. The same
// published child is heartbeated, bound and admitted.
func TestNativeCallStillAdmitsPublishedShimChild(t *testing.T) {
	r := eligibleResolver()
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{shimSnap(2, m2eChild, m2ePrior)}}
	var paths []string
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, _ []byte) {
		paths = append(paths, req.URL.Path)
		switch {
		case strings.Contains(req.URL.Path, "succeed") || req.URL.Path == "/v1/sessions":
			t.Errorf("native recovery sent %s", req.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		case strings.HasSuffix(req.URL.Path, "/heartbeat"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case req.URL.Path == "/v1/bind" && len(paths) == 1:
			writeHubError(t, w, http.StatusConflict, "unbound", "no live execution", "")
		case req.URL.Path == "/v1/bind":
			writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
		default:
			t.Errorf("unexpected %s", req.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	b, err := r.Resolve(t.Context(), "")
	if err != nil || b.ExecutionID != m2eChild || b.Generation != 2 || b.HookSeen || !b.Class.IsHooklessSuccession() || b.Class.PriorExecutionID != m2ePrior || r.bound.ExecutionID != m2eChild {
		t.Fatalf("native call did not admit the published child: %+v err %v bound %+v paths %v", b, err, r.bound, paths)
	}
	if len(paths) != 3 || paths[0] != "/v1/bind" || !strings.HasSuffix(paths[1], "/heartbeat") || paths[2] != "/v1/bind" {
		t.Fatalf("native recovery paths %v", paths)
	}
}

// TestM2eExplicitRenewalDoesNotSucceed is the renewal a whoami(execution=P) uses
// after P was live. The heartbeat loss must not send succeed.
func TestM2eExplicitRenewalDoesNotSucceed(t *testing.T) {
	r := eligibleResolver()
	r.decided.Store(decide("", ""))
	pub := &countingPublisher{admitted: true}
	r.Publisher = pub
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0)}}
	r.bound = hookExecution(m2ePrior)
	var succeeded atomic.Int32
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
		if strings.Contains(req.URL.Path, "succeed") {
			succeeded.Add(1)
			t.Errorf("explicit renewal sent succeed: %s %s", req.URL.Path, body)
		}
		writeHubError(t, w, http.StatusConflict, "lost", "expired generations cannot be revived", "")
	})
	b, err := r.RenewExplicit(t.Context(), r.bound)
	if b != (Bound{}) || !IsCode(err, "lost") || succeeded.Load() != 0 || pub.calls != 0 {
		t.Fatalf("explicit renewal = %+v err %v succeed %d calls %d", b, err, succeeded.Load(), pub.calls)
	}
}

// TestM2eExplicitHandleDoesNotSucceed refreshes a cached native execution by its
// handle. Heartbeat loss must not send exact succession.
func TestM2eExplicitHandleDoesNotSucceed(t *testing.T) {
	r := eligibleResolver()
	pub := &countingPublisher{admitted: true}
	r.Publisher = pub
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(1, m2ePrior, 0)}}
	r.bound = hookExecution(m2ePrior)
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
		if strings.Contains(req.URL.Path, "succeed") {
			t.Errorf("explicit handle sent succeed: %s %s", req.URL.Path, body)
		}
		if req.URL.Path == "/v1/bind" || strings.HasSuffix(req.URL.Path, "/heartbeat") {
			writeHubError(t, w, http.StatusConflict, "lost", "expired generations cannot be revived", "")
			return
		}
		t.Errorf("unexpected %s", req.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	if _, err := r.Resolve(t.Context(), m2ePrior); !IsCode(err, "lost") || pub.calls != 0 || !r.gone[m2ePrior] || r.gone[m2eChild] {
		t.Fatalf("explicit refresh = %v calls %d gone %+v", err, pub.calls, r.gone)
	}
}

// TestM2eRootAndLookupDoNotRace runs a Codex root bind and a foreign lookup
// together. The lookup must not send succeed, and the race detector must stay
// quiet: replay permission is an argument, not a shared flag.
func TestM2eRootAndLookupDoNotRace(t *testing.T) {
	rootEntered := make(chan struct{})
	lookupDone := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var paths []string
	// Pin the evidence clock the way M2d builds a test session store, so the
	// shared lock budget does not depend on the two calls overlapping in wall time.
	sessions := pinnedEvidenceSessions(t, filepath.Join(t.TempDir(), "hub.token"))
	r := eligibleResolver()
	r.Client = "codex"
	r.decided.Store(&callMode{mode: root, session: m2eSession, thread: m2eSession})
	r.Publisher = &countingPublisher{admitted: true}
	r.Evidence = sessions
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
		mu.Lock()
		paths = append(paths, req.URL.Path)
		mu.Unlock()
		if strings.Contains(string(body), `"session_id":"foreign"`) {
			writeShimChild(t, w, m2eChild, "foreign", m2ePrior, 2, false)
			return
		}
		if req.URL.Path == "/v1/bind" {
			once.Do(func() { close(rootEntered) })
			<-lookupDone
			_, _ = io.WriteString(w, `{"execution_id":"`+m2ePrior+`","generation":1,"session_id":"`+m2eSession+`","hook_seen":true}`)
			return
		}
		t.Errorf("unexpected %s %s", req.URL.Path, body)
		w.WriteHeader(http.StatusInternalServerError)
	})
	var lookupErr error
	go func() {
		<-rootEntered
		_, lookupErr = r.lookup(context.Background(), "foreign", m2eSession)
		close(lookupDone)
	}()
	bound, primary, err := r.ResolveCall(context.Background(), "", m2eSession, m2eSession)
	if err != nil || !primary || bound.ExecutionID != m2ePrior {
		t.Fatalf("root = %+v primary %t err %v", bound, primary, err)
	}
	if lookupErr != nil && !IsCode(lookupErr, "lost") && !IsCode(lookupErr, "unbound") {
		t.Fatalf("lookup = %v", lookupErr)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, path := range paths {
		if strings.Contains(path, "succeed") {
			t.Fatalf("lookup or root sent succeed: %v", paths)
		}
	}
}

func TestSuccessionTupleMatches(t *testing.T) {
	ancestor := proc.Ancestor{PID: 7, StartMS: 9, Name: "codex"}
	same := hubclient.SucceedRequest{ClientPID: 7, ClientPIDStartMS: 9}
	if !successionTupleMatches(same, "claude", ancestor) || !successionTupleMatches(same, "codex", ancestor) {
		t.Fatal("a positive tuple that still matches was rejected")
	}
	if successionTupleMatches(hubclient.SucceedRequest{ClientPID: 8, ClientPIDStartMS: 9}, "codex", ancestor) ||
		successionTupleMatches(hubclient.SucceedRequest{ClientPID: 7, ClientPIDStartMS: 1}, "codex", ancestor) ||
		successionTupleMatches(hubclient.SucceedRequest{ClientPID: 7, ClientPIDStartMS: 9, SingleSession: true}, "codex", ancestor) {
		t.Fatal("a changed tuple was accepted")
	}
	if !successionTupleMatches(hubclient.SucceedRequest{}, "claude", proc.Ancestor{}) {
		t.Fatal("an absent tuple did not match an empty request")
	}
	if successionTupleMatches(hubclient.SucceedRequest{ClientPID: 1}, "claude", proc.Ancestor{}) ||
		successionTupleMatches(hubclient.SucceedRequest{ClientPIDStartMS: 1}, "claude", proc.Ancestor{}) ||
		successionTupleMatches(hubclient.SucceedRequest{SingleSession: true}, "claude", proc.Ancestor{}) {
		t.Fatal("a stale tuple matched an ancestor that supplies none")
	}
}

func TestM2eVetoKeepsObservedFloors(t *testing.T) {
	r := eligibleResolver()
	pub := &countingPublisher{veto: true, returnGen: 2}
	r.Publisher = pub
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}}
	var hubCalls int
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, _ []byte) {
		hubCalls++
		if req.URL.Path != "/v1/sessions/succeed/exact" {
			t.Errorf("path %s", req.URL.Path)
		}
		writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
	})
	confirmed := &lostProof{generation: 1, executionID: m2ePrior}
	if _, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, confirmed, nil); !ok || !errors.Is(err, errGenerationFloor) || pub.calls != 1 || r.succession == nil || r.succession.maxGenFloor != 2 || r.succession.priorID != m2ePrior {
		t.Fatalf("veto = ok %t err %v calls %d attempt %+v", ok, err, pub.calls, r.succession)
	}
	// The generation file that forced the veto is gone. The floor observed under
	// the lock still has to stop the same attempt from publishing.
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}}
	if _, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, confirmed, nil); !ok || !errors.Is(err, errGenerationFloor) || pub.calls != 1 || hubCalls != 1 {
		t.Fatalf("pruned retry = ok %t err %v publisher %d hub %d attempt %+v", ok, err, pub.calls, hubCalls, r.succession)
	}

	ended := eligibleResolver()
	endedPub := &countingPublisher{veto: true, returnEnded: 1}
	ended.Publisher = endedPub
	ended.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}}
	ended.Hub = newScriptHub(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
	})
	if _, ok, err := ended.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, confirmed, nil); !ok || !errors.Is(err, errGenerationFloor) || ended.succession == nil || ended.succession.maxEndedFloor != 1 {
		t.Fatalf("ended floor = ok %t err %v attempt %+v", ok, err, ended.succession)
	}
}

func TestM2eProcessTupleIsRecheckedBeforePublication(t *testing.T) {
	r := eligibleResolver()
	pub := &countingPublisher{admitted: true}
	r.Publisher = pub
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), shimSnap(2, m2eChild, m2ePrior)}}
	var reads int
	r.Ancestor = func() (proc.Ancestor, error) {
		reads++
		if reads == 1 {
			return proc.Ancestor{PID: 7, StartMS: 9, Name: "claude"}, nil
		}
		return proc.Ancestor{PID: 8, StartMS: 9, Name: "claude"}, nil
	}
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, _ *http.Request, body []byte) {
		if !strings.Contains(string(body), `"client_pid":7`) {
			t.Errorf("request dropped the tuple: %s", body)
		}
		writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
	})
	if _, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, nil, nil); !ok || !errors.Is(err, errGenerationFloor) || pub.calls != 0 || r.gone[m2ePrior] || r.succession == nil {
		t.Fatalf("changed tuple = ok %t err %v calls %d gone %+v attempt %+v", ok, err, pub.calls, r.gone, r.succession)
	}
	r = eligibleResolver()
	pub = &countingPublisher{admitted: true}
	r.Publisher = pub
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0)}}
	reads = 0
	r.Ancestor = func() (proc.Ancestor, error) {
		reads++
		pid := 7
		if reads > 1 {
			pid = 8
		}
		return proc.Ancestor{PID: pid, StartMS: 9, Name: "claude"}, nil
	}
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
	})
	if _, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, &lostProof{generation: 1, executionID: m2ePrior}, nil); !ok || !errors.Is(err, errGenerationFloor) || pub.calls != 0 || !r.gone[m2ePrior] || r.gone[m2eChild] {
		t.Fatalf("proven tuple change = ok %t err %v calls %d gone %+v", ok, err, pub.calls, r.gone)
	}
}

func TestM2eHookSeenLineageAdmitsAsHookWinner(t *testing.T) {
	r := eligibleResolver()
	pub := &countingPublisher{admitted: true}
	r.Publisher = pub
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{hookSnap(1, m2ePrior, 0), hookSnap(2, m2eChild, 0)}}
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		_, _ = io.WriteString(w, `{"execution_id":"`+m2eChild+`","generation":2,"session_id":"`+m2eSession+`","capabilities":["shell_scope","file_claims","succession_proof"],"prior_execution_id":"`+m2ePrior+`","creation_source":"shim","creation_proof":"shim_succession","hook_seen":true}`)
	})
	bound, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, &lostProof{generation: 1, executionID: m2ePrior}, nil)
	if err != nil || !ok || !bound.HookSeen || !pub.lastHook || pub.calls != 1 || r.succession != nil || !r.gone[m2ePrior] {
		t.Fatalf("hook-seen shim lineage = %+v ok %t err %v hook %t calls %d attempt %+v gone %+v", bound, ok, err, pub.lastHook, pub.calls, r.succession, r.gone)
	}
}

func TestM2eCompletedAttemptDoesNotReplayThePredecessor(t *testing.T) {
	r := eligibleResolver()
	pub := &countingPublisher{admitted: true}
	r.Publisher = pub
	r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{
		hookSnap(1, m2ePrior, 0), shimSnap(2, m2eChild, m2ePrior),
		hookSnap(2, m2eChild, 0), shimSnap(3, m2eFork, m2eChild),
	}}
	var priors []string
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, _ *http.Request, body []byte) {
		var req hubclient.SucceedRequest
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
		priors = append(priors, req.PriorExecutionID)
		next, gen := m2eChild, 2
		if req.PriorExecutionID == m2eChild {
			next, gen = m2eFork, 3
		}
		writeShimChild(t, w, next, m2eSession, req.PriorExecutionID, gen, false)
	})
	if _, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, &lostProof{generation: 1, executionID: m2ePrior}, nil); err != nil || !ok || r.succession != nil {
		t.Fatalf("first admission left the attempt pinned: ok %t err %v %+v", ok, err, r.succession)
	}
	// No new loss proof: the fresh hook record is the predecessor. A completed
	// attempt for the original execution must not send succeed for it again.
	bound, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, nil, nil)
	if err != nil || !ok || bound.ExecutionID != m2eFork || len(priors) != 2 || priors[0] != m2ePrior || priors[1] != m2eChild {
		t.Fatalf("second admission = %+v ok %t err %v priors %v", bound, ok, err, priors)
	}
}

// newCASResolver is a shim whose evidence store is the production sessions CAS.
// The budget clock is pinned the way M2d builds a test store, so an uncontended
// read does not spend the 50ms hold.
func newCASResolver(t *testing.T) (*Resolver, *hook.Sessions, string) {
	t.Helper()
	sessions := pinnedEvidenceSessions(t, filepath.Join(t.TempDir(), "hub.token"))
	sessions.SetPublicationGuards(func(context.Context) bool { return true }, func() bool { return true })
	snap, err := sessions.InspectEvidence("claude", m2eSession, time.Time{}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sessionproof.EncodeRecord(sessionproof.Record{
		Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 1, ExecutionID: m2ePrior,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap.BasePath, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap.BasePath+".execution", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	r := eligibleResolver()
	r.Evidence = sessions
	return r, sessions, snap.BasePath
}

func exactCASHub(t *testing.T, calls *atomic.Int32, during func()) *hubclient.Client {
	t.Helper()
	return newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
		if req.URL.Path != "/v1/sessions/succeed/exact" {
			t.Errorf("path %s body %s", req.URL.Path, body)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if calls != nil {
			calls.Add(1)
		}
		if during != nil {
			during()
		}
		writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
	})
}

// TestM2ePrunedProofVetoesTheRealCAS removes the exact record while succeed is
// in flight. The real CAS must veto, leave the file absent, and a later replay
// must not send succeed for the generation file alone.
func TestM2ePrunedProofVetoesTheRealCAS(t *testing.T) {
	r, _, proof := newCASResolver(t)
	var calls atomic.Int32
	r.Hub = exactCASHub(t, &calls, func() {
		if err := os.Remove(proof + ".execution"); err != nil {
			t.Errorf("prune: %v", err)
		}
	})
	confirmed := &lostProof{generation: 1, executionID: m2ePrior}
	if _, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, confirmed, nil); !ok || !errors.Is(err, errGenerationFloor) || calls.Load() != 1 || r.succession == nil || r.succession.priorID != m2ePrior || !r.gone[m2ePrior] || r.gone[m2eChild] {
		t.Fatalf("prune veto = ok %t err %v calls %d attempt %+v gone %+v", ok, err, calls.Load(), r.succession, r.gone)
	}
	if _, err := os.Stat(proof + ".execution"); !os.IsNotExist(err) {
		t.Fatalf("CAS recreated the pruned record: %v", err)
	}
	hash, err := os.ReadFile(proof)
	if err != nil || string(hash) != "1\n" {
		t.Fatalf("generation file = %q %v", hash, err)
	}
	if _, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, confirmed, nil); ok || err != nil || calls.Load() != 1 || r.succession == nil || r.succession.priorID != m2ePrior {
		t.Fatalf("pruned retry = ok %t err %v calls %d attempt %+v", ok, err, calls.Load(), r.succession)
	}
}

// TestM2eLateFloorSurvivesTheRealCAS raises the generation file during succeed.
// The veto must keep that floor, so restoring the old file cannot publish.
func TestM2eLateFloorSurvivesTheRealCAS(t *testing.T) {
	r, _, proof := newCASResolver(t)
	var calls atomic.Int32
	r.Hub = exactCASHub(t, &calls, func() {
		if err := os.WriteFile(proof, []byte("2\n"), 0o600); err != nil {
			t.Errorf("raise floor: %v", err)
		}
	})
	confirmed := &lostProof{generation: 1, executionID: m2ePrior}
	if _, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, confirmed, nil); !ok || !errors.Is(err, errGenerationFloor) || calls.Load() != 1 || r.succession == nil || r.succession.maxGenFloor != 2 {
		t.Fatalf("late floor = ok %t err %v calls %d attempt %+v", ok, err, calls.Load(), r.succession)
	}
	before, err := os.ReadFile(proof + ".execution")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(proof, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, confirmed, nil); !ok || !errors.Is(err, errGenerationFloor) || calls.Load() != 1 {
		t.Fatalf("restored file republished = ok %t err %v calls %d", ok, err, calls.Load())
	}
	after, err := os.ReadFile(proof + ".execution")
	if err != nil || string(after) != string(before) {
		t.Fatalf("predecessor record changed\nbefore %s\nafter %s\nerr %v", before, after, err)
	}
}

// TestM2eCompetingHookWinsTheRealCAS writes another hook's generation during
// succeed. The CAS must leave that record byte for byte.
func TestM2eCompetingHookWinsTheRealCAS(t *testing.T) {
	r, _, proof := newCASResolver(t)
	want, err := sessionproof.EncodeRecord(sessionproof.Record{
		Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: m2eOther,
	})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	r.Hub = exactCASHub(t, &calls, func() {
		if err := os.WriteFile(proof+".execution", want, 0o600); err != nil {
			t.Errorf("hook record: %v", err)
		}
		if err := os.WriteFile(proof, []byte("2\n"), 0o600); err != nil {
			t.Errorf("hook generation: %v", err)
		}
	})
	confirmed := &lostProof{generation: 1, executionID: m2ePrior}
	if _, ok, err := r.replaySuccession(t.Context(), m2eSession, sessionproof.Snapshot{}, confirmed, nil); !ok || !errors.Is(err, errGenerationFloor) || calls.Load() != 1 || r.succession == nil || r.succession.priorID != m2ePrior {
		t.Fatalf("competing hook = ok %t err %v calls %d attempt %+v", ok, err, calls.Load(), r.succession)
	}
	got, err := os.ReadFile(proof + ".execution")
	if err != nil || string(got) != string(want) {
		t.Fatalf("hook record = %s, want %s, err %v", got, want, err)
	}
	hash, err := os.ReadFile(proof)
	if err != nil || string(hash) != "2\n" {
		t.Fatalf("generation file = %q %v", hash, err)
	}
}

// TestM2eRootAndLookupContendForTheRealCAS runs a Codex root admission and a
// foreign lookup together. The lookup's evidence read waits on the sessions
// lock the root holds inside the real CAS, and the lookup sends no succeed.
func TestM2eRootAndLookupContendForTheRealCAS(t *testing.T) {
	// The publication guard runs under the sessions lock, and its context is only
	// the time left in that hold. The first clock sample after the pre-lock guard
	// is that deadline. Later samples move an hour earlier so the guard can wait
	// for the lookup without the hold's own deadline expiring.
	base := time.Now()
	var arm, jumped atomic.Bool
	clock := func() time.Time {
		if jumped.Load() {
			return base.Add(-time.Hour)
		}
		if arm.Load() {
			jumped.Store(true)
			return base
		}
		return base
	}
	sessions := hook.NewTestSessions(filepath.Join(t.TempDir(), "hub.token"), clock, func(time.Duration) <-chan time.Time { return nil })
	if err := sessions.Protect(); err != nil {
		t.Fatal(err)
	}
	snap, err := sessions.InspectEvidence("codex", m2eSession, time.Time{}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sessionproof.EncodeRecord(sessionproof.Record{
		Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 1, ExecutionID: m2ePrior,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap.BasePath, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap.BasePath+".execution", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	holding := make(chan struct{})
	paused := make(chan struct{})
	var guardCalls atomic.Int32
	var pauseOnce sync.Once
	sessions.SetPublicationGuards(func(context.Context) bool {
		if guardCalls.Add(1) == 1 {
			arm.Store(true)
			return true
		}
		close(holding)
		select {
		case <-paused:
		case <-time.After(hangLimit):
			t.Errorf("lookup did not wait on the sessions lock")
		}
		return true
	}, func() bool { return true })
	sessions.SetLockPause(func(d time.Duration) {
		pauseOnce.Do(func() { close(paused) })
		time.Sleep(d)
	})
	r := eligibleResolver()
	r.Client = "codex"
	r.Getenv = func(string) string { return "" }
	r.decided.Store(&callMode{mode: root, session: m2eSession, thread: m2eSession})
	r.Evidence = sessions
	var mu sync.Mutex
	var paths []string
	r.Hub = newScriptHub(t, func(w http.ResponseWriter, req *http.Request, body []byte) {
		mu.Lock()
		paths = append(paths, req.URL.Path)
		mu.Unlock()
		if strings.Contains(string(body), `"session_id":"foreign"`) {
			writeHubError(t, w, http.StatusConflict, "unbound", "no execution", "")
			return
		}
		switch req.URL.Path {
		case "/v1/bind", "/v1/sessions":
			writeHubError(t, w, http.StatusConflict, "lost", "expired generations cannot be revived", "")
		case "/v1/sessions/succeed/exact":
			writeShimChild(t, w, m2eChild, m2eSession, m2ePrior, 2, false)
		default:
			t.Errorf("unexpected %s %s", req.URL.Path, body)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	type rootResult struct {
		bound   Bound
		primary bool
		err     error
	}
	rootDone := make(chan rootResult, 1)
	go func() {
		bound, primary, err := r.ResolveCall(context.Background(), "", m2eSession, m2eSession)
		rootDone <- rootResult{bound, primary, err}
	}()
	select {
	case <-holding:
	case <-time.After(hangLimit):
		t.Fatal("root did not reach the publication hold")
	}
	lookupDone := make(chan error, 1)
	go func() {
		_, err := r.lookup(context.Background(), "foreign", m2eSession)
		lookupDone <- err
	}()
	var root rootResult
	select {
	case root = <-rootDone:
	case <-time.After(hangLimit):
		t.Fatal("root did not finish")
	}
	var lookupErr error
	select {
	case lookupErr = <-lookupDone:
	case <-time.After(hangLimit):
		t.Fatal("lookup did not finish")
	}
	if root.err != nil || !root.primary || root.bound.ExecutionID != m2eChild || root.bound.Generation != 2 || r.succession != nil || !r.gone[m2ePrior] {
		t.Fatalf("root = %+v primary %t err %v attempt %+v gone %+v", root.bound, root.primary, root.err, r.succession, r.gone)
	}
	if !IsCode(lookupErr, "unbound") {
		t.Fatalf("lookup = %v", lookupErr)
	}
	mu.Lock()
	defer mu.Unlock()
	exact := 0
	for _, path := range paths {
		if path == "/v1/sessions/succeed" || strings.Contains(path, "/v1/sessions/outside") {
			t.Fatalf("succession used a registration fallback: %v", paths)
		}
		if strings.Contains(path, "/v1/sessions/succeed/exact") {
			exact++
		}
	}
	if exact != 1 {
		t.Fatalf("exact calls = %d, traffic %v", exact, paths)
	}
	published, err := os.ReadFile(snap.BasePath + ".execution")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := sessionproof.DecodeRecord(published)
	if err != nil || rec.Origin != sessionproof.OriginShim || rec.ExecutionID != m2eChild || rec.PriorExecutionID != m2ePrior || rec.Generation != 2 {
		t.Fatalf("published record = %+v %v", rec, err)
	}
}
