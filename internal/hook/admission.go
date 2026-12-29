package hook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

var (
	// errLocalProofDamaged stops registration cleanly without a .failures error when
	// local proof damage already recorded DamagedGenerationProof under succession ON.
	errLocalProofDamaged = errors.New("local session proof is damaged")
	// errDamagedAfterEnd records a non-degraded failure (Doctor silent) alongside the
	// damage observation when a confirmed .ended marker coexists with damaged proof.
	errDamagedAfterEnd = errors.New("damaged session proof after confirmed end")
	// errUnusableClassification records a non-degraded failure (Doctor silent) when an
	// opted hook receives an unclassified, incomplete, or conflicting session reply.
	errUnusableClassification = errors.New("hub reply is unusable for session succession")
)

type registrationAttempt struct {
	state             *runState
	ev                Event
	mem               Memory
	files             fileMemory
	hasFiles          bool
	timings           *hubclient.Timings
	client            string
	session           string
	stage             string
	successionEnabled bool

	cleanedExpired bool
	confirmedEnd   bool
	damaged        bool
	vetoed         bool
	retryUsed      bool
	genFloor       int
	endedFloor     int
	sentGen        int

	admitted       bool
	published      bool
	executionID    string
	admittedGen    int
	retryRecord    sessionproof.Record
	hookAncestor   int
	classification hubclient.Classification
	preSnap        sessionproof.Snapshot
}

func lockDeadlineFromCtx(ctx context.Context) time.Time {
	d, _ := ctx.Deadline()
	return d
}

func endedMarkerPath(prefix string) string { return prefix + ".ended" }

// successionEnabled is the run's session_succession from the profile snapshot, and off without
// a profile. An expired context never switches the mode to succession off.
func (r Runner) successionEnabled() bool {
	return r.profile != nil && r.profile.load().SnapshotSuccession()
}

func (r Runner) newRegistrationAttempt(_ context.Context, state *runState, ev Event, stage string) *registrationAttempt {
	r.timings.BeginLocal(hubclient.LocalState)
	defer r.timings.EndLocal(hubclient.LocalState)
	m := r.memory()
	a := &registrationAttempt{
		state:             state,
		ev:                ev,
		mem:               m,
		timings:           r.timings,
		client:            string(ev.Client),
		session:           ev.SessionID,
		stage:             stage,
		successionEnabled: r.successionEnabled(),
	}
	if files, ok := m.(fileMemory); ok {
		a.files = files
		a.hasFiles = true
	}
	return a
}

func (a *registrationAttempt) recordLocalVeto() {
	a.vetoed = true
	a.state.setLocalVeto()
}

func (a *registrationAttempt) failMandatoryInspect(err error, retained int, retainLimit time.Time) {
	if errors.Is(err, failSessionsLock) {
		if a.hasFiles && retained > 0 && !a.state.hasLocalVeto() {
			// Preserve the proof already sent if pruning removed it while the lock was held,
			// without running past the caller's reserve boundary.
			a.files.retainGenerationDeadline(a.client, a.session, retained, retainLimit)
		}
		a.state.observe(SessionsLockTimeout)
	}
	a.recordLocalVeto()
	a.state.failMandatory(err)
	a.state.leaveMandatory()
}

func (a *registrationAttempt) damagedProofPath(snap sessionproof.Snapshot, prefix string) string {
	if a.successionEnabled && snap.RecordState == sessionproof.FileDamaged {
		return executionPath(prefix)
	}
	if snap.GenerationState == sessionproof.FileDamaged {
		return prefix
	}
	return ""
}

