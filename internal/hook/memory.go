package hook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// Memory keeps the generation a hook last saw for a client session. After a hub restart a
// session's Execution waits for proof that it is the same session (D9), and a hook is a new
// process for every tool call, so without this the first edits of a recovering session had
// none to give.
type Memory interface {
	// RecallGeneration returns zero with no error only when proof is absent.
	RecallGeneration(client, session string) (int, error)
	Remember(client, session string, generation int)
	Forget(client, session string, generation int)
}

// memoryAge is how long an untouched entry survives, including the marker left when a
// session ends normally.
const memoryAge = 30 * time.Hour * 24

// sessionTimeRefreshAge bounds how often .lock and active session files update their
// modification time. Pruning removes entries after memoryAge (30 days), so keeping an
// active file's timestamp within a day of now avoids per-hook metadata writes.
const sessionTimeRefreshAge = 24 * time.Hour

func needsTimeRefresh(modTime, now time.Time) bool {
	return modTime.Before(now.Add(-sessionTimeRefreshAge)) || modTime.After(now.Add(sessionTimeRefreshAge))
}

type endedProof string

func (p endedProof) Error() string { return EndedGenerationRefused + " at " + string(p) }

type damagedEndMarker string

func (p damagedEndMarker) Error() string { return damagedGenerationObservation(string(p)) }

// fileMemory stores one small file per session beside the token, protected as the token is:
// mode 0600 in a 0700 directory, and on Windows the token's owner-only DACL. So anyone who
// can read it can read the token, which already grants everything the generation would.
type fileMemory struct {
	dir      string
	now      func() time.Time
	mono     func() time.Time
	restrict func(string) error
	pause    func(time.Duration)
	timings  *hubclient.Timings
}

func (m fileMemory) clock() func() time.Time {
	if m.now != nil {
		return m.now
	}
	return time.Now
}

func (m fileMemory) monoClock() func() time.Time {
	if m.mono != nil {
		return m.mono
	}
	return time.Now
}

func lockBudgetDeadlineAt(now, callerDeadline time.Time) time.Time {
	limit := now.Add(hookLockBudget)
	if !callerDeadline.IsZero() && callerDeadline.Before(limit) {
		return callerDeadline
	}
	return limit
}

func (m fileMemory) lockBudgetDeadline(callerDeadline time.Time) time.Time {
	return lockBudgetDeadlineAt(m.monoClock()(), callerDeadline)
}

func (m fileMemory) name(client, session string) string {
	sum := sha256.Sum256([]byte(client + "\x00" + session))
	return filepath.Join(m.dir, hex.EncodeToString(sum[:16]))
}

// read returns a file's first line.
func (m fileMemory) read(path string) string {
	first, _, _ := strings.Cut(readSessionText(path), "\n")
	return strings.TrimSpace(first)
}

var (
	readSessionTextFile = os.ReadFile
	mkdirSessionDir     = os.MkdirAll
)

func readSessionText(path string) string {
	raw, err := readSessionTextFile(path)
	if err != nil {
		return ""
	}
	return string(raw)
}

func readGeneration(path string) (int, error) {
	gen, _, err := readGenerationModTimeDeadline(path, nil, time.Time{})
	return gen, err
}

func readGenerationDeadline(path string, now func() time.Time, deadline time.Time) (int, error) {
	gen, _, err := readGenerationModTimeDeadline(path, now, deadline)
	return gen, err
}

func readGenerationModTimeDeadline(path string, now func() time.Time, deadline time.Time) (int, time.Time, error) {
	raw, modTime, err := readRegularBoundedBytesWithOpenInfoDeadline(path, GenerationReadLimit, now, deadline, generationFileOpen)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return 0, time.Time{}, err
	}
	if errors.Is(err, os.ErrNotExist) {
		if deadlineExpired(now, deadline) {
			return 0, time.Time{}, os.ErrDeadlineExceeded
		}
		// A dangling link occupies the generation path even if its target is missing.
		_, lerr := lstatSessionFile(path)
		absent, absErr := sessionPathAbsentDeadline(path, lerr, now, deadline)
		if absErr != nil {
			return 0, time.Time{}, absErr
		}
		if absent {
			return 0, time.Time{}, nil
		}
	}
	if err != nil {
		return 0, time.Time{}, ErrInvalidGeneration
	}
	generation, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || generation <= 0 {
		return 0, time.Time{}, ErrInvalidGeneration
	}
	return generation, modTime, nil
}

// RecallGeneration keeps known proof fresh before a request can race idle pruning. Absent proof
// needs no lock, so unrelated session-file work cannot suppress a fresh SessionStart.
// Non-succession (v0.1.15) read: lock uses acquireOnly(hookLockBudget) with no hold deadline.
func (m fileMemory) RecallGeneration(client, session string) (int, error) {
	path := m.name(client, session)
	generation, readErr := readGeneration(path)
	if generation == 0 {
		return 0, readErr
	}
	if err := m.underLock(func() {
		var current int
		var modTime time.Time
		current, modTime, readErr = readGenerationModTimeDeadline(path, nil, time.Time{})
		if readErr != nil {
			return
		}
		// Another hook can write newer proof before we take the lock. A prune can also
		// win the lock, in which case the proof we already read still belongs in the request.
		generation = max(generation, current)
		ended, err := readGeneration(path + ".ended")
		if err != nil {
			readErr = damagedEndMarker(path + ".ended")
			return
		}
		if generation <= ended {
			readErr = endedProof(path + ".ended")
			return
		}
		if current == generation {
			m.touchGeneration(path, modTime)
		}
	}); err != nil {
		return 0, err
	}
	return generation, readErr
}

