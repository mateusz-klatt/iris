package binding

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// successionAttempt pins one predecessor for every replay in this process.
// The pair never changes. Floors only rise, including after a later prune.
type successionAttempt struct {
	session       string
	priorGen      int
	priorID       string
	priorShimID   string
	maxGenFloor   int
	maxEndedFloor int
	tried         bool
	retry         bool
	refusal       error
	// childID is the G+1 execution this attempt already expects. childHook says
	// that execution's installed record is an OriginHook record rather than OriginShim.
	childID   string
	childHook bool
}

// lostProof is the execution a heartbeat or a D9 recovery already proved lost.
// Retirement and a new attempt may name this pair and no other execution.
type lostProof struct {
	generation  int
	executionID string
}

func (p *lostProof) matches(attempt *successionAttempt) bool {
	return p != nil && attempt != nil && p.generation == attempt.priorGen && p.executionID == attempt.priorID && p.executionID != ""
}

// ShimPublisher installs the exact record and generation file for one admitted
// successor. The resolver admits only what the publisher accepts. A nil publisher
// leaves the M2d recovery path unchanged, so a build without the shim CAS never
// calls POST /v1/sessions/succeed/exact.
type ShimPublisher interface {
	AdvanceShimEvidence(ctx context.Context, client, session string, prior sessionproof.Record, child sessionproof.Pair, genFloor, endedFloor, ancestorGeneration int, hookWinner bool) (admitted, veto, observed bool, generationFloor, endedFloorOut int, err error)
}

func (r *Resolver) shimPublisher() ShimPublisher {
	if r.Publisher != nil {
		return r.Publisher
	}
	if r.Evidence == nil {
		return nil
	}
	publisher, _ := r.Evidence.(ShimPublisher)
	return publisher
}

// successionEligible is the Rung 2 shim for its own session and a Codex id-mode
// root for its own session. Watch, wake, overrides, sub-agents and other sessions
// never reach succeed.
func (r *Resolver) successionEligible(ctx context.Context, session string) bool {
	if session == "" || !r.successionEnabled(ctx) || r.HeartbeatSource == "watch" || r.wakeSession != "" {
		return false
	}
	if r.ParentAlive == nil || !r.ParentAlive() {
		return false
	}
	if r.Getenv != nil {
		if ex := r.Getenv("IRIS_EXECUTION"); ex != "" && !r.wasLostHeld(ex) {
			return false
		}
	}
	if r.Client == "codex" {
		decided := r.decided.Load()
		return decided != nil && decided.mode == root && decided.session == session
	}
	return session == r.envSession()
}

// successionTuple carries a process identity whenever the ancestor supplies a
// positive tuple for a process-eligible client. Codex id-mode with no ancestor
// tuple keeps (0, 0). A positive Codex tuple is sent even when the process is
// not a single-session launcher: the hook already stored that tuple, and the
// hub checks it only when the request carries it. single is retained so callers
// record SingleSession from the same measurement.
func successionTuple(client string, ancestor proc.Ancestor, single bool) (pid, start int64, ok bool) {
	if ancestor.PID <= 0 || ancestor.StartMS <= 0 {
		return 0, 0, false
	}
	switch client {
	case "claude", "copilot", "grok", "codex":
		return int64(ancestor.PID), ancestor.StartMS, true
	default:
		return 0, 0, false
	}
}

// successionTupleMatches reports whether req still carries the tuple ancestor
// would supply now. Publication is refused when the process identity changed
// after the request was sent.
func successionTupleMatches(req hubclient.SucceedRequest, client string, ancestor proc.Ancestor) bool {
	single := proc.SingleSession(ancestor, client)
	pid, start, ok := successionTuple(client, ancestor, single)
	if req.PriorShimPredecessorID != "" && (!ok || !sameClientProcess(ancestor, client)) {
		return false
	}
	if !ok {
		return req.ClientPID == 0 && req.ClientPIDStartMS == 0 && !req.SingleSession
	}
	return req.ClientPID == pid && req.ClientPIDStartMS == start && req.SingleSession == single
}