func (a *registrationAttempt) preInspect(ctx context.Context, retained int) (generation, endedThrough int, err error) {
	a.timings.BeginLocal(hubclient.LocalState)
	defer a.timings.EndLocal(hubclient.LocalState)
	if a.mem == nil {
		return retained, a.endedFloor, nil
	}
	if !a.hasFiles {
		generation, err = a.mem.RecallGeneration(a.client, a.session)
		if err != nil {
			if errors.Is(err, failSessionsLock) {
				a.state.enterMandatory(a.stage)
				a.failMandatoryInspect(err, 0, time.Time{})
				return 0, 0, err
			}
			a.recordLocalVeto()
			return 0, 0, refuseRestoreFloor(a.state, a.ev, a.mem, retained, RestoreFloorRefused)
		}
		if generation > a.genFloor {
			a.genFloor = generation
		}
		return max(retained, generation), 0, nil
	}

	prefix := a.files.name(a.client, a.session)
	endedPath := endedMarkerPath(prefix)
	cleanExpired := !a.cleanedExpired
	a.cleanedExpired = true

	callerDeadline := lockDeadlineFromCtx(ctx)
	if ctx.Err() != nil || deadlineExpired(a.files.monoClock(), callerDeadline) {
		a.state.enterMandatory(a.stage)
		a.failMandatoryInspect(os.ErrDeadlineExceeded, 0, time.Time{})
		return 0, a.endedFloor, os.ErrDeadlineExceeded
	}

	// Per §1 exception 3a, a fresh SessionStart or PreToolUse still inspects <hash> and .ended
	// under one sessions lock when session_succession is OFF using acquireOnly (v0.1.15 acquisition
	// budget). Other OFF events without local files keep skipping the lock when both are absent.
	if !a.successionEnabled && a.ev.Kind != KindSessionStart && a.ev.Kind != KindPreTool {
		if _, err := lstatSessionFile(prefix); sessionPathAbsent(prefix, err) {
			if _, endErr := lstatSessionFile(endedPath); sessionPathAbsent(endedPath, endErr) {
				return max(retained, a.genFloor), a.endedFloor, nil
			}
		}
	}

	var retainLimit time.Time
	if retained > 0 && !callerDeadline.IsZero() {
		retainLimit = callerDeadline
		if a.successionEnabled {
			retainLimit = callerDeadline.Add(-evidenceHubReserve(a.files.monoClock()(), callerDeadline))
		}
	}
	a.state.enterMandatory(a.stage)
	snap, inspectErr := a.files.inspectEvidenceWithTouch(a.client, a.session, callerDeadline, a.successionEnabled, cleanExpired, true)
	if inspectErr != nil {
		if snap.EndedState == sessionproof.FileValid {
			a.endedFloor = max(a.endedFloor, snap.Ended)
			a.confirmedEnd = true
		}
		a.failMandatoryInspect(inspectErr, retained, retainLimit)
		return 0, a.endedFloor, inspectErr
	}
	a.state.leaveMandatory()
	a.preSnap = snap

	switch snap.EndedState {
	case sessionproof.FileDamaged:
		a.state.observe(damagedGenerationObservation(endedPath))
		a.damaged = true
		a.recordLocalVeto()
		return 0, 0, errDamagedEndMarker
	case sessionproof.FileValid:
		a.endedFloor = max(a.endedFloor, snap.Ended)
		a.confirmedEnd = true
	}

	a.genFloor = max(a.genFloor, snap.Generation)
	if snap.RecordState == sessionproof.FileValid {
		a.genFloor = max(a.genFloor, snap.Record.Generation)
	}

	if damagedPath := a.damagedProofPath(snap, prefix); damagedPath != "" {
		note := damagedGenerationObservation(damagedPath)
		a.damaged = true
		if a.confirmedEnd {
			a.state.observe(note)
			a.recordLocalVeto()
			a.state.failMandatory(errDamagedAfterEnd)
			return 0, a.endedFloor, errDamagedAfterEnd
		}
		if !a.successionEnabled {
			if retained > 0 {
				a.recordLocalVeto()
			}
			return 0, 0, refuseRestoreFloor(a.state, a.ev, a.mem, retained, note)
		}
		a.state.observe(note)
		a.recordLocalVeto()
		return 0, a.endedFloor, errLocalProofDamaged
	}

	candidateGen := snap.GenerationFloor()
	ended := a.endedFloor > 0 && ((snap.GenerationState == sessionproof.FileValid && snap.Generation <= a.endedFloor) ||
		(retained > 0 && retained <= a.endedFloor) ||
		(snap.RecordState == sessionproof.FileValid && recordEndedAt(snap.Record, a.endedFloor)))
	if ended {
		if retained == 0 && a.ev.Kind == KindSessionStart {
			return 0, a.endedFloor, nil
		}
		if !a.successionEnabled && retained > 0 {
			return max(retained, candidateGen), a.endedFloor, nil
		}
		a.state.observe(endedProof(endedPath).Error())
		a.recordLocalVeto()
		return 0, a.endedFloor, errEndedGeneration
	}

	return max(candidateGen, retained), a.endedFloor, nil
}