// readEndMarker reads the marker and reports whether it has aged past local retention.
func (m fileMemory) readEndMarker(marker string) (generation int, expired bool, err error) {
	return m.readEndMarkerDeadline(marker, time.Time{})
}

func (m fileMemory) readEndMarkerDeadline(marker string, deadline time.Time) (generation int, expired bool, err error) {
	generation, modTime, err := readGenerationModTimeDeadline(marker, m.monoClock(), deadline)
	if generation == 0 {
		return 0, false, err
	}
	return generation, modTime.Before(m.clock()().Add(-memoryAge)), nil
}

// Remember keeps newer live proof and ignores replies for a generation another hook ended.
// An accepted registration can replace an expired marker even if a sweep missed it.
func (m fileMemory) Remember(client, session string, generation int) {
	m.rememberWithSuccession(client, session, generation, time.Time{}, false)
}

func rememberWithDeadline(m Memory, client, session string, generation int, _ time.Time) {
	m.Remember(client, session, generation)
}

func (m fileMemory) rememberWithSuccession(client, session string, generation int, callerDeadline time.Time, successionEnabled bool) {
	if generation <= 0 {
		return
	}
	mono := m.monoClock()
	if err := m.directoryDeadline(mono, callerDeadline); err != nil {
		return
	}
	tmp, err := prepareSessionFileDeadline(m.dir, strconv.Itoa(generation), m.restrict, mono, callerDeadline)
	if err != nil {
		return
	}
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()
	// Directory and temp-file setup stay outside the 50 ms lock budget.
	// With succession OFF, acquireOnly applies without a caller deadline. With one,
	// fullHold caps acquisition and the reads and writes use the caller's deadline.
	mode := acquireOnly(hookLockBudget)
	if successionEnabled || !callerDeadline.IsZero() {
		mode = m.fullHold(callerDeadline)
	}
	holdDeadline := callerDeadline
	if successionEnabled {
		holdDeadline = mode.holdDeadline
	}
	unlock, err := m.lockAcquire(mode)
	if err != nil {
		return
	}
	defer unlock()

	path := m.name(client, session)
	marker := path + ".ended"
	ended, expired, markerErr := m.readEndMarkerDeadline(marker, holdDeadline)
	if errors.Is(markerErr, os.ErrDeadlineExceeded) {
		return
	}
	current, err := readGenerationDeadline(path, mono, holdDeadline)
	if err != nil {
		return
	}
	switch {
	case markerErr == nil && expired && current <= ended:
		// Clear stale proof and exact evidence before their veto, and clear the expired veto
		// before publishing the accepted generation to lock-free binding readers.
		if cleaned, _ := m.cleanupExpiredEnd(path, ended, holdDeadline, successionEnabled); !cleaned {
			return
		}
	case generation <= ended || generation < current:
		return
	}
	// OFF keeps its fresh rename retry budget, capped at the caller's deadline.
	renameDeadline := holdDeadline
	if !successionEnabled && !callerDeadline.IsZero() {
		renameDeadline = m.lockBudgetDeadline(callerDeadline)
	}
	if replaceSessionFileDeadline(tmp, path, renameDeadline, !successionEnabled, mono, m.pause) == nil {
		tmp = ""
	}
}

// Forget removes proof at or below the generation that successfully ended.
func (m fileMemory) Forget(client, session string, generation int) {
	_ = m.forget(client, session, generation)
}

func (m fileMemory) forget(client, session string, generation int) string {
	return m.forgetEvidence(client, session, generation, time.Time{}, false)
}

func (m fileMemory) forgetEvidence(client, session string, generation int, callerDeadline time.Time, successionEnabled bool) string {
	return m.forgetEvidenceObserved(client, session, generation, callerDeadline, successionEnabled, nil)
}