func (r *Resolver) prepareSuccession(ctx context.Context, session string, snap sessionproof.Snapshot, confirmed *lostProof) (*successionAttempt, error) {
	if !r.successionEligible(ctx, session) {
		return nil, nil
	}
	if snap.AnyDamaged() {
		return r.succession, errMalformedGeneration
	}
	ended := snap.Ended
	floor := max(snap.GenerationFloor(), r.processGenerationHeld(session))
	attempt := r.succession
	if attempt != nil && (attempt.session != session || confirmed != nil && !confirmed.matches(attempt)) {
		attempt = nil
	}
	if attempt == nil {
		record := snap.Record
		// A confirmed loss may pin only that Execution's own record.
		if snap.RecordState != sessionproof.FileValid || record.Validate() != nil ||
			confirmed != nil && (confirmed.executionID != record.ExecutionID || confirmed.generation != record.Generation) {
			return nil, nil
		}
		attempt = &successionAttempt{
			session:       session,
			priorGen:      record.Generation,
			priorID:       record.ExecutionID,
			priorShimID:   record.PriorExecutionID,
			maxGenFloor:   floor,
			maxEndedFloor: ended,
		}
		r.succession = attempt
	} else {
		if floor > attempt.maxGenFloor {
			attempt.maxGenFloor = floor
		}
		if ended > attempt.maxEndedFloor {
			attempt.maxEndedFloor = ended
		}
	}
	// A positive predecessor makes ended < G the stricter of the two publication bounds.
	// ended < G+1 is then already true, so one comparison keeps both.
	if attempt.maxEndedFloor >= attempt.priorGen {
		return attempt, errGenerationFloor
	}
	if attempt.maxGenFloor > attempt.priorGen && !publishedSuccessor(snap, attempt) {
		return attempt, errGenerationFloor
	}
	return attempt, nil
}

func (a *successionAttempt) priorRecord() sessionproof.Record {
	record := sessionproof.Record{
		Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
		Generation: a.priorGen, ExecutionID: a.priorID,
	}
	if a.priorShimID != "" {
		record.Origin = sessionproof.OriginShim
		record.PriorGeneration = a.priorGen - 1
		record.PriorExecutionID = a.priorShimID
	}
	return record
}

// dispatchReady is the check before every succeed request. The fresh snapshot
// must still show the pinned pair, or a successor already installed for it.
// A pruned exact record with only the predecessor's generation file left does
// not send another succeed.
func dispatchReady(snap sessionproof.Snapshot, attempt *successionAttempt) bool {
	if snap.RecordState == sessionproof.FileValid && snap.Record == attempt.priorRecord() {
		return true
	}
	return publishedSuccessor(snap, attempt)
}

func publishedSuccessor(snap sessionproof.Snapshot, attempt *successionAttempt) bool {
	if snap.RecordState != sessionproof.FileValid || snap.Record.Generation != attempt.priorGen+1 {
		return false
	}
	record := snap.Record
	switch record.Origin {
	case sessionproof.OriginShim:
		if record.PriorGeneration != attempt.priorGen || record.PriorExecutionID != attempt.priorID {
			return false
		}
		// An attempt that already named its child must not accept a fork of that predecessor.
		return attempt.childID == "" || record.ExecutionID == attempt.childID
	case sessionproof.OriginHook:
		// Generation alone is not a successor. The record has to be the expected hook child.
		return attempt.childHook && attempt.childID != "" && record.ExecutionID == attempt.childID &&
			record.PriorGeneration == 0 && record.PriorExecutionID == ""
	default:
		return false
	}
}

// rememberExpectedChild keeps the child a bind already discovered, so a retry
// can recognise that child's installed record after the predecessor file is gone.
func rememberExpectedChild(attempt *successionAttempt, expect *Bound) {
	if expect == nil || expect.ExecutionID == "" || expect.Generation != attempt.priorGen+1 {
		return
	}
	names := expect.Class.PriorExecutionID == attempt.priorID && expect.Class.PriorGeneration == attempt.priorGen
	hookWinner := expect.Class.HookCreatedFrom(attempt.priorID, attempt.priorGen) ||
		(expect.HookSeen && expect.Class.Kind == hubclient.CandidateShimSuccession && names)
	if hookWinner || (expect.Class.IsHooklessSuccession() && names) {
		attempt.childID = expect.ExecutionID
		attempt.childHook = hookWinner
	}
}

func successorOf(snap sessionproof.Snapshot, discovered Bound) bool {
	record := snap.Record
	if snap.RecordState != sessionproof.FileValid || record.Validate() != nil {
		return false
	}
	if discovered.Generation != record.Generation+1 || discovered.SessionID == "" {
		return false
	}
	if discovered.Class.IsHooklessSuccession() &&
		discovered.Class.PriorExecutionID == record.ExecutionID &&
		discovered.Class.PriorGeneration == record.Generation {
		return true
	}
	return discovered.Class.HookCreatedFrom(record.ExecutionID, record.Generation)
}