func (a *registrationAttempt) recheckEndedOnHubError(ctx context.Context, proofless bool, err error) error {
	if !a.hasFiles {
		return err
	}
	a.timings.BeginLocal(hubclient.LocalState)
	defer a.timings.EndLocal(hubclient.LocalState)
	prefix := a.files.name(a.client, a.session)
	endedPath := endedMarkerPath(prefix)
	if !a.successionEnabled {
		ended, expired, rerr := a.files.readEndMarker(endedPath)
		if rerr != nil {
			a.state.observe(damagedGenerationObservation(endedPath))
			a.damaged = true
			a.recordLocalVeto()
			return errDamagedEndMarker
		}
		if !expired && ended > 0 {
			a.endedFloor = max(a.endedFloor, ended)
			a.confirmedEnd = true
		}
		var hubErr *hubclient.Error
		if proofless && a.endedFloor > 0 && errors.As(err, &hubErr) && hubErr.Code == "lost" && hubErr.IsEndedThroughRefusal(a.endedFloor) {
			a.state.observe(endedProof(endedPath).Error())
			a.recordLocalVeto()
			return errEndedGeneration
		}
		return err
	}

	a.state.enterMandatory(a.stage)
	snap, inspectErr := a.files.inspectEvidenceDeadline(a.client, a.session, lockDeadlineFromCtx(ctx), true, false)
	if inspectErr != nil {
		if snap.EndedState == sessionproof.FileValid {
			a.endedFloor = max(a.endedFloor, snap.Ended)
			a.confirmedEnd = true
		}
		a.failMandatoryInspect(inspectErr, 0, time.Time{})
		return inspectErr
	}
	a.state.leaveMandatory()

	switch snap.EndedState {
	case sessionproof.FileDamaged:
		a.state.observe(damagedGenerationObservation(endedPath))
		a.damaged = true
		a.recordLocalVeto()
		return errDamagedEndMarker
	case sessionproof.FileValid:
		a.endedFloor = max(a.endedFloor, snap.Ended)
		a.confirmedEnd = true
	}

	a.genFloor = max(a.genFloor, snap.GenerationFloor())

	if damagedPath := a.damagedProofPath(snap, prefix); damagedPath != "" {
		a.state.observe(damagedGenerationObservation(damagedPath))
		a.damaged = true
		a.recordLocalVeto()
		if a.confirmedEnd {
			a.state.failMandatory(errDamagedAfterEnd)
			return errDamagedAfterEnd
		}
		return errLocalProofDamaged
	}

	var hubErr *hubclient.Error
	if proofless && a.endedFloor > 0 && errors.As(err, &hubErr) && hubErr.Code == "lost" && hubErr.IsEndedThroughRefusal(a.endedFloor) {
		a.state.observe(endedProof(endedPath).Error())
		a.recordLocalVeto()
		return errEndedGeneration
	}
	return err
}

// admitReply validates the registration response against stage 1b classification rules
// and monotonic invocation floors without writing any local evidence files.
func (a *registrationAttempt) admitReply(ctx context.Context, sess hubclient.SessionResponse, err error, proofless, allowRetry bool) (retry bool, outErr error) {
	if err != nil {
		// A credential refusal is final for this request. Local proof cannot repair it.
		if hubclient.IsCode(err, "unauthorized") {
			return false, err
		}
		checkedErr := a.recheckEndedOnHubError(ctx, proofless, err)
		if allowRetry && !a.vetoed && !a.retryUsed && hubclient.IsCode(checkedErr, "lost") && !isSupersededProcess(checkedErr) && a.sentGen > 0 && a.ev.Kind != KindSessionEnd {
			return true, checkedErr
		}
		return false, checkedErr
	}

	a.hookAncestor = 0
	if hubclient.SuccessionProofCapable(sess.Capabilities) {
		cand := sess.Candidate()
		cls, classErr := cand.Classify()
		if classErr != nil {
			a.recordLocalVeto()
			outErr = fmt.Errorf("%w: %v", errUnusableClassification, classErr)
			a.state.failMandatory(outErr)
			return false, outErr
		}
		if cls.Kind == hubclient.CandidateShimSuccession {
			if !cls.HookSeen || sess.SessionID != a.session || sess.Generation < 2 || sessionproof.ValidateExecutionID(sess.ExecutionID) != nil ||
				!cand.PriorExecutionID.Valid || sessionproof.ValidateExecutionID(cand.PriorExecutionID.Value) != nil {
				a.recordLocalVeto()
				a.state.failMandatory(errUnusableClassification)
				return false, errUnusableClassification
			}
		} else {
			rec := sessionproof.Record{
				Version:     sessionproof.FormatVersion,
				Origin:      sessionproof.OriginHook,
				Generation:  sess.Generation,
				ExecutionID: sess.ExecutionID,
			}
			if recErr := rec.Validate(); recErr != nil {
				a.recordLocalVeto()
				outErr = fmt.Errorf("%w: %v", errUnusableClassification, recErr)
				a.state.failMandatory(outErr)
				return false, outErr
			}
		}
		a.classification = cls
		a.hookAncestor = sess.HookAncestorGeneration
	}

	if a.endedFloor > 0 && sess.Generation <= a.endedFloor {
		if a.hasFiles {
			a.state.observe(endedProof(endedMarkerPath(a.files.name(a.client, a.session))).Error())
		}
		a.recordLocalVeto()
		return false, errEndedGeneration
	}
	if a.genFloor > 0 && sess.Generation < a.genFloor {
		return false, refuseRestoreFloor(a.state, a.ev, a.mem, a.genFloor, RestoreFloorRefused)
	}

	a.admitted = true
	a.published = false
	a.executionID = sess.ExecutionID
	a.admittedGen = sess.Generation
	return false, nil
}