func (m fileMemory) forgetEvidenceObserved(client, session string, generation int, callerDeadline time.Time, successionEnabled bool, observeLeftover func(string)) string {
	if generation <= 0 {
		return ""
	}
	path := m.name(client, session)
	// The marker is the path doctor can name when the end is not recorded. A missed lock
	// never enters the callback, so the path has to be known out here.
	marker := path + ".ended"
	if err := m.directory(); err != nil {
		return marker
	}
	tmp, err := prepareSessionFile(m.dir, strconv.Itoa(generation), m.restrict)
	if err != nil {
		return marker
	}
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()
	// ADR 039 fullHold (ON) and acquireOnly (OFF) start after m.directory() and prepareSessionFile
	// so Windows ACL propagation over large session directories stays outside the lock hold budget.
	mode := m.lockModeForSuccession(callerDeadline, successionEnabled)
	holdDeadline := mode.holdDeadline
	mono := m.monoClock()
	unlock, err := m.lockAcquire(mode)
	if err != nil {
		return marker
	}
	unlocked := false
	release := func() {
		if !unlocked {
			unlocked = true
			unlock()
		}
	}
	defer release()

	// Record the end first, even if pruning already removed the proof. The same lock
	// prevents a delayed refusal from treating a cleared file as merely pruned.
	ended, readErr := readGenerationDeadline(marker, mono, holdDeadline)
	if readErr != nil {
		return marker
	}
	floor := max(ended, generation)
	if floor != generation {
		if deadlineExpired(mono, holdDeadline) {
			return marker
		}
		if writePreparedSessionFile(tmp, strconv.Itoa(floor)) != nil {
			return marker
		}
	}
	if replaceSessionFileDeadline(tmp, marker, holdDeadline, true, mono, m.pause) != nil {
		// The proof stays: deleting it would forget the generation with no record of the end.
		return marker
	}
	tmp = ""
	execPath := executionPath(path)
	if !successionEnabled {
		current, err := readGenerationDeadline(path, mono, holdDeadline)
		if err != nil {
			return ""
		}
		if current > 0 && current <= floor {
			_ = removeSessionFile(path)
		}
		if current <= floor {
			if _, lerr := lstatSessionFile(execPath); lerr == nil {
				_ = removeSessionFile(execPath)
			}
		}
		return ""
	}
	// Under succession ON, inspect and remove vetoed generation and exact-record files
	// independently after the .ended marker is durable, and report any leftover vetoed
	// files outside the lock so doctor can name them (ADR 039).
	var (
		leftovers         []string
		checkPathLeftover bool
		checkExecLeftover bool
	)
	current, genErr := readGenerationDeadline(path, mono, holdDeadline)
	switch {
	case errors.Is(genErr, os.ErrDeadlineExceeded):
		checkPathLeftover = true
	case genErr == nil && current > 0 && current <= floor:
		if !removeVetoedSessionFile(path, mono, holdDeadline) {
			leftovers = append(leftovers, path)
		}
	}
	rec, state, recErr := readExactRecordDeadline(execPath, mono, holdDeadline)
	switch {
	case errors.Is(recErr, os.ErrDeadlineExceeded):
		checkExecLeftover = true
	case recErr == nil && state == sessionproof.FileValid && recordEndedAt(rec, floor):
		if !removeVetoedSessionFile(execPath, mono, holdDeadline) {
			leftovers = append(leftovers, execPath)
		}
	}
	release()
	if checkPathLeftover || checkExecLeftover {
		// Re-read lock-free within a bounded window capped by callerDeadline so
		// we never misreport a live newer-generation proof file as a vetoed leftover.
		postDeadline := m.lockBudgetDeadline(callerDeadline)
		if checkPathLeftover {
			if current, err := readGenerationDeadline(path, mono, postDeadline); err == nil && current > 0 && current <= floor {
				leftovers = append(leftovers, path)
			}
		}
		if checkExecLeftover {
			if rec, state, err := readExactRecordDeadline(execPath, mono, postDeadline); err == nil && state == sessionproof.FileValid && recordEndedAt(rec, floor) {
				leftovers = append(leftovers, execPath)
			}
		}
	}
	if observeLeftover != nil {
		for _, leftover := range leftovers {
			observeLeftover(leftover)
		}
	}
	return ""
}

func removeVetoedSessionFile(path string, mono func() time.Time, deadline time.Time) bool {
	if deadlineExpired(mono, deadline) {
		return false
	}
	err := removeSessionFile(path)
	return err == nil || errors.Is(err, os.ErrNotExist)
}

// endMarker is the .ended path a refusal should name. Path is set when the marker
// contributed a generation or could not be read. Damaged is set only when it could
// not be read. An absent marker leaves Path empty.
type endMarker struct {
	Path    string
	Damaged bool
}

// retainGeneration restores proof that pruning removed after it was read. Only an absent
// entry may be recreated, and a successful end rules out that generation and earlier ones.
// The marker is read even when proof is present, so a later refusal can name it; that read
// does not change whether proof is restored, touched or left alone.
// retainGeneration restores proof that pruning removed after it was read (v0.1.15 semantics:
// acquireOnly(hookLockBudget), no hold deadline). Only an absent proof is rewritten: a read
// failure stays damaged, and an older one yields to the newer session.
func (m fileMemory) retainGeneration(client, session string, generation int) endMarker {
	return m.retainGenerationDeadline(client, session, generation, time.Time{})
}

func (m fileMemory) retainGenerationDeadline(client, session string, generation int, limit time.Time) endMarker {
	mode := acquireOnly(hookLockBudget)
	if !limit.IsZero() {
		mode = m.fullHold(limit)
	}
	mono := m.monoClock()
	holdDeadline := mode.holdDeadline
	var marker endMarker
	_ = m.underLockMode(mode, func() {
		path := m.name(client, session)
		endedPath := path + ".ended"
		current, modTime, proofErr := readGenerationModTimeDeadline(path, mono, holdDeadline)
		if errors.Is(proofErr, os.ErrDeadlineExceeded) {
			return
		}
		ended, markerErr := readGenerationDeadline(endedPath, mono, holdDeadline)
		if errors.Is(markerErr, os.ErrDeadlineExceeded) {
			return
		}
		switch {
		case markerErr != nil:
			marker = endMarker{Path: endedPath, Damaged: true}
		case proofErr == nil && ended > 0:
			marker = endMarker{Path: endedPath}
		}
		switch {
		case proofErr != nil:
			return
		case current == 0:
			if markerErr != nil {
				return
			}
			if generation > ended {
				_ = m.replaceDeadline(path, strconv.Itoa(generation), holdDeadline)
			}
		case current == generation:
			if deadlineExpired(mono, holdDeadline) {
				return
			}
			m.touchGeneration(path, modTime)
		}
	})
	return marker
}

func (m fileMemory) touchGeneration(path string, modTime time.Time) {
	now := m.clock()()
	if !needsTimeRefresh(modTime, now) {
		return
	}
	_ = os.Chtimes(path, now, now)
}

// sessionsLock protects generation changes, every attention and wake file operation, and
// removals by pruning (ADR 017). Reads of attention and wake files hold it because on Windows
// the rename used here fails when another process holds the destination file open. It is created
// once and never pruned, renamed or replaced, so every process locks the same file.
const sessionsLock = ".lock"