func (r *Resolver) successionRequest(attempt *successionAttempt) hubclient.SucceedRequest {
	req := hubclient.SucceedRequest{
		Client:                 r.Client,
		Host:                   r.Host,
		SessionID:              attempt.session,
		Source:                 "shim",
		PriorGeneration:        attempt.priorGen,
		PriorExecutionID:       attempt.priorID,
		PriorShimPredecessorID: attempt.priorShimID,
		EndedThrough:           attempt.maxEndedFloor,
		OmitSessionLists:       true,
	}
	ancestor := r.ancestor()
	if req.PriorShimPredecessorID != "" && !sameClientProcess(ancestor, r.Client) {
		return req
	}
	single := proc.SingleSession(ancestor, r.Client)
	pid, start, ok := successionTuple(r.Client, ancestor, single)
	if ok {
		req.ClientPID = pid
		req.ClientPIDStartMS = start
		req.SingleSession = single
	}
	return req
}

// hintFloorUsable reports whether a previously observed snapshot can raise a generation
// floor. A damaged generation file or exact record is not a floor.
func hintFloorUsable(hint sessionproof.Snapshot) bool {
	return hint.GenerationState != sessionproof.FileDamaged && hint.RecordState != sessionproof.FileDamaged
}

// replaySuccession sends one POST /v1/sessions/succeed/exact for the pinned
// predecessor. It never calls /v1/sessions/succeed and never registers generation 0.
// confirmed is a heartbeat or D9 loss of one exact execution. A generic refusal
// retires that execution only. expect, when set, is the child a bind already
// discovered: a different reply is rejected before any publication or resolver
// update. Succession that is off returns before any exact-record read.
func (r *Resolver) replaySuccession(ctx context.Context, session string, hint sessionproof.Snapshot, confirmed *lostProof, expect *Bound) (Bound, bool, error) {
	if r.shimPublisher() == nil || r.Hub == nil || !r.successionEnabled(ctx) {
		return Bound{}, false, nil
	}
	snap, err := r.inspectEvidence(ctx, session, true)
	if err != nil {
		r.retireConfirmed(session, confirmed)
		return Bound{}, true, err
	}
	if hint.Ended > snap.Ended && hint.EndedState == sessionproof.FileValid {
		snap.Ended = hint.Ended
		snap.EndedState = sessionproof.FileValid
	}
	if hint.GenerationFloor() > snap.GenerationFloor() && hintFloorUsable(hint) {
		snap.Generation = hint.GenerationFloor()
		snap.GenerationState = sessionproof.FileValid
	}
	// The floor check has to see a child this caller already discovered.
	if r.succession != nil && r.succession.session == session {
		rememberExpectedChild(r.succession, expect)
	}
	attempt, err := r.prepareSuccession(ctx, session, snap, confirmed)
	if err != nil {
		if confirmed.matches(attempt) {
			r.notePredecessorLost(attempt)
		} else {
			r.retireConfirmed(session, confirmed)
		}
		return Bound{}, true, err
	}
	if attempt == nil {
		return Bound{}, false, nil
	}
	if !r.successionEligible(ctx, session) {
		if confirmed.matches(attempt) {
			r.notePredecessorLost(attempt)
		}
		return Bound{}, true, errGenerationFloor
	}
	if attempt.refusal != nil {
		return Bound{}, true, attempt.refusal
	}
	if !dispatchReady(snap, attempt) {
		return Bound{}, false, nil
	}
	req := r.successionRequest(attempt)
	if req.PriorShimPredecessorID != "" && (req.ClientPID == 0 || req.ClientPIDStartMS == 0) {
		return Bound{}, true, errGenerationFloor
	}
	attempt.tried = true
	resp, err := r.Hub.Succeed(ctx, req)
	if err != nil {
		retry := uncertainSuccession(err)
		err = r.successionRefusal(err, attempt, confirmed)
		if r.canRetrySuccession(attempt) {
			attempt.retry = retry
		}
		if attempt.priorShimID != "" && !retry {
			attempt.refusal = err
		}
		return Bound{}, true, err
	}
	attempt.retry = false
	if !r.successionEligible(ctx, session) {
		if confirmed.matches(attempt) {
			r.notePredecessorLost(attempt)
		}
		// A local floor veto. Wrapping it must not make recovery treat the floor
		// as a hub loss. The ON bit here is not the reply: MCP re-reads the
		// setting and every OFF observation the call recorded.
		return Bound{}, true, observeSuccession(errGenerationFloor, r.successionEnabled(ctx))
	}
	bound, hookWinner, err := classifyExactReply(attempt, resp)
	if err != nil {
		if confirmed.matches(attempt) {
			r.notePredecessorLost(attempt)
		}
		return Bound{}, true, err
	}
	// The bind-discovered pair is compared before publication or any resolver
	// update. A forked reply must not retire the predecessor or advance last.
	if expect != nil && (bound.ExecutionID != expect.ExecutionID || bound.Generation != expect.Generation) {
		return Bound{}, true, errInvalidCandidate
	}
	// The tuple is checked again after HTTP. A process that changed while the
	// request was in flight must not publish the child it no longer names.
	if !successionTupleMatches(req, r.Client, r.ancestor()) {
		if confirmed.matches(attempt) {
			r.notePredecessorLost(attempt)
		}
		return Bound{}, true, errGenerationFloor
	}
	// A failed publication still has to recognise this child on the next dispatch.
	attempt.childID = bound.ExecutionID
	attempt.childHook = hookWinner
	ancestorGeneration := attempt.priorGen
	if attempt.priorShimID != "" {
		ancestorGeneration = resp.HookAncestorGeneration
		if ancestorGeneration <= attempt.maxEndedFloor || ancestorGeneration >= attempt.priorGen {
			return Bound{}, true, errInvalidCandidate
		}
	}
	if err := r.admitSuccessionReply(ctx, attempt, bound, hookWinner, snap, ancestorGeneration); err != nil {
		if confirmed.matches(attempt) {
			r.notePredecessorLost(attempt)
		}
		return Bound{}, true, err
	}
	r.keepHeld(bound)
	r.notePredecessorLost(attempt)
	// A later loss pins a new attempt to the admitted child's own record.
	r.succession = nil
	return bound, true, nil
}