// finalAdmitAndPublish performs the final locked admission recheck immediately before a
// dependent operation and only then publishes exact execution and generation evidence.
func (r Runner) finalAdmitAndPublish(ctx context.Context, a *registrationAttempt) (bool, error) {
	r.timings.BeginLocal(hubclient.LocalState)
	defer r.timings.EndLocal(hubclient.LocalState)
	if a.mem == nil {
		a.published = true
		return true, nil
	}
	callerDeadline := lockDeadlineFromCtx(ctx)
	if !a.hasFiles {
		a.mem.Remember(a.client, a.session, a.admittedGen)
		a.published = true
		return true, nil
	}

	if !a.successionEnabled {
		if err := a.finalInspectOFF(callerDeadline); err != nil {
			return false, err
		}
		a.files.rememberWithSuccession(a.client, a.session, a.admittedGen, callerDeadline, false)
		// Best-effort publication can use up the caller's deadline.
		if deadlineExpired(a.files.monoClock(), callerDeadline) {
			return false, os.ErrDeadlineExceeded
		}
		a.published = true
		return true, nil
	}

	return a.finalInspectAndPublishON(callerDeadline)
}

func (a *registrationAttempt) finalInspectOFF(callerDeadline time.Time) error {
	prefix := a.files.name(a.client, a.session)
	endedPath := endedMarkerPath(prefix)
	mono := a.files.monoClock()
	ended, expired, endErr := a.files.readEndMarkerDeadline(endedPath, callerDeadline)
	if errors.Is(endErr, os.ErrDeadlineExceeded) {
		a.state.enterMandatory(a.stage)
		a.failMandatoryInspect(endErr, 0, time.Time{})
		return endErr
	}
	if endErr != nil {
		a.state.observe(damagedGenerationObservation(endedPath))
		a.damaged = true
		a.recordLocalVeto()
		return errDamagedEndMarker
	}
	if !expired && ended > 0 {
		a.endedFloor = max(a.endedFloor, ended)
		a.confirmedEnd = true
	}

	gen, genErr := readGenerationDeadline(prefix, mono, callerDeadline)
	if errors.Is(genErr, os.ErrDeadlineExceeded) {
		a.state.enterMandatory(a.stage)
		a.failMandatoryInspect(genErr, 0, time.Time{})
		return genErr
	}
	if errors.Is(genErr, ErrInvalidGeneration) {
		if a.confirmedEnd {
			a.state.observe(damagedGenerationObservation(prefix))
			a.damaged = true
			a.recordLocalVeto()
			a.state.failMandatory(errDamagedAfterEnd)
			return errDamagedAfterEnd
		}
		a.damaged = true
		a.recordLocalVeto()
		return refuseRestoreFloor(a.state, a.ev, a.mem, 0, damagedGenerationObservation(prefix))
	}
	if a.endedFloor > 0 && a.admittedGen <= a.endedFloor {
		a.state.observe(endedProof(endedPath).Error())
		a.recordLocalVeto()
		return errEndedGeneration
	}
	a.genFloor = max(a.genFloor, gen)
	if a.admittedGen < a.genFloor {
		return refuseRestoreFloor(a.state, a.ev, a.mem, a.genFloor, RestoreFloorRefused)
	}
	return nil
}