var openSessionsLock = os.OpenFile

// hookLockBudget is how long a hook tries for the lock (and bounds a full succession-evidence
// hold when session_succession is ON). Nobody holds it across a network call or while a client
// runs, or while the directory is protected; a hold is file reads and writes only.
const hookLockBudget = 50 * time.Millisecond

// lockRetry is the pause between two tries for the lock.
const lockRetry = 2 * time.Millisecond

const (
	// evidenceLockWait bounds how long registration checks, final admission, and MCP
	// evidence checks wait for the sessions lock when session_succession is enabled.
	evidenceLockWait = 500 * time.Millisecond
	// maxEvidenceHubReserve caps the time left after the lock wait for the caller's hub call.
	maxEvidenceHubReserve = 400 * time.Millisecond
)

// evidenceHubReserve leaves time after the sessions lock for the caller's hub work:
// one third of the caller's remaining time at entry, at most 400 ms. A caller without
// a deadline has no reserve.
func evidenceHubReserve(now, callerDeadline time.Time) time.Duration {
	if callerDeadline.IsZero() {
		return 0
	}
	rem := callerDeadline.Sub(now)
	if rem <= 0 {
		return 0
	}
	return min(rem/3, maxEvidenceHubReserve)
}

// lockHoldMode separates the acquisition-only budget from bounded succession-evidence holds:
//   - acquireOnly (zero holdDeadline): attention/told writers, wake writers, prune, retainGeneration,
//     and all OFF-mode evidence operations bound only lock acquisition (starting at tryLockFile)
//     and hold no post-lock deadline.
//   - fullHold (non-zero holdDeadline): succession-evidence holds under ON bound acquisition to
//     holdDeadline; evidenceWait uses a longer wait limit and starts a fresh 50 ms hold at grant.
type lockHoldMode struct {
	acquireBudget time.Duration
	tryOnce       bool
	holdDeadline  time.Time
}

func acquireOnly(budget time.Duration) lockHoldMode {
	return lockHoldMode{acquireBudget: budget, tryOnce: budget <= 0}
}

func (m fileMemory) acquireOnlyWithCaller(callerDeadline time.Time) lockHoldMode {
	budget := hookLockBudget
	if !callerDeadline.IsZero() {
		rem := callerDeadline.Sub(m.monoClock()())
		if rem < budget {
			budget = max(rem, 0)
		}
	}
	return acquireOnly(budget)
}

// evidenceWait bounds only waiting for the sessions lock. The hub reserve takes precedence,
// so the wait ends at min(now+evidenceLockWait, callerDeadline-reserve); whenever at least
// hookLockBudget remains above the reserve, the wait is at least hookLockBudget. Once the
// lock is granted, the hold starts its own 50 ms budget (still capped at callerDeadline).
func evidenceWait(now, callerDeadline time.Time) lockHoldMode {
	limit := now.Add(evidenceLockWait)
	if !callerDeadline.IsZero() {
		reserve := evidenceHubReserve(now, callerDeadline)
		if reserved := callerDeadline.Add(-reserve); reserved.Before(limit) {
			limit = reserved
		}
	}
	return lockHoldMode{holdDeadline: limit}
}

func (m fileMemory) fullHold(callerDeadline time.Time) lockHoldMode {
	return lockHoldMode{holdDeadline: m.lockBudgetDeadline(callerDeadline)}
}

func (m fileMemory) lockModeForSuccession(callerDeadline time.Time, successionEnabled bool) lockHoldMode {
	if successionEnabled {
		return m.fullHold(callerDeadline)
	}
	return m.acquireOnlyWithCaller(callerDeadline)
}

// lock takes the sessions directory's lock within budget (acquireOnly) and returns its release.
// A lock held past the budget is failSessionsLock, and the caller then reads and writes nothing.
func (m fileMemory) lock(budget time.Duration) (func(), error) {
	return m.lockAcquire(acquireOnly(budget))
}

func (m fileMemory) lockDeadline(deadline time.Time) (func(), error) {
	return m.lockAcquire(lockHoldMode{holdDeadline: deadline})
}

func (m fileMemory) lockAcquire(mode lockHoldMode) (func(), error) {
	unlock, _, err := m.lockAcquireWithGrant(mode)
	return unlock, err
}

