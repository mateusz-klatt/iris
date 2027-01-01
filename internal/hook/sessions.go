package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// WakeVersion is the wake document version the prompt hook can consume.
const WakeVersion = wakeVersion

// SecondNoteAfter is the wait before the same pending attention can be announced twice.
const SecondNoteAfter = secondNoteAfter

// ErrSessionsLocked means another session-file operation held the lock past its budget.
var ErrSessionsLocked = failSessionsLock

// ErrInvalidGeneration reports that a session's generation file exists but could not be read
// or did not hold a positive integer generation.
var ErrInvalidGeneration = errors.New("invalid remembered generation")

// ReadGeneration applies the hooks' generation-file read rules without creating or changing
// anything. A missing file returns zero and nil; damage returns ErrInvalidGeneration.
func ReadGeneration(path string) (int, error) { return readGeneration(path) }

// DamagedGenerationProof is the fixed kind for observations about unreadable generation files.
const DamagedGenerationProof = "damaged generation proof"

// EndedGenerationRefused identifies a local refusal because of an end marker.
const EndedGenerationRefused = "ended generation refused"

// BindingGenerationRefused identifies a binding refusal involving the hook's live proof.
const BindingGenerationRefused = "binding generation proof refused"

func damagedGenerationObservation(path string) string { return DamagedGenerationProof + " at " + path }

// Sessions shares the hooks' session paths and lock with a wake runner. Only hooks write told
// state and consume wakes; a runner may read told state to decide whether a wake is still due.
type Sessions struct {
	memory            fileMemory
	tokenPath         string
	recordAfter       func(time.Duration) <-chan time.Time
	successionEnabled func(context.Context) bool
	parentAlive       func() bool
	// openLog opens this recorder's failure and observation logs. Nil uses the process opener.
	// It is set only while the Sessions is built, so a write cannot race the assignment.
	openLog func(string, int, os.FileMode) (logFile, error)
}

// NewSessions locates the session files beside tokenPath without reading the token or creating
// any files. It uses the same session names as the hooks. The lock budget uses time.Now, and a
// slow observation log never holds the caller past the failure-log budget.
func NewSessions(tokenPath string) *Sessions {
	return &Sessions{tokenPath: tokenPath, memory: fileMemory{
		dir: filepath.Join(filepath.Dir(tokenPath), "sessions"), now: time.Now, restrict: config.OwnerOnly,
	}}
}

// NewTestSessions is NewSessions with the evidence clock and the observation-log wait fixed
// before the value is shared. A nil clock is time.Now. A nil record wait is the failure-log
// budget, the same defaults NewSessions leaves unset. The deadline still bounds retries and
// waits measured on the clock (ADR 039).
func NewTestSessions(tokenPath string, clock func() time.Time, recordWait func(time.Duration) <-chan time.Time) *Sessions {
	s := NewSessions(tokenPath)
	s.memory.mono = clock
	s.recordAfter = recordWait
	return s
}

// HookMemory is the session memory a hook Runner uses, on this value's directory and clock, so a
// test in another package can run a hook with its evidence clock fixed.
func (s *Sessions) HookMemory() Memory { return s.memory }

// newTestSessionsOpen is NewTestSessions with the log opener fixed before the value is shared.
func newTestSessionsOpen(tokenPath string, clock func() time.Time, recordWait func(time.Duration) <-chan time.Time, openLog func(string, int, os.FileMode) (logFile, error)) *Sessions {
	s := NewTestSessions(tokenPath, clock, recordWait)
	s.openLog = openLog
	return s
}

// SetPublicationGuards installs the rechecks AdvanceShimEvidence repeats under the
// sessions lock. A nil guard fails closed: succession that cannot be confirmed still
// on, or a parent that cannot be confirmed alive, does not publish a successor.
func (s *Sessions) SetPublicationGuards(enabled func(context.Context) bool, parentAlive func() bool) {
	s.successionEnabled = enabled
	s.parentAlive = parentAlive
}

// SetLockPause sets the pause between attempts to take the shared sessions lock.
// A nil pause restores time.Sleep. Tests use it to observe a caller that is waiting
// while another hold is still open; production leaves it unset.
func (s *Sessions) SetLockPause(pause func(time.Duration)) {
	s.memory.pause = pause
}

// Dir returns the sessions directory containing the shared stable .lock file.
func (s *Sessions) Dir() string { return s.memory.dir }

// WakePath returns the wake document path for this client and session.
func (s *Sessions) WakePath(client, session string) string { return s.memory.wakePath(client, session) }

// Protect creates and protects the sessions directory using the hooks' protection. Call it
// before Lock: on Windows protecting a directory can also visit the files below it.
func (s *Sessions) Protect() error { return s.memory.directory() }

// Lock takes the hooks' shared sessions lock within budget. A caller must protect directories
// before locking and release the lock before directory protection, network calls or commands.
func (s *Sessions) Lock(budget time.Duration) (unlock func(), err error) {
	return s.memory.lock(budget)
}

// ToldSnapshot preserves a told file's complete bytes and presence alongside the parsed told
// identity. Comparing both detects changes that reuse a revision, including empty-file changes.
type ToldSnapshot struct {
	Present  bool
	Raw      string
	Identity hubclient.Identity
	ToldMS   int64
	Twice    bool
	Revision int64
}