func (a *registrationAttempt) finalInspectAndPublishON(callerDeadline time.Time) (bool, error) {
	// Prepare optional evidence temp files before taking the admission lock so
	// directory setup, temp creation, and ACL protection stay outside the 50 ms
	// lock hold budget (ADR 039). Unused temps are discarded after unlocking.
	var (
		wantExec     sessionproof.Record
		needExecPrep bool
		tmpExec      string
		tmpGen       string
	)
	shimChild := a.classification.Kind == hubclient.CandidateShimSuccession
	prior := sessionproof.Pair{Generation: a.classification.PriorGeneration, ExecutionID: a.classification.PriorExecutionID}
	pair, exact := a.preSnap.ExactPair()
	repair := shimChild && exact && pair == prior && a.retryRecord == a.preSnap.Record
	oldest := prior.Generation
	if repair && a.retryRecord.Origin == sessionproof.OriginShim {
		repair = a.hookAncestor > 0 && a.hookAncestor < prior.Generation
		if repair {
			oldest = a.hookAncestor
		}
	}
	if a.classification.Kind != "" && (!shimChild || repair) {
		wantExec = sessionproof.Record{
			Version:     sessionproof.FormatVersion,
			Origin:      sessionproof.OriginHook,
			Generation:  a.admittedGen,
			ExecutionID: a.executionID,
		}
		needExecPrep = true
	}
	mono := a.files.monoClock()
	prepExec := needExecPrep && (a.preSnap.RecordState != sessionproof.FileValid || a.preSnap.Record != wantExec)
	prepGen := a.preSnap.GenerationState != sessionproof.FileValid || a.preSnap.Generation != a.admittedGen
	// Gate optional pre-lock prep so slow filesystem prep cannot starve the
	// mandatory admission hold when callerDeadline is nearly exhausted.
	hasPrepBudget := func() bool {
		return callerDeadline.IsZero() || callerDeadline.Sub(mono()) > hookLockBudget
	}
	if (prepExec || prepGen) && hasPrepBudget() && a.files.directory() == nil {
		if prepExec && hasPrepBudget() {
			if body, err := sessionproof.EncodeRecord(wantExec); err == nil {
				tmpExec, _ = prepareSessionFile(a.files.dir, string(body), a.files.restrict)
			}
		}
		if prepGen && hasPrepBudget() {
			tmpGen, _ = prepareSessionFile(a.files.dir, strconv.Itoa(a.admittedGen), a.files.restrict)
		}
	}
	defer func() {
		if tmpExec != "" {
			_ = os.Remove(tmpExec)
		}
		if tmpGen != "" {
			_ = os.Remove(tmpGen)
		}
	}()

	mode := evidenceWait(mono(), callerDeadline)
	a.state.enterMandatory(a.stage)
	unlock, grantedAt, lockErr := a.files.lockAcquireWithGrant(mode)
	if lockErr != nil {
		a.failMandatoryInspect(lockErr, 0, time.Time{})
		return false, lockErr
	}
	defer unlock()

	holdDeadline := lockBudgetDeadlineAt(grantedAt, callerDeadline)
	prefix := a.files.name(a.client, a.session)
	endedPath := endedMarkerPath(prefix)
	execPath := executionPath(prefix)

	ended, expired, endErr := a.files.readEndMarkerDeadline(endedPath, holdDeadline)
	endedState := sessionproof.FileAbsent
	switch {
	case errors.Is(endErr, os.ErrDeadlineExceeded):
		a.failMandatoryInspect(endErr, 0, time.Time{})
		return false, endErr
	case endErr != nil:
		endedState = sessionproof.FileDamaged
		a.damaged = true
	case ended > 0 && (!expired || (repair && a.retryRecord.Origin == sessionproof.OriginShim)):
		endedState = sessionproof.FileValid
		a.endedFloor = max(a.endedFloor, ended)
		a.confirmedEnd = true
	}

	gen, genErr := readGenerationDeadline(prefix, mono, holdDeadline)
	genState := sessionproof.FileAbsent
	switch {
	case errors.Is(genErr, os.ErrDeadlineExceeded):
		a.failMandatoryInspect(genErr, 0, time.Time{})
		return false, genErr
	case genErr != nil:
		genState = sessionproof.FileDamaged
		a.damaged = true
	case gen > 0:
		genState = sessionproof.FileValid
		a.genFloor = max(a.genFloor, gen)
	}

	rec, recState, recErr := readExactRecordDeadline(execPath, mono, holdDeadline)
	if errors.Is(recErr, os.ErrDeadlineExceeded) {
		a.failMandatoryInspect(recErr, 0, time.Time{})
		return false, recErr
	}

	a.state.leaveMandatory()

	if endedState == sessionproof.FileDamaged {
		a.state.observe(damagedGenerationObservation(endedPath))
		a.damaged = true
		a.recordLocalVeto()
		return false, errDamagedEndMarker
	}

	snap := sessionproof.Snapshot{
		BasePath:        prefix,
		Generation:      gen,
		GenerationState: genState,
		Record:          rec,
		RecordState:     recState,
		Ended:           ended,
		EndedState:      endedState,
	}
	if damagedPath := a.damagedProofPath(snap, prefix); damagedPath != "" {
		a.state.observe(damagedGenerationObservation(damagedPath))
		a.damaged = true
		a.recordLocalVeto()
		if a.confirmedEnd {
			a.state.failMandatory(errDamagedAfterEnd)
			return false, errDamagedAfterEnd
		}
		return false, errLocalProofDamaged
	}

	a.genFloor = max(a.genFloor, snap.GenerationFloor())
	if a.endedFloor > 0 && a.admittedGen <= a.endedFloor {
		a.state.observe(endedProof(endedPath).Error())
		a.recordLocalVeto()
		return false, errEndedGeneration
	}

	if shimChild {
		// SessionEnd also deletes the exact record, so check its marker before the record.
		if oldest <= a.endedFloor {
			a.state.observe(endedProof(endedPath).Error())
			a.recordLocalVeto()
			return false, errEndedGeneration
		}
		// Registration established hook_seen even if the shim lost its reply.
		// Preserve a matching child from either writer. Otherwise require the
		// exact predecessor from the D9 retry to survive the locked recheck.
		child := sessionproof.Pair{Generation: a.admittedGen, ExecutionID: a.executionID}
		switch {
		case matchingPublishedChild(snap, prior, child, rec.Origin == sessionproof.OriginHook):
			needExecPrep = false
		case !repair || rec != a.retryRecord || a.genFloor > prior.Generation:
			a.recordLocalVeto()
			a.state.observe(BindingGenerationRefused + " at " + execPath)
			a.state.failMandatory(errUnusableClassification)
			return false, errUnusableClassification
		}
	} else if recState == sessionproof.FileValid && (rec.Generation > a.admittedGen || (rec.Generation == a.admittedGen && rec.ExecutionID != a.executionID)) {
		a.recordLocalVeto()
		a.state.observe(BindingGenerationRefused + " at " + execPath)
		a.state.failMandatory(errUnusableClassification)
		return false, errUnusableClassification
	}

	if a.admittedGen < a.genFloor {
		a.recordLocalVeto()
		return false, refuseRestoreFloor(a.state, a.ev, a.mem, a.genFloor, RestoreFloorRefused)
	}

	// Mandatory admission checks are complete. Optional evidence writes may fail
	// without blocking dependent tool/session actions or grading silent.
	if needExecPrep && (recState != sessionproof.FileValid || rec != wantExec) {
		if tmpExec != "" && publishSessionFile(tmpExec, execPath, holdDeadline, false, mono, a.files.pause) == nil {
			tmpExec = ""
		} else if prepExec {
			a.state.observe(SessionEvidenceWriteFailed + " at " + execPath)
			// A bare child generation would veto the next attempt from this predecessor.
			if shimChild {
				a.published = true
				return true, nil
			}
		}
	}
	if genState != sessionproof.FileValid || gen != a.admittedGen {
		if tmpGen != "" {
			if publishSessionFile(tmpGen, prefix, holdDeadline, false, mono, a.files.pause) != nil {
				a.state.observe(SessionEvidenceWriteFailed + " at " + prefix)
			} else {
				tmpGen = ""
			}
		} else if prepGen {
			a.state.observe(SessionEvidenceWriteFailed + " at " + prefix)
		}
	}
	a.published = true
	return true, nil
}