func (m fileMemory) lockAcquireWithGrant(mode lockHoldMode) (func(), time.Time, error) {
	m.timings.BeginLocal(hubclient.LocalState)
	defer m.timings.EndLocal(hubclient.LocalState)
	now := m.monoClock()
	fullHold := !mode.holdDeadline.IsZero()
	if fullHold && deadlineExpired(now, mode.holdDeadline) {
		return nil, time.Time{}, failSessionsLock
	}
	// A caller that writes protects the directory before it takes the lock: that costs Windows
	// time in proportion to the files in it, about 80 ms for a thousand sessions' files, because
	// Windows applies the directory's inheritable protection to each. The lock file holds nothing,
	// so the lock protects the directory only where it has to make it.
	if _, err := os.Stat(m.dir); err != nil {
		if err := m.directoryDeadline(now, mode.holdDeadline); err != nil {
			return nil, time.Time{}, err
		}
	}
	if fullHold && deadlineExpired(now, mode.holdDeadline) {
		return nil, time.Time{}, failSessionsLock
	}
	path := filepath.Join(m.dir, sessionsLock)
	flags := os.O_RDWR
	if !mode.tryOnce && m.pause == nil {
		flags |= sessionsLockOpenFlags
	}
	// On Linux even an existing file opened with O_CREATE can wait for
	// directory changes (including unrelated renames) before we reach flock.
	f, err := openSessionsLock(path, flags, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		if fullHold && deadlineExpired(now, mode.holdDeadline) {
			return nil, time.Time{}, failSessionsLock
		}
		// Concurrent creators open the same inode. Never truncate or replace it.
		f, err = openSessionsLock(path, flags|os.O_CREATE, 0o600)
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	if fullHold && deadlineExpired(now, mode.holdDeadline) {
		_ = f.Close()
		return nil, time.Time{}, failSessionsLock
	}
	// A restrictive Unix umask can create this file without owner read/write access. Restore
	// those bits through the open descriptor before locking, so later hooks can reopen it.
	if err := protectSessionsLock(f); err != nil {
		_ = f.Close()
		return nil, time.Time{}, err
	}
	acqDeadline := mode.holdDeadline
	if !fullHold {
		acqDeadline = now().Add(mode.acquireBudget)
	}
	if fullHold && deadlineExpired(now, acqDeadline) {
		_ = f.Close()
		return nil, time.Time{}, failSessionsLock
	}
	if !m.takeSessionsLock(f, acqDeadline, mode.tryOnce) {
		return nil, time.Time{}, failSessionsLock
	}
	// Register release immediately after the grant so a panic during post-grant
	// checks or timestamp I/O never leaves the lock held.
	release := func() { _ = f.Close() }
	handedOff := false
	defer func() {
		if !handedOff {
			release()
		}
	}()
	// Capture the grant time before .lock timestamp I/O so that I/O counts inside the hold.
	grantedAt := now()
	if !mode.tryOnce && !grantedAt.Before(acqDeadline) {
		return nil, time.Time{}, failSessionsLock
	}
	// An Iris from before ADR 017 on the same host prunes any file untouched for 30 days, and a
	// .lock it removed would leave two hooks locking two files. Keep its time within a day of now.
	touchSessionsLock(f, m.clock()())
	handedOff = true
	return release, grantedAt, nil
}

// takeSessionsLock owns f on failure. A successful caller closes it to release the lock.
func (m fileMemory) takeSessionsLock(f *os.File, deadline time.Time, tryOnce bool) bool {
	m.timings.BeginLocal(hubclient.LocalLockWait)
	defer m.timings.EndLocal(hubclient.LocalLockWait)
	if tryOnce {
		return closeIfLockFailed(f, tryLockFile(f) == nil)
	}
	now := m.monoClock()
	if m.pause != nil {
		return closeIfLockFailed(f, pollSessionsLock(f, deadline, now, m.pause))
	}
	return waitSessionsLock(f, deadline, now)
}

func closeIfLockFailed(f *os.File, acquired bool) bool {
	if !acquired {
		_ = f.Close()
	}
	return acquired
}

func pollSessionsLock(f *os.File, deadline time.Time, now func() time.Time, pause func(time.Duration)) bool {
	for tryLockFile(f) != nil {
		rem := deadline.Sub(now())
		if rem <= 0 {
			return false
		}
		pause(min(lockRetry, rem))
	}
	return true
}

// Counts are a session's attention numbers: unread deliveries and freed paths.
type Counts struct{ Unread, Available int }

// toldState is a session's attention file: the counts the hub last reported and the counts the
// session was last told (gap review A4), and, from a hub that names attention (ADR 017, decision
// 4), the identity last told, when, whether it was said a second time, and a revision that every
// change of the told identity raises.
type toldState struct {
	Latest, Told Counts
	Stream       string // empty when no identity is told
	Cursor       int64
	At           int64 // Unix milliseconds
	Twice        bool
	Rev          int64
}

// parseTold reads the file's one line: four counts, as before ADR 017, then the told identity,
// whose stream is hex, so no stream the hub sends can split the line. A file from before has only
// the counts. Each field is parsed on its own, so damage to one does not invalidate the others.
func parseTold(line string) toldState {
	var n [9]int64
	var stream []byte
	for i, field := range strings.Fields(line) {
		if i == 4 {
			stream, _ = hex.DecodeString(field)
			continue
		}
		if i < len(n) {
			n[i], _ = strconv.ParseInt(field, 10, 64)
		}
	}
	return toldState{
		Latest: Counts{int(n[0]), int(n[1])}, Told: Counts{int(n[2]), int(n[3])},
		Stream: string(stream), Cursor: n[5], At: n[6], Twice: n[7] == 1, Rev: n[8],
	}
}

// line writes the state so that an iris from before ADR 017 still reads the counts first. No
// stream is "-", which is not hex.
func (t toldState) line() string {
	stream := hex.EncodeToString([]byte(t.Stream))
	if stream == "" {
		stream = "-"
	}
	twice := 0
	if t.Twice {
		twice = 1
	}
	return strings.Join([]string{
		strconv.Itoa(t.Latest.Unread), strconv.Itoa(t.Latest.Available), strconv.Itoa(t.Told.Unread), strconv.Itoa(t.Told.Available),
		stream, strconv.FormatInt(t.Cursor, 10), strconv.FormatInt(t.At, 10), strconv.Itoa(twice), strconv.FormatInt(t.Rev, 10),
	}, " ")
}

// attentionMemory keeps, per session, what the session was told of its attention (gap review A4,
// ADR 017), changed only under the sessions directory's lock.
type attentionMemory interface {
	// toldRevisionDeadline reads the told state's revision under the lock within callerDeadline.
	// When the lock is not taken in budget it gives fromReplay, which no told state has, with the error.
	toldRevisionDeadline(client, session string, callerDeadline time.Time) (int64, error)
	// updateAttentionDeadline lets f change the session's told state under the lock, and writes it
	// when f returns true, stopping at callerDeadline. It writes nothing when the lock is not taken.
	updateAttentionDeadline(client, session string, callerDeadline time.Time, f func(*toldState) bool) error
	// forgetAttention removes the session's told state under the lock.
	forgetAttention(client, session string) error
}

// counts is the attention file beside a session's generation. It is separate, so a counts
// write can never race a reattach's generation write and roll the proof back (D9).
func (m fileMemory) counts(client, session string) string {
	return m.name(client, session) + ".attention"
}

// toldRevision uses acquireOnly(hookLockBudget) (v0.1.15 semantics, no post-lock hold deadline).
func (m fileMemory) toldRevision(client, session string) (int64, error) {
	return m.toldRevisionDeadline(client, session, time.Time{})
}

func (m fileMemory) toldRevisionDeadline(client, session string, callerDeadline time.Time) (int64, error) {
	mono := m.monoClock()
	mode := acquireOnly(hookLockBudget)
	if !callerDeadline.IsZero() {
		mode = m.fullHold(callerDeadline)
	}
	rev := fromReplay
	err := m.underLockMode(mode, func() {
		if deadlineExpired(mono, callerDeadline) {
			return
		}
		rev = parseTold(m.read(m.counts(client, session))).Rev
	})
	if err != nil {
		if !callerDeadline.IsZero() && deadlineExpired(mono, callerDeadline) {
			return fromReplay, os.ErrDeadlineExceeded
		}
		return fromReplay, err
	}
	if rev == fromReplay {
		return fromReplay, os.ErrDeadlineExceeded
	}
	return rev, nil
}

func (m fileMemory) underLock(f func()) error {
	return m.underLockMode(acquireOnly(hookLockBudget), f)
}

func (m fileMemory) underLockMode(mode lockHoldMode, f func()) error {
	unlock, err := m.lockAcquire(mode)
	if err != nil {
		return err
	}
	defer unlock()
	f()
	return nil
}

// updateAttention uses acquireOnly(hookLockBudget) (v0.1.15 semantics, no hold deadline).
func (m fileMemory) updateAttention(client, session string, f func(*toldState) bool) error {
	return m.updateAttentionDeadline(client, session, time.Time{}, f)
}

func (m fileMemory) updateAttentionDeadline(client, session string, callerDeadline time.Time, f func(*toldState) bool) error {
	mono := m.monoClock()
	// The directory is protected before the lock: on Windows that costs time in proportion to the
	// files in it, and the lock is held only for a few small reads and writes.
	if err := m.directoryDeadline(mono, callerDeadline); err != nil {
		return err
	}
	// Creating and protecting the temporary file does not depend on the told state.
	// Leave the read, decision and publication in one hold.
	tmp, prepErr := prepareSessionFileDeadline(m.dir, "", m.restrict, mono, callerDeadline)
	if errors.Is(prepErr, os.ErrDeadlineExceeded) {
		return prepErr
	}
	defer func() {
		if tmp != "" && !deadlineExpired(mono, callerDeadline) {
			_ = removeSessionFile(tmp)
		}
	}()
	mode := acquireOnly(hookLockBudget)
	if !callerDeadline.IsZero() {
		mode = m.fullHold(callerDeadline)
	}
	unlock, err := m.lockAcquire(mode)
	if err != nil {
		if !callerDeadline.IsZero() && deadlineExpired(mono, callerDeadline) {
			return os.ErrDeadlineExceeded
		}
		return err
	}
	defer unlock()
	if deadlineExpired(mono, callerDeadline) {
		return os.ErrDeadlineExceeded
	}
	path := m.counts(client, session)
	raw := readSessionText(path)
	if deadlineExpired(mono, callerDeadline) {
		return os.ErrDeadlineExceeded
	}
	first, _, _ := strings.Cut(raw, "\n")
	t := parseTold(first)
	if !f(&t) {
		return nil
	}
	line := t.line()
	if raw == line+"\n" {
		if deadlineExpired(mono, callerDeadline) {
			return os.ErrDeadlineExceeded
		}
		if m.refreshAttention(path, line+"\n", callerDeadline) {
			return nil
		}
	}
	if prepErr != nil {
		return prepErr
	}
	if callerDeadline.IsZero() {
		return m.replacePrepared(&tmp, path, line)
	}
	// Writing the temp and replacing the destination share one 50 ms budget.
	return m.replacePreparedDeadline(&tmp, path, line, m.lockBudgetDeadline(callerDeadline))
}

// forgetAttention uses acquireOnly(hookLockBudget) (v0.1.15 semantics, no hold deadline).
func (m fileMemory) forgetAttention(client, session string) error {
	unlock, err := m.lockAcquire(acquireOnly(hookLockBudget))
	if err != nil {
		return err
	}
	defer unlock()
	_ = removeSessionFile(m.counts(client, session))
	return nil
}

// wakeMemory marks a session's wake consumed by the prompt hook of the wake's own turn (ADR 017,
// decision 3).
type wakeMemory interface {
	consumeWake(client, session, prompt string) error
}

// wakeVersion is the wake file's format. The hook leaves a file of another version as it is.
const wakeVersion = 1

// wakeDir holds the wake files, apart from the files pruning reads. Nothing removes a wake file,
// because its spent slots must outlast mail nobody fetches (ADR 017, decision 3), and no hook
// lists this directory. On Windows a write protects the sessions directory, and Windows applies
// that to every file below it that inherits it: beside 20,000 wake files a told-state write took
// 2.2 s when the wake directory inherited and 1.9 ms when it had protection of its own. The
// planned runner must therefore make this directory with protection of its own.
const wakeDir = "wake"

// wakePath is a session's wake file. The planned runner in iris mcp will write its attempts.
func (m fileMemory) wakePath(client, session string) string {
	return filepath.Join(m.dir, wakeDir, filepath.Base(m.name(client, session)))
}

// wakeDoc is a wake file as a hook sees it. The planned runner owns every field; a hook sets only
// an attempt's consumed_ms, drops a long-consumed attempt's token, message and answer, and keeps
// everything else exactly as it finds it.
type wakeDoc struct {
	fields   map[string]json.RawMessage
	attempts []map[string]json.RawMessage
}

// readWake reads a wake file of this version, or reports that there is none it can use.
func readWake(path string) (wakeDoc, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return wakeDoc{}, false
	}
	var d wakeDoc
	var version int
	if json.Unmarshal(raw, &d.fields) != nil || json.Unmarshal(d.fields["version"], &version) != nil || version != wakeVersion ||
		json.Unmarshal(d.fields["attempts"], &d.attempts) != nil {
		return wakeDoc{}, false
	}
	return d, true
}