// Told reads a told snapshot while the caller holds Lock. Only a missing file is fresh state;
// other read errors refuse the snapshot. Parsing uses the same first-line format as the hooks,
// from these exact bytes, and never changes the told file.
func (s *Sessions) Told(client, session string) (ToldSnapshot, error) {
	raw, err := os.ReadFile(s.memory.counts(client, session))
	if errors.Is(err, os.ErrNotExist) {
		return ToldSnapshot{}, nil
	}
	if err != nil {
		return ToldSnapshot{}, err
	}
	first, _, _ := strings.Cut(string(raw), "\n")
	told := parseTold(strings.TrimSpace(first))
	return ToldSnapshot{
		Present: true, Raw: string(raw),
		Identity: hubclient.Identity{Known: true, Pending: told.Stream != "", Stream: told.Stream, Cursor: told.Cursor},
		ToldMS:   told.At, Twice: told.Twice, Revision: told.Rev,
	}, nil
}

// RecallGeneration reads the generation last remembered by a hook for client and session,
// without creating any directory or file. A missing entry reports present=false and nil error;
// a readable entry holding a positive integer reports (gen, true, nil); any other read error
// or malformed content reports present=true and ErrInvalidGeneration.
func (s *Sessions) RecallGeneration(client, session string) (int, bool, error) {
	if client == "" || session == "" {
		return 0, false, nil
	}
	generation, err := readGeneration(s.memory.name(client, session))
	return generation, generation > 0 || err != nil, err
}

// RecallBindingGeneration returns live proof and the last recorded end separately. A zero
// value means that file was absent. Damage to either file is recorded for doctor.
func (s *Sessions) RecallBindingGeneration(client, session string) (generation, endedThrough int, err error) {
	generation, endedThrough, path, err := s.bindingGeneration(client, session)
	if err != nil {
		s.observeBinding(client, damagedGenerationObservation(path))
	}
	return generation, endedThrough, err
}

// PeekBindingGeneration is RecallBindingGeneration for a caller that must leave nothing behind, whatever
// it finds (ADR 057). Damage is an error here too, and the next ordinary call records it.
func (s *Sessions) PeekBindingGeneration(client, session string) (generation, endedThrough int, err error) {
	generation, endedThrough, _, err = s.bindingGeneration(client, session)
	return generation, endedThrough, err
}

// PeekExact is PeekBindingGeneration with the exact record, for a successor that only this record stands for.
// InspectEvidence reads the same under the sessions lock. For that it can create the lock file and wait for a
// hook, and it refreshes the time of files. PeekExact does neither. So a file that a hook replaces at the same
// moment can look damaged to it. Its only error is that the deadline has passed.
func (s *Sessions) PeekExact(client, session string, deadline time.Time) (sessionproof.Snapshot, error) {
	snap, _, err := s.memory.readShimSnapshot(s.memory.name(client, session), deadline)
	if deadlineExpired(s.memory.monoClock(), deadline) {
		// A slow look at the last file can end in another error, and the parser takes that for damage.
		err = os.ErrDeadlineExceeded
	}
	return snap, err
}

// bindingGeneration reads both files of a session. With an error, path is the file that it is about.
func (s *Sessions) bindingGeneration(client, session string) (generation, endedThrough int, path string, err error) {
	if client == "" || session == "" {
		return 0, 0, "", nil
	}
	path = s.memory.name(client, session)
	generation, err = readGeneration(path)
	if err == nil {
		path += ".ended"
		endedThrough, err = readGeneration(path)
	}
	return generation, endedThrough, path, err
}

// InspectEvidence reads the session's generation, exact record, and end marker under a single
// bounded sessions lock without letting one damaged file hide confirmation of the others.
func (s *Sessions) InspectEvidence(client, session string, deadline time.Time, successionEnabled, cleanExpired bool) (sessionproof.Snapshot, error) {
	return s.memory.inspectEvidenceDeadline(client, session, deadline, successionEnabled, cleanExpired)
}

// ObserveBindingRefusal names the file that vetoed a binding or renewal in the local doctor report.
func (s *Sessions) ObserveBindingRefusal(client, session string, ended bool) {
	if ended {
		s.ObserveRefusal(client, session, ".ended", false)
		return
	}
	s.ObserveRefusal(client, session, "", false)
}

// ObserveRefusal records the session evidence file that refused binding or renewal.
func (s *Sessions) ObserveRefusal(client, session, suffix string, damaged bool) {
	path := s.memory.name(client, session) + suffix
	if damaged {
		s.observeBinding(client, damagedGenerationObservation(path))
		return
	}
	if suffix == ".ended" {
		s.observeBinding(client, endedProof(path).Error())
		return
	}
	s.observeBinding(client, BindingGenerationRefused+" at "+path)
}

func (s *Sessions) observeBinding(client, observation string) {
	env := map[string]string{"IRIS_TOKEN_FILE": s.tokenPath}
	recorder := Runner{
		ClientName: client, EventName: "bind",
		Getenv:   func(key string) string { return env[key] },
		logAfter: s.recordAfter,
		openLog:  s.openLog,
	}
	recorder.record(stageObserved, observation, nil)
}
