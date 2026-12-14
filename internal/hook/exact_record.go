package hook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// SessionEvidenceWriteFailed names the local observation recorded when hook evidence persistence fails.
const SessionEvidenceWriteFailed = "session evidence write failed"

// SessionEvidenceCleanupFailed names the local observation recorded when SessionEnd wrote the
// .ended marker but could not remove a vetoed proof file left behind on disk (ADR 039).
const SessionEvidenceCleanupFailed = "session evidence cleanup failed"

var (
	lstatSessionFile      = os.Lstat
	removeSessionFile     = os.Remove
	exactRecordStat       = statExactRecordFile
	exactRecordOpen       = openExactRecordFile
	readShimPublication   = fileMemory.readShimSnapshot
	errOFFUnknownExecKeep = errors.New("cannot retire .ended under OFF while .execution survives above ended floor")
	// publishSessionFile renames one prepared session file onto its final name.
	// Succession publication passes required=false, so a sharing violation returns
	// without sleeping. Tests replace it to fail one of the two renames.
	publishSessionFile = replaceSessionFileDeadline
)

func executionPath(prefix string) string {
	return prefix + ".execution"
}

func recordEndedAt(rec sessionproof.Record, ended int) bool {
	return rec.Generation <= ended || (rec.Origin == sessionproof.OriginShim && rec.PriorGeneration <= ended)
}