// encode writes the document back. Every value came from Unmarshal or is a number, so Marshal
// cannot fail.
func (d wakeDoc) encode() string {
	d.fields["attempts"], _ = json.Marshal(d.attempts)
	body, _ := json.Marshal(d.fields)
	return string(body)
}

func attemptText(a map[string]json.RawMessage, key string) string {
	var s string
	_ = json.Unmarshal(a[key], &s)
	return s
}

func attemptTime(a map[string]json.RawMessage, key string) int64 {
	var n int64
	_ = json.Unmarshal(a[key], &n)
	return n
}

// awaits says whether prompt is the whole message of the newest attempt, byte for byte, and that
// attempt is not consumed yet. It checks only the newest, the only one that can be outstanding
// once the planned runner writes an attempt only when none is outstanding (ADR 017, decision 3).
func (d wakeDoc) awaits(prompt string) bool {
	if len(d.attempts) == 0 {
		return false
	}
	newest := d.attempts[len(d.attempts)-1]
	message := attemptText(newest, "message")
	return message != "" && message == prompt && attemptTime(newest, "consumed_ms") == 0
}

// consumeWake marks the newest attempt consumed when prompt is its whole message: the prompt
// hook of the wake's own turn. A prompt that differs from the whole message, even by one byte,
// matches nothing, and so does one that only contains the token. The match routes and does not
// authenticate: a person who typed the exact message would consume the wake too (ADR 017).
// Without a wake file it does nothing and takes no lock. Any other prompt takes the lock for one
// read of the wake file; only a match protects the directory and prepares its temporary file
// outside the lock, then takes the lock again to read and write. With a wake file it cannot read,
// it does nothing. Uses acquireOnly(hookLockBudget) per phase (v0.1.15 semantics, no hold deadline).
func (m fileMemory) consumeWake(client, session, prompt string) error {
	path := m.wakePath(client, session)
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	match := false
	if err := m.underLock(func() {
		d, ok := readWake(path)
		match = ok && d.awaits(prompt)
	}); err != nil || !match {
		return err
	}
	// Protect the directory and prepare the temporary file before taking the lock.
	if err := m.directory(); err != nil {
		return err
	}
	tmp, err := prepareSessionFile(m.dir, "", m.restrict)
	if err != nil {
		return err
	}
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()
	unlock, err := m.lockAcquire(acquireOnly(hookLockBudget))
	if err != nil {
		return err
	}
	defer unlock()
	d, ok := readWake(path)
	if !ok || !d.awaits(prompt) {
		return nil // the file is unusable now or no longer awaits this prompt
	}
	now := m.clock()()
	d.attempts[len(d.attempts)-1]["consumed_ms"] = json.RawMessage(strconv.FormatInt(now.UnixMilli(), 10))
	d.forget(now.Add(-memoryAge))
	return m.replacePrepared(&tmp, path, d.encode())
}