// admitDiscoveredChild publishes a bind reply that is already the immediate
// child of the local exact record. replay is the original caller's permission.
// A lookup, an explicit handle and a watch call pass false and send nothing.
func (r *Resolver) admitDiscoveredChild(ctx context.Context, session string, discovered Bound, before sessionproof.Snapshot, replay bool) (Bound, bool, error) {
	if !replay || !successorOf(before, discovered) {
		return Bound{}, false, nil
	}
	return r.replaySuccession(ctx, session, before, nil, &discovered)
}

// classifyExactReply checks the succeed reply before any publication. The
// response's own session_id is required: the shared candidate decoder would
// otherwise fill an omitted one from the request.
func classifyExactReply(attempt *successionAttempt, resp hubclient.SessionResponse) (Bound, bool, error) {
	if resp.SessionID == "" {
		return Bound{}, false, errInvalidCandidate
	}
	bound, err := boundFromCandidate(resp.Candidate(), attempt.session, 2)
	if err != nil {
		return Bound{}, false, err
	}
	if bound.Generation != attempt.priorGen+1 {
		return Bound{}, false, errInvalidCandidate
	}
	namesPredecessor := bound.Class.PriorExecutionID == attempt.priorID && bound.Class.PriorGeneration == attempt.priorGen
	hookless := !bound.HookSeen && bound.Class.Kind == hubclient.CandidateShimSuccession && namesPredecessor
	// A hook can attach to a shim-created child before the hub rewrites
	// creation_proof. HookSeen is the affirmative state: the local file is then
	// an OriginHook record of that same lineage, and CAS must expect one.
	hookWinner := bound.Class.HookCreatedFrom(attempt.priorID, attempt.priorGen) ||
		(bound.HookSeen && bound.Class.Kind == hubclient.CandidateShimSuccession && namesPredecessor)
	if !hookless && !hookWinner {
		return Bound{}, false, errInvalidCandidate
	}
	return bound, hookWinner, nil
}

func (r *Resolver) admitSuccessionReply(ctx context.Context, attempt *successionAttempt, bound Bound, hookWinner bool, before sessionproof.Snapshot, ancestorGeneration int) error {
	admitted, veto, _, genFloor, endedFloor, pubErr := r.shimPublisher().AdvanceShimEvidence(ctx, r.Client, attempt.session,
		attempt.priorRecord(), boundPair(bound), attempt.maxGenFloor, attempt.maxEndedFloor, ancestorGeneration, hookWinner)
	// A veto still observed the files under the lock. The next attempt has to
	// keep those floors after the files themselves are pruned.
	if genFloor > attempt.maxGenFloor {
		attempt.maxGenFloor = genFloor
	}
	if endedFloor > attempt.maxEndedFloor {
		attempt.maxEndedFloor = endedFloor
	}
	if isEvidenceDeadline(pubErr) {
		// The hub already has a child. Replay can recover the same reply when
		// a hookless predecessor or an idle Codex session cannot otherwise reattach.
		attempt.retry = r.canRetrySuccession(attempt)
		return errEvidenceTimeout
	}
	if pubErr != nil || veto || !admitted {
		return errGenerationFloor
	}
	if err := r.admitHeld(ctx, bound, true, true, before); err != nil {
		if errors.Is(err, errEvidenceTimeout) {
			attempt.retry = r.canRetrySuccession(attempt)
		}
		return err
	}
	return nil
}