func prepareSessionFile(dir, body string, restrict func(string) error) (string, error) {
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	if body != "" {
		_, err = f.WriteString(strings.TrimRight(body, "\n") + "\n")
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	// The file is protected before it gets its name, so it is never readable as an entry.
	if err == nil && restrict != nil {
		err = restrict(tmp)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

func writePreparedSessionFile(path, body string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(strings.TrimRight(body, "\n") + "\n")
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

func readExactRecordDeadline(path string, now func() time.Time, deadline time.Time) (sessionproof.Record, sessionproof.FileState, error) {
	if deadlineExpired(now, deadline) {
		return sessionproof.Record{}, "", os.ErrDeadlineExceeded
	}
	linfo, id, lerr := exactRecordStat(path)
	if deadlineExpired(now, deadline) {
		return sessionproof.Record{}, "", os.ErrDeadlineExceeded
	}
	if lerr != nil {
		if sessionPathAbsent(path, lerr) {
			return sessionproof.Record{}, sessionproof.FileAbsent, nil
		}
		return sessionproof.Record{}, sessionproof.FileDamaged, fmt.Errorf("%w: %v", sessionproof.ErrInvalidRecord, lerr)
	}
	if !linfo.Mode().IsRegular() {
		return sessionproof.Record{}, sessionproof.FileDamaged, sessionproof.ErrInvalidRecord
	}
	raw, err := readRegularBoundedBytesWithOpenDeadline(path, sessionproof.RecordReadLimit, now, deadline, func(p string) (*os.File, error) {
		return exactRecordOpen(p, id)
	})
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return sessionproof.Record{}, "", err
	}
	if errors.Is(err, os.ErrNotExist) {
		if deadlineExpired(now, deadline) {
			return sessionproof.Record{}, "", os.ErrDeadlineExceeded
		}
		if _, serrr := lstatSessionFile(path); sessionPathAbsent(path, serrr) {
			return sessionproof.Record{}, sessionproof.FileAbsent, nil
		}
		return sessionproof.Record{}, sessionproof.FileDamaged, sessionproof.ErrInvalidRecord
	}
	if err != nil {
		return sessionproof.Record{}, sessionproof.FileDamaged, fmt.Errorf("%w: %v", sessionproof.ErrInvalidRecord, err)
	}
	rec, decErr := sessionproof.DecodeRecord(raw)
	if decErr != nil {
		return sessionproof.Record{}, sessionproof.FileDamaged, decErr
	}
	return rec, sessionproof.FileValid, nil
}

// cleanupExpiredEnd removes aged session proof and exact execution artifacts when allowed,
// leaving <hash>.ended in place until every eligible file is retired and removing .ended LAST.
func (m fileMemory) cleanupExpiredEnd(prefix string, ended int, deadline time.Time, successionEnabled bool) (bool, error) {
	_, _, cleaned, err := m.cleanupExpiredEndDetail(prefix, ended, deadline, successionEnabled)
	return cleaned, err
}

func (m fileMemory) cleanupExpiredEndDetail(prefix string, ended int, deadline time.Time, successionEnabled bool) (removedHash, removedExec, cleaned bool, err error) {
	mono := m.monoClock()
	marker := prefix + ".ended"
	execPath := executionPath(prefix)

	current, genErr := readGenerationDeadline(prefix, mono, deadline)
	if genErr != nil {
		return false, false, false, genErr
	}
	removeHash := current > 0 && current <= ended

	removeExec := false
	if successionEnabled {
		rec, recState, recErr := readExactRecordDeadline(execPath, mono, deadline)
		if errors.Is(recErr, os.ErrDeadlineExceeded) {
			return false, false, false, recErr
		}
		if recState == sessionproof.FileDamaged {
			return false, false, false, recErr
		}
		if recState == sessionproof.FileValid && recordEndedAt(rec, ended) {
			removeExec = true
			if current > 0 && current <= rec.Generation {
				removeHash = true
			}
		}
	} else {
		_, lerr := lstatSessionFile(execPath)
		switch {
		case sessionPathAbsent(execPath, lerr):
		case lerr != nil:
			return false, false, false, lerr
		case current > ended:
			// Under OFF, never open .execution content (F2). Keep .ended in place when a live
			// <hash> > ended sits beside an .execution of unknown content so a shim record with
			// prior <= ended cannot lose its end veto upon re-enable.
			return false, false, false, errOFFUnknownExecKeep
		default:
			removeExec = true
		}
	}

	if removeHash {
		if deadlineExpired(mono, deadline) {
			return false, false, false, os.ErrDeadlineExceeded
		}
		if err := removeSessionFile(prefix); err != nil {
			return false, false, false, err
		}
	}
	if removeExec {
		if deadlineExpired(mono, deadline) {
			return removeHash, false, false, os.ErrDeadlineExceeded
		}
		if err := removeSessionFile(execPath); err != nil {
			return removeHash, false, false, err
		}
	}
	if deadlineExpired(mono, deadline) {
		return removeHash, removeExec, false, os.ErrDeadlineExceeded
	}
	if err := removeSessionFile(marker); err != nil {
		return removeHash, removeExec, false, err
	}
	return removeHash, removeExec, true, nil
}

func (m fileMemory) inspectEvidenceDeadline(client, session string, callerDeadline time.Time, successionEnabled, cleanExpired bool) (sessionproof.Snapshot, error) {
	return m.inspectEvidenceWithTouch(client, session, callerDeadline, successionEnabled, cleanExpired, false)
}

func (m fileMemory) inspectEvidenceWithTouch(client, session string, callerDeadline time.Time, successionEnabled, cleanExpired, touchValid bool) (sessionproof.Snapshot, error) {
	if client == "" || session == "" {
		return sessionproof.Snapshot{}, nil
	}
	if !successionEnabled {
		snap, err, _ := m.inspectEvidenceOnce(client, session, callerDeadline, 0, false, false, cleanExpired, touchValid)
		return snap, err
	}
	mono := m.monoClock()
	reserve := evidenceHubReserve(mono(), callerDeadline)
	snap, err, retryable := m.inspectEvidenceOnce(client, session, callerDeadline, reserve, true, false, cleanExpired, touchValid)
	if retryable && !snap.AnyDamaged() && canRetryEvidenceHold(mono(), callerDeadline, reserve) {
		// Never discard an end floor observed on the first hold or touch files on a retry.
		retryClean := cleanExpired && snap.EndedState != sessionproof.FileValid
		snap2, err2, _ := m.inspectEvidenceOnce(client, session, callerDeadline, reserve, true, true, retryClean, false)
		snap = mergeEvidenceSnapshots(snap, snap2)
		err = err2
	}
	return snap, err
}

// mergeEvidenceSnapshots carries valid end and generation floors from a timed-out first hold
// into the second hold's snapshot while never hiding damage observed on the second hold.
func mergeEvidenceSnapshots(first, second sessionproof.Snapshot) sessionproof.Snapshot {
	if first.EndedState == sessionproof.FileValid && second.EndedState != sessionproof.FileDamaged {
		second.Ended = max(second.Ended, first.Ended)
		second.EndedState = sessionproof.FileValid
	}
	if first.GenerationState == sessionproof.FileValid && second.GenerationState != sessionproof.FileDamaged {
		second.Generation = max(second.Generation, first.Generation)
		second.GenerationState = sessionproof.FileValid
	}
	return second
}

func (m fileMemory) inspectEvidenceOnce(client, session string, callerDeadline time.Time, reserve time.Duration, successionEnabled, isRetry, cleanExpired, touchValid bool) (_ sessionproof.Snapshot, _ error, retryable bool) {
	prefix := m.name(client, session)
	snap := sessionproof.Snapshot{BasePath: prefix}
	// When session_succession is OFF, keep the 50 ms acquisition-only budget
	// (no hold deadline) and never open .execution.
	mode := m.acquireOnlyWithCaller(callerDeadline)
	mono := m.monoClock()
	if successionEnabled {
		mode = m.evidenceWait(callerDeadline, reserve)
		if deadlineExpired(mono, mode.holdDeadline) {
			return snap, os.ErrDeadlineExceeded, false
		}
	}
	if _, err := lstatSessionFile(m.dir); sessionPathAbsent(m.dir, err) {
		snap.GenerationState = sessionproof.FileAbsent
		snap.EndedState = sessionproof.FileAbsent
		if successionEnabled {
			snap.RecordState = sessionproof.FileAbsent
		} else {
			snap.RecordState = sessionproof.FileSkipped
		}
		return snap, nil, false
	}
	unlock, grantedAt, err := m.lockAcquireWithGrant(mode)
	if err != nil {
		return snap, err, false
	}
	defer unlock()

	var holdDeadline time.Time
	if successionEnabled {
		// Start the 50 ms hold budget at lock grant, counting .lock timestamp I/O inside it.
		holdDeadline = evidenceHoldDeadline(grantedAt, callerDeadline, reserve, isRetry)
	}

	// Read-only mandatory phase: finish every evidence read before any cleanup or touch,
	// so only an expiry here can repeat the step without partial file changes.
	ended, expired, markerErr := m.readEndMarkerDeadline(prefix+".ended", holdDeadline)
	if errors.Is(markerErr, os.ErrDeadlineExceeded) {
		return snap, markerErr, true
	}
	switch {
	case markerErr != nil:
		snap.EndedState = sessionproof.FileDamaged
	case ended > 0:
		snap.Ended = ended
		snap.EndedState = sessionproof.FileValid
	default:
		snap.EndedState = sessionproof.FileAbsent
	}

	current, modTime, genErr := readGenerationModTimeDeadline(prefix, mono, holdDeadline)
	switch {
	case errors.Is(genErr, os.ErrDeadlineExceeded):
		return snap, genErr, true
	case genErr != nil:
		snap.GenerationState = sessionproof.FileDamaged
	case current > 0:
		snap.Generation = current
		snap.GenerationState = sessionproof.FileValid
	default:
		snap.GenerationState = sessionproof.FileAbsent
	}

	if !successionEnabled {
		snap.RecordState = sessionproof.FileSkipped
	} else {
		rec, recState, recErr := readExactRecordDeadline(executionPath(prefix), mono, holdDeadline)
		if errors.Is(recErr, os.ErrDeadlineExceeded) {
			return snap, recErr, true
		}
		snap.Record = rec
		snap.RecordState = recState
	}

	// Post-read maintenance runs only after all mandatory reads complete and is never retried.
	if cleanExpired && snap.EndedState == sessionproof.FileValid && expired {
		removedHash, removedExec, cleaned, cleanErr := m.cleanupExpiredEndDetail(prefix, snap.Ended, holdDeadline, successionEnabled)
		if removedHash {
			snap.Generation = 0
			snap.GenerationState = sessionproof.FileAbsent
		}
		if removedExec && successionEnabled {
			snap.Record = sessionproof.Record{}
			snap.RecordState = sessionproof.FileAbsent
		}
		if errors.Is(cleanErr, os.ErrDeadlineExceeded) {
			return snap, cleanErr, false
		}
		if cleaned {
			if deadlineExpired(mono, holdDeadline) {
				return snap, os.ErrDeadlineExceeded, false
			}
			snap.Ended = 0
			snap.EndedState = sessionproof.FileAbsent
		}
	}
	if touchValid && snap.GenerationState == sessionproof.FileValid && snap.EndedState != sessionproof.FileDamaged && (snap.EndedState != sessionproof.FileValid || snap.Generation > snap.Ended) {
		m.touchGeneration(prefix, modTime)
	}
	return snap, nil, false
}

// isExecutionFile reports whether path ends in the exact-record suffix.
func isExecutionFile(path string) bool {
	return strings.HasSuffix(path, ".execution")
}

// AdvanceShimEvidence publishes the exact record of one admitted successor.
// Temps are prepared before the sessions lock. The lock, the reads, the optional
// end-marker cleanup and both renames share one deadline: the earlier of the
// caller's deadline and 50ms on the sessions clock. The generation file is
// replaced only after the exact record. A generation-file failure keeps the new
// record, reports SessionEvidenceWriteFailed and still admits the successor.
// An exact-record failure writes neither file and vetoes.
func (s *Sessions) AdvanceShimEvidence(ctx context.Context, client, session string, prior, child sessionproof.Pair, genFloor, endedFloor int, hookWinner bool) (admitted, veto, observed bool, generationFloor, endedFloorOut int, err error) {
	if client == "" || session == "" || prior.Validate() != nil || child.Validate() != nil || child.Generation != prior.Generation+1 {
		return false, true, false, 0, 0, nil
	}
	if hookWinner && child.ExecutionID == prior.ExecutionID {
		return false, true, false, 0, 0, nil
	}
	if !s.successionGuards(ctx) {
		return false, true, false, 0, 0, nil
	}
	body, err := sessionproof.EncodeRecord(shimChildRecord(prior, child, hookWinner))
	if err != nil {
		return false, true, false, 0, 0, nil
	}
	if err := s.memory.directory(); err != nil {
		return false, false, false, 0, 0, err
	}
	tmpExec, err := prepareSessionFile(s.memory.dir, string(body), s.memory.restrict)
	if err != nil {
		return false, false, false, 0, 0, err
	}
	defer func() { _ = os.Remove(tmpExec) }()
	tmpHash, err := prepareSessionFile(s.memory.dir, strconv.Itoa(child.Generation), s.memory.restrict)
	if err != nil {
		return false, false, false, 0, 0, err
	}
	defer func() { _ = os.Remove(tmpHash) }()

	prefix := s.memory.name(client, session)
	deadline := s.memory.lockBudgetDeadline(lockDeadlineFromCtx(ctx))
	admitted, veto, observed, generationFloor, endedFloorOut, err = s.publishShimSuccessor(ctx, prefix, tmpExec, tmpHash, deadline, prior, child, genFloor, endedFloor, hookWinner)
	if observed {
		s.observeBinding(client, SessionEvidenceWriteFailed+" at "+prefix)
	}
	return admitted, veto, observed, generationFloor, endedFloorOut, err
}

func (s *Sessions) successionGuards(ctx context.Context) bool {
	if ctx.Err() != nil || s.successionEnabled == nil || !s.successionEnabled(ctx) || s.parentAlive == nil || !s.parentAlive() {
		return false
	}
	return ctx.Err() == nil
}

// successionGuardsWithinHold repeats the publication guards on a context whose
// deadline is the time still left in this lock hold. The caller's MCP or
// maintenance context can outlive the 50ms budget; a client.json read must not
// keep the shared sessions lock for that longer deadline.
func (s *Sessions) successionGuardsWithinHold(ctx context.Context, deadline time.Time) (bool, error) {
	now := s.memory.monoClock()()
	if !now.Before(deadline) {
		return false, os.ErrDeadlineExceeded
	}
	guardCtx, cancel := context.WithTimeout(ctx, deadline.Sub(now))
	defer cancel()
	return s.successionGuards(guardCtx), nil
}

// observedShimFloors is the generation and end evidence visible under the lock,
// including a file that is about to veto publication. Floors never fall.
func observedShimFloors(snap sessionproof.Snapshot, genFloor, endedFloor int) (int, int) {
	if snap.GenerationState == sessionproof.FileValid {
		genFloor = max(genFloor, snap.Generation)
	}
	if snap.RecordState == sessionproof.FileValid {
		genFloor = max(genFloor, snap.Record.Generation)
	}
	if snap.EndedState == sessionproof.FileValid {
		endedFloor = max(endedFloor, snap.Ended)
	}
	return genFloor, endedFloor
}

func shimChildRecord(prior, child sessionproof.Pair, hookWinner bool) sessionproof.Record {
	rec := sessionproof.Record{
		Version:          sessionproof.FormatVersion,
		Origin:           sessionproof.OriginShim,
		Generation:       child.Generation,
		ExecutionID:      child.ExecutionID,
		PriorGeneration:  prior.Generation,
		PriorExecutionID: prior.ExecutionID,
	}
	if hookWinner {
		rec.Origin = sessionproof.OriginHook
		rec.PriorGeneration = 0
		rec.PriorExecutionID = ""
	}
	return rec
}

func (s *Sessions) publishShimSuccessor(ctx context.Context, prefix, tmpExec, tmpHash string, deadline time.Time, prior, child sessionproof.Pair, genFloor, endedFloor int, hookWinner bool) (admitted, veto, observed bool, generationFloor, endedFloorOut int, err error) {
	mode := lockHoldMode{holdDeadline: deadline}
	unlock, err := s.memory.lockAcquire(mode)
	if err != nil {
		return false, false, false, 0, 0, err
	}
	defer unlock()
	allowed, guardErr := s.successionGuardsWithinHold(ctx, deadline)
	if guardErr != nil {
		return false, false, false, 0, 0, guardErr
	}
	if !allowed {
		return false, true, false, 0, 0, nil
	}
	snap, expired, err := readShimPublication(s.memory, prefix, deadline)
	if err != nil {
		// A timeout while reading .execution still saw the generation file and
		// the end marker. Those floors must not disappear with the error.
		// A timeout before any valid file stays at zero.
		if snap.GenerationState == sessionproof.FileValid || snap.EndedState == sessionproof.FileValid {
			generationFloor, endedFloorOut = observedShimFloors(snap, genFloor, endedFloor)
			return false, false, false, generationFloor, endedFloorOut, err
		}
		return false, false, false, 0, 0, err
	}
	generationFloor, endedFloorOut = observedShimFloors(snap, genFloor, endedFloor)
	publish, admit := decideShimAdvance(snap, prior, child, genFloor, endedFloor, hookWinner)
	// A veto leaves every file alone, including an aged end marker. Cleanup waits
	// until this attempt is actually admitted.
	if !publish && !admit {
		return false, true, false, generationFloor, endedFloorOut, nil
	}
	if !publish && !s.memory.monoClock()().Before(deadline) {
		return false, false, false, generationFloor, endedFloorOut, os.ErrDeadlineExceeded
	}
	if !publish {
		// A matching child is already the published record. Its aged marker can
		// go once admission is still inside the deadline.
		if shimCleanupAllowed(snap, expired, prior.Generation) {
			if _, cleanErr := s.memory.cleanupExpiredEnd(prefix, snap.Ended, deadline, true); cleanErr != nil {
				return false, false, false, generationFloor, endedFloorOut, cleanErr
			}
		}
		return s.finishAdmission(deadline, false, generationFloor, endedFloorOut)
	}
	mono := s.memory.monoClock()
	if err := publishSessionFile(tmpExec, executionPath(prefix), deadline, false, mono, s.memory.pause); err != nil {
		// The exact rename is the veto. The aged marker is still evidence.
		return false, true, false, generationFloor, endedFloorOut, nil
	}
	if err := publishSessionFile(tmpHash, prefix, deadline, false, mono, s.memory.pause); err != nil {
		return s.finishAdmission(deadline, true, generationFloor, endedFloorOut)
	}
	if shimCleanupAllowed(snap, expired, prior.Generation) {
		if _, cleanErr := s.memory.cleanupExpiredEnd(prefix, snap.Ended, deadline, true); cleanErr != nil {
			return true, false, false, generationFloor, endedFloorOut, cleanErr
		}
	}
	return s.finishAdmission(deadline, false, generationFloor, endedFloorOut)
}

// finishAdmission rechecks the hold immediately before an admission. A cleanup
// or rename that started inside the budget can return after it.
func (s *Sessions) finishAdmission(deadline time.Time, observed bool, generationFloor, endedFloor int) (bool, bool, bool, int, int, error) {
	if !s.memory.monoClock()().Before(deadline) {
		return false, false, false, generationFloor, endedFloor, os.ErrDeadlineExceeded
	}
	return true, false, observed, generationFloor, endedFloor, nil
}

// shimCleanupAllowed reports whether an aged end marker can be removed without
// deleting the predecessor pair or a generation the attempt still has to honour.
// A positive predecessor generation makes ended < G the stricter of the two
// plan checks (ended < G and ended < G+1).
func shimCleanupAllowed(snap sessionproof.Snapshot, expired bool, priorGen int) bool {
	if !expired || snap.Ended >= priorGen {
		return false
	}
	if snap.GenerationState == sessionproof.FileValid && snap.Generation <= snap.Ended {
		return false
	}
	// Publication calls this only after decideShimAdvance has already accepted a
	// valid record of the predecessor or its child. A veto returns before cleanup,
	// so an absent, damaged, or already-ended record never reaches this check.
	return true
}

func (m fileMemory) readShimSnapshot(prefix string, deadline time.Time) (sessionproof.Snapshot, bool, error) {
	mono := m.monoClock()
	snap := sessionproof.Snapshot{BasePath: prefix}
	ended, expired, markerErr := m.readEndMarkerDeadline(prefix+".ended", deadline)
	if errors.Is(markerErr, os.ErrDeadlineExceeded) {
		return snap, false, markerErr
	}
	switch {
	case markerErr != nil:
		snap.EndedState = sessionproof.FileDamaged
	case ended > 0:
		snap.Ended = ended
		snap.EndedState = sessionproof.FileValid
	default:
		snap.EndedState = sessionproof.FileAbsent
	}
	current, genErr := readGenerationDeadline(prefix, mono, deadline)
	switch {
	case errors.Is(genErr, os.ErrDeadlineExceeded):
		return snap, false, genErr
	case genErr != nil:
		snap.GenerationState = sessionproof.FileDamaged
	case current > 0:
		snap.Generation = current
		snap.GenerationState = sessionproof.FileValid
	default:
		snap.GenerationState = sessionproof.FileAbsent
	}
	rec, recState, recErr := readExactRecordDeadline(executionPath(prefix), mono, deadline)
	if errors.Is(recErr, os.ErrDeadlineExceeded) {
		return snap, false, recErr
	}
	snap.Record = rec
	snap.RecordState = recState
	return snap, expired, nil
}

// decideShimAdvance chooses whether to rewrite the predecessor, admit a record
// that already names the successor, or veto. It does not touch the filesystem.
func decideShimAdvance(snap sessionproof.Snapshot, prior, child sessionproof.Pair, genFloor, endedFloor int, hookWinner bool) (publish, admit bool) {
	if !shimStateUsable(snap.GenerationState) || !shimStateUsable(snap.RecordState) || !shimStateUsable(snap.EndedState) {
		return false, false
	}
	ended := endedFloor
	if snap.EndedState == sessionproof.FileValid {
		ended = max(ended, snap.Ended)
	}
	if ended >= prior.Generation {
		return false, false
	}
	if matchingPublishedChild(snap, prior, child, hookWinner) {
		if snap.GenerationState == sessionproof.FileValid && snap.Generation > child.Generation {
			return false, false
		}
		if genFloor > child.Generation {
			return false, false
		}
		return false, true
	}
	if !exactPredecessor(snap, prior) {
		return false, false
	}
	if snap.GenerationState == sessionproof.FileValid && snap.Generation > prior.Generation {
		return false, false
	}
	if genFloor > prior.Generation {
		return false, false
	}
	return true, false
}

func shimStateUsable(state sessionproof.FileState) bool {
	return state == sessionproof.FileValid || state == sessionproof.FileAbsent
}

func matchingPublishedChild(snap sessionproof.Snapshot, prior, child sessionproof.Pair, hookWinner bool) bool {
	rec := snap.Record
	if snap.RecordState != sessionproof.FileValid || rec.Generation != child.Generation || rec.ExecutionID != child.ExecutionID {
		return false
	}
	if hookWinner {
		return rec.Origin == sessionproof.OriginHook && rec.PriorGeneration == 0 && rec.PriorExecutionID == ""
	}
	return rec.Origin == sessionproof.OriginShim && rec.PriorGeneration == prior.Generation && rec.PriorExecutionID == prior.ExecutionID
}

func exactPredecessor(snap sessionproof.Snapshot, prior sessionproof.Pair) bool {
	rec := snap.Record
	return snap.RecordState == sessionproof.FileValid && rec.Origin == sessionproof.OriginHook &&
		rec.Generation == prior.Generation && rec.ExecutionID == prior.ExecutionID &&
		rec.PriorGeneration == 0 && rec.PriorExecutionID == ""
}