// forget drops the token, message and answer of every attempt consumed before cutoff. That is all
// that goes when a wake file is written: the attempts and everything else in it stay.
func (d wakeDoc) forget(cutoff time.Time) {
	for _, a := range d.attempts {
		if consumed := attemptTime(a, "consumed_ms"); consumed != 0 && consumed < cutoff.UnixMilli() {
			delete(a, "token")
			delete(a, "message")
			delete(a, "answer")
			delete(a, "scan")
		}
	}
}

// directory makes the sessions directory and protects it.
func (m fileMemory) directory() error {
	return m.directoryDeadline(nil, time.Time{})
}

func (m fileMemory) directoryDeadline(mono func() time.Time, deadline time.Time) error {
	if deadlineExpired(mono, deadline) {
		return os.ErrDeadlineExceeded
	}
	if err := mkdirSessionDir(m.dir, 0o700); err != nil {
		return err
	}
	if deadlineExpired(mono, deadline) {
		return os.ErrDeadlineExceeded
	}
	return m.restrict(m.dir)
}

// write replaces a file whole, by a protected temporary file and a rename, so a reader sees the
// old content or the new and never part of either. It protects the directory first.
func (m fileMemory) write(path, body string) error {
	if err := m.directory(); err != nil {
		return err
	}
	return m.replace(path, body)
}

// replacePrepared writes body into a temporary file already prepared outside the lock and
// publishes it onto path. On success it clears *tmp so the caller's deferred removal skips it.
func (m fileMemory) replacePrepared(tmp *string, path, body string) error {
	return m.replacePreparedDeadline(tmp, path, body, time.Time{})
}