func (r *Resolver) canRetrySuccession(attempt *successionAttempt) bool {
	return attempt.priorShimID != "" || r.Client == "codex"
}

func boundPair(bound Bound) sessionproof.Pair {
	return sessionproof.Pair{Generation: bound.Generation, ExecutionID: bound.ExecutionID}
}

func (r *Resolver) successionRefusal(err error, attempt *successionAttempt, confirmed *lostProof) error {
	// ended_through names the predecessor in the request, so it confirms that pair.
	// A generic refusal retires only the execution this caller already proved lost.
	retire := confirmed.matches(attempt) || errorHasEndedThrough(err)
	if hubclient.OlderHub(err) {
		if retire {
			r.notePredecessorLost(attempt)
		}
		// An older hub's raw 404 never leaves the resolver. D9 lost blocks
		// generation-0 registration in orRegister.
		return errLost
	}
	if retire {
		r.notePredecessorLost(attempt)
	}
	return err
}

func uncertainSuccession(err error) bool {
	var status *hubclient.StatusError
	var refusal *hubclient.Error
	switch {
	case errors.As(err, &status):
		return status.Code == http.StatusTooManyRequests || status.Code >= http.StatusInternalServerError
	case errors.As(err, &refusal):
		return refusal.TemporaryFailure()
	default:
		return true
	}
}

func errorHasEndedThrough(err error) bool {
	var hubErr *hubclient.Error
	return errors.As(err, &hubErr) && hubErr.HasEndedThroughReason()
}

// A call records every time the resolver observes succession off. The MCP
// reply ORs that record with the setting at reply time, so a later error
// cannot bring back the ON wording.
type successionObsKey struct{}

type successionObs struct {
	sawOff atomic.Bool
}

// WithSuccessionObservations attaches the call's OFF record. A context that
// already has one keeps it, including across a child context.
func WithSuccessionObservations(ctx context.Context) context.Context {
	if ctx.Value(successionObsKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, successionObsKey{}, &successionObs{})
}

// NoteSuccessionOff records that this call observed succession disabled.
// A context without a record ignores the note.
func NoteSuccessionOff(ctx context.Context) {
	obs, _ := ctx.Value(successionObsKey{}).(*successionObs)
	if obs != nil {
		obs.sawOff.Store(true)
	}
}

// SawSuccessionOff reports whether this call observed succession disabled.
func SawSuccessionOff(ctx context.Context) bool {
	obs, _ := ctx.Value(successionObsKey{}).(*successionObs)
	return obs != nil && obs.sawOff.Load()
}

// observedSuccession is a lost answer that also records whether succession was
// on when the resolver finished the exact-succession request. The MCP reply
// does not trust this bit: a recovery path can drop the wrapper.
type observedSuccession struct {
	error
	on bool
}

func (e *observedSuccession) Unwrap() error { return e.error }

func observeSuccession(err error, on bool) error {
	return &observedSuccession{error: err, on: on}
}

// ObservedSuccession reports the succession setting carried by err.
// ok is false when err has no post-request observation.
func ObservedSuccession(err error) (on, ok bool) {
	var observed *observedSuccession
	if !errors.As(err, &observed) {
		return false, false
	}
	return observed.on, true
}

func (r *Resolver) notePredecessorLost(attempt *successionAttempt) {
	r.markLostHeld(Bound{
		ExecutionID: attempt.priorID,
		Generation:  attempt.priorGen,
		SessionID:   attempt.session,
		Rung:        2,
		HookSeen:    true,
	}, true)
}

// retireConfirmed marks the execution a heartbeat or D9 recovery proved lost.
// It never marks a different execution that a later read happened to find.
func (r *Resolver) retireConfirmed(session string, confirmed *lostProof) {
	if confirmed == nil || confirmed.executionID == "" {
		return
	}
	r.notePredecessorLost(&successionAttempt{session: session, priorGen: confirmed.generation, priorID: confirmed.executionID})
}

// hookLossProof is the exact hook execution whose generation a D9 registration just
// reported lost. A later snapshot of another execution is not this proof.
func hookLossProof(snap sessionproof.Snapshot, generation int) *lostProof {
	if snap.RecordState != sessionproof.FileValid || snap.Record.Origin != sessionproof.OriginHook || snap.Record.Generation != generation {
		return nil
	}
	return &lostProof{generation: snap.Record.Generation, executionID: snap.Record.ExecutionID}
}