func (m fileMemory) replacePreparedDeadline(tmp *string, path, body string, deadline time.Time) error {
	mono := m.monoClock()
	if err := writePreparedSessionFileDeadline(*tmp, body, mono, deadline); err != nil {
		return err
	}
	// Writers without a hold deadline keep a fresh retry budget for the rename.
	if deadline.IsZero() {
		deadline = m.lockBudgetDeadline(deadline)
	}
	if err := replaceSessionFileDeadline(*tmp, path, deadline, true, mono, m.pause); err != nil {
		return err
	}
	*tmp = ""
	return nil
}

// replace is write in a directory already made and protected, for a caller that protected it
// before taking the lock. Uses v0.1.15's fresh per-rename retry budget (zero hold deadline).
func (m fileMemory) replace(path, body string) error {
	return m.replaceDeadline(path, body, time.Time{})
}

func (m fileMemory) replaceDeadline(path, body string, deadline time.Time) error {
	mono := m.monoClock()
	tmp, err := prepareSessionFileDeadline(m.dir, body, m.restrict, mono, deadline)
	if err != nil {
		return err
	}
	err = replaceSessionFileDeadline(tmp, path, deadline, true, mono, m.pause)
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// pruneLimit bounds the number of entries one pruning rechecks and removes under the lock.
// Removing two thousand stale files held it for 305 ms on Windows and 9 ms on Linux, about
// 0.15 ms a file on Windows, against another hook's 50 ms budget. What is left goes at later
// session starts.
const pruneLimit = 64

// prune removes up to pruneLimit stale entries. It never removes the lock or the wake files
// (ADR 017, decision 3). It lists the entries before it takes the lock, and judges each stale
// one again under it, since a hook may have written it meanwhile, so the lock is held only for
// rechecks and removals. Uses acquireOnly(hookLockBudget) under v0.1.15/OFF semantics.
func (m fileMemory) prune() error {
	return m.pruneWithSuccession(time.Time{}, false, nil)
}

func (m fileMemory) pruneWithSuccession(callerDeadline time.Time, successionEnabled bool, observe func(string)) error {
	// What the directory cannot list, prune cannot judge, so it keeps it.
	entries, _ := os.ReadDir(m.dir)
	now := m.clock()()
	cutoff, tempCutoff := now.Add(-memoryAge), now.Add(-time.Hour)
	type candidate struct {
		path        string
		cutoff      time.Time
		ownerExited func() bool
	}
	var stale []candidate
	for _, e := range entries {
		if len(stale) == pruneLimit {
			break
		}
		if e.Name() == sessionsLock || e.Name() == wakeDir {
			continue
		}
		entryCutoff, ownerExited := sessionPrunePolicy(e.Name(), cutoff, tempCutoff)
		if info, err := e.Info(); err == nil && info.ModTime().Before(entryCutoff) {
			stale = append(stale, candidate{filepath.Join(m.dir, e.Name()), entryCutoff, ownerExited})
		}
	}
	if len(stale) == 0 {
		return nil
	}
	// ADR 039 fullHold covers succession-evidence pruning when session_succession is ON;
	// when OFF, keep v0.1.15's acquisition-only budget so pruning all pruneLimit entries completes.
	mode := m.lockModeForSuccession(callerDeadline, successionEnabled)
	holdDeadline := mode.holdDeadline
	mono := m.monoClock()
	unlock, err := m.lockAcquire(mode)
	if err != nil {
		return err
	}
	defer unlock()
	for _, entry := range stale {
		if deadlineExpired(mono, holdDeadline) {
			return nil
		}
		path := entry.path
		if strings.HasSuffix(path, ".ended") {
			ended, expired, markerErr := m.readEndMarkerDeadline(path, holdDeadline)
			if errors.Is(markerErr, os.ErrDeadlineExceeded) {
				return nil
			}
			if markerErr != nil {
				// ADR 039 keeps a damaged end marker in place and observes it for doctor.
				if observe != nil {
					observe(damagedGenerationObservation(path))
				}
				continue
			}
			if ended > 0 && expired {
				_, _ = m.cleanupExpiredEnd(strings.TrimSuffix(path, ".ended"), ended, holdDeadline, successionEnabled)
			}
			continue
		}
		if isExecutionFile(path) {
			prefix := strings.TrimSuffix(path, ".execution")
			if hinfo, herr := lstatSessionFile(prefix); herr == nil && !hinfo.ModTime().Before(cutoff) {
				continue
			}
			if _, eerr := lstatSessionFile(prefix + ".ended"); eerr == nil {
				continue
			}
		}
		if info, err := lstatSessionFile(path); err == nil && info.ModTime().Before(entry.cutoff) {
			if entry.ownerExited != nil {
				if deadlineExpired(mono, holdDeadline) {
					return nil
				}
				if !entry.ownerExited() {
					continue
				}
			}
			if deadlineExpired(mono, holdDeadline) {
				return nil
			}
			_ = removeSessionFile(path)
		}
	}
	return nil
}

// memory returns the Runner's Memory, or one beside the token used for this
// invocation's hub requests. Replacing client.json cannot move the local proof
// while the requests still use the previous profile.
func (r Runner) memory() Memory {
	if r.Memory != nil {
		return r.Memory
	}
	token, err := r.tokenPath()
	if err != nil || token == "" {
		return nil
	}
	return fileMemory{dir: filepath.Join(filepath.Dir(token), "sessions"), now: time.Now, mono: r.lockClock, restrict: config.OwnerOnly, timings: r.timings}
}
