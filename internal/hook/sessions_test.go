package hook

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

func TestSessionsUsesTheHooksPathsWithoutReadingTheToken(t *testing.T) {
	parent := t.TempDir()
	// A directory in place of a token cannot be read as a credential. Construction only uses
	// its path, so it works equally for a token that has not been written yet.
	token := filepath.Join(parent, "token")
	if err := os.Mkdir(token, 0o700); err != nil {
		t.Fatal(err)
	}
	s := NewSessions(token)
	if got, want := s.Dir(), filepath.Join(parent, "sessions"); got != want {
		t.Fatalf("session directory = %q, want %q", got, want)
	}
	if _, err := os.Stat(s.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("construction created session files: %v", err)
	}
	want := filepath.Join(s.Dir(), "wake", "11f83d32883e99de36088c8bc97e00eb")
	if got := s.WakePath("codex", "session"); got != want || got != s.memory.wakePath("codex", "session") {
		t.Fatalf("wake path = %q, want %q", got, want)
	}
	if s.WakePath("claude", "session") == want || s.WakePath("codex", "another") == want {
		t.Fatal("different clients or sessions share a wake file")
	}
	if WakeVersion != 1 || SecondNoteAfter != 10*time.Minute {
		t.Fatal("the shared constants diverge from the hook format or second-note wait")
	}
}

func TestSessionsBudgetClockIsTheEvidenceDeadline(t *testing.T) {
	token := filepath.Join(t.TempDir(), "hub.token")
	// The sessions directory is never created. An expired deadline returns before the
	// stat, and a missing directory is an absent snapshot with no lock, so neither
	// result waits on hookLockBudget or on how fast the disk answers.
	frozen := time.Unix(1_700_000_000, 0)
	s := NewTestSessions(token, func() time.Time { return frozen }, nil)
	if _, err := s.InspectEvidence("claude", "s", frozen, true, false); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("pinned clock at the deadline = %v, want i/o timeout", err)
	}
	// Strictly after the pinned clock and strictly before the wall clock.
	deadline := frozen.Add(time.Second)
	if !frozen.Before(deadline) || !deadline.Before(time.Now()) {
		t.Fatalf("deadline %s is not between the pinned clock and the wall clock", deadline)
	}
	snap, err := s.InspectEvidence("claude", "s", deadline, true, false)
	if err != nil || snap.Generation != 0 || snap.GenerationState != sessionproof.FileAbsent || snap.EndedState != sessionproof.FileAbsent || snap.RecordState != sessionproof.FileAbsent {
		t.Fatalf("pinned clock before the deadline = (%+v, %v), want an absent snapshot", snap, err)
	}
	// A Sessions built with nothing set measures the same deadline on time.Now, which is
	// already past it, so the outcome changes without writing the clock on a live value.
	cleared := NewSessions(token)
	if _, err := cleared.InspectEvidence("claude", "s", deadline, true, false); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("unset clock at a deadline already past the wall clock = %v, want i/o timeout", err)
	}
	if _, statErr := os.Stat(s.Dir()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("evidence inspection created the sessions directory: %v", statErr)
	}
}

func TestSessionsLockPauseObservesAContendedWaiter(t *testing.T) {
	frozen := time.Unix(1_800_000_000, 0).UTC()
	paused := make(chan struct{})
	proceed := make(chan struct{})
	var pauseOnce sync.Once
	s := NewTestSessions(filepath.Join(t.TempDir(), "hub.token"), func() time.Time { return frozen }, nil)
	s.SetLockPause(func(delay time.Duration) {
		pauseOnce.Do(func() { close(paused) })
		<-proceed
		frozen = frozen.Add(delay)
	})
	if err := s.Protect(); err != nil {
		t.Fatal(err)
	}
	unlock, err := s.Lock(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() {
		unlock()
		close(proceed)
	})
	defer release()
	done := make(chan error, 1)
	go func() {
		release, lockErr := s.Lock(time.Second)
		if lockErr == nil {
			release()
		}
		done <- lockErr
	}()
	select {
	case <-paused:
	case err := <-done:
		t.Fatalf("the waiter finished before pausing on the contended lock: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("the waiter acquired the lock while the first hold was open: %v", err)
	default:
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSessionsRecordWaitBlocksUntilTheObservationIsWritten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testSessionsRecordWaitBlocksUntilTheObservationIsWritten(t)
	})
}

func testSessionsRecordWaitBlocksUntilTheObservationIsWritten(t *testing.T) {
	token := filepath.Join(t.TempDir(), "hub.token")
	started := make(chan struct{})
	release := make(chan struct{})
	var opened sync.Once
	var unblock sync.Once
	releaseWrite := func() { unblock.Do(func() { close(release) }) }
	s := newTestSessionsOpen(token, nil, func(time.Duration) <-chan time.Time { return nil }, func(path string, flag int, perm os.FileMode) (logFile, error) {
		if strings.HasSuffix(path, "hook-observed.log") {
			opened.Do(func() {
				close(started)
				<-release
			})
		}
		return openFailureLog(path, flag, perm)
	})
	if err := s.Protect(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ObserveRefusal("claude", "native", ".execution", true)
	}()
	t.Cleanup(func() {
		releaseWrite()
		<-done
	})
	select {
	case <-started:
	case <-done:
		t.Fatal("ObserveRefusal returned before its observation file was opened")
	}
	select {
	case <-done:
		t.Fatal("ObserveRefusal returned while its observation write was still blocked")
	default:
	}
	// The nil wait ignores failureLogBudget. Advance that budget on the virtual
	// clock while the write is still blocked. A recorder that returned when the
	// budget elapsed would close done before this select finishes.
	select {
	case <-done:
		t.Fatal("ObserveRefusal returned when the failure-log budget elapsed")
	case <-time.After(failureLogBudget + 100*time.Millisecond):
	}
	releaseWrite()
	<-done
	notes, err := ReadRecentObservations(token, 10)
	want := DamagedGenerationProof + " at " + s.memory.name("claude", "native") + ".execution"
	if err != nil || len(notes) != 1 || notes[0].Error != want || notes[0].Client != "claude" || notes[0].Event != "bind" {
		t.Fatalf("observations = %+v, %v; want %q", notes, err, want)
	}
}

func TestReadGenerationForDoctorUsesTheHookMarkerRules(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.ended")
	if err := os.WriteFile(valid, []byte("4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	malformed := filepath.Join(dir, "malformed.ended")
	if err := os.WriteFile(malformed, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(dir, "directory.ended")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(dir, "dangling.ended")
	symlinkToMissing(t, dangling)
	for _, tc := range []struct {
		name       string
		path       string
		generation int
		damaged    bool
	}{
		{name: "positive generation", path: valid, generation: 4},
		{name: "absent", path: filepath.Join(dir, "absent.ended")},
		{name: "malformed", path: malformed, damaged: true},
		{name: "directory", path: directory, damaged: true},
		{name: "dangling link", path: dangling, damaged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			generation, err := ReadGeneration(tc.path)
			if generation != tc.generation || errors.Is(err, ErrInvalidGeneration) != tc.damaged {
				t.Fatalf("ReadGeneration() = %d, %v; want %d, damaged=%v", generation, err, tc.generation, tc.damaged)
			}
		})
	}
}

func newSessions(t *testing.T) *Sessions {
	t.Helper()
	s := NewSessions(filepath.Join(t.TempDir(), "hub.token"))
	if err := s.Protect(); err != nil {
		t.Fatal(err)
	}
	return s
}

func sessionTold(t *testing.T, s *Sessions) ToldSnapshot {
	t.Helper()
	unlock, err := s.Lock(hookLockBudget)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	snapshot, err := s.Told("codex", "session")
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func writeSessionTold(t *testing.T, s *Sessions, raw string) {
	t.Helper()
	unlock, err := s.Lock(hookLockBudget)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := os.WriteFile(s.memory.counts("codex", "session"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSessionsToldPreservesTheCompleteReadAndCurrentParsing(t *testing.T) {
	for name, tc := range map[string]struct {
		raw      string
		identity hubclient.Identity
		at, rev  int64
		twice    bool
	}{
		"empty":         {identity: hubclient.Identity{Known: true}},
		"legacy counts": {raw: "3 4 1 2\n", identity: hubclient.Identity{Known: true}},
		"no identity":   {raw: "3 4 1 2 - 0 0 0 8\n", identity: hubclient.Identity{Known: true}, rev: 8},
		"first line only": {
			raw:      " 1 2 3 4 73747265616d 10 20 1 30 \r\n0 0 0 0 6f74686572 100 200 0 300\n",
			identity: hubclient.Identity{Known: true, Pending: true, Stream: "stream", Cursor: 10}, at: 20, rev: 30, twice: true,
		},
		"damage is per field": {
			raw:      "bad 4 no 2 zz 10 junk 1 9\n",
			identity: hubclient.Identity{Known: true, Cursor: 10}, rev: 9, twice: true,
		},
		"partial hex and negative values": {
			raw:      "0 0 0 0 7367zz -2 -3 2 -4 ignored extra fields",
			identity: hubclient.Identity{Known: true, Pending: true, Stream: "sg", Cursor: -2}, at: -3, rev: -4,
		},
		"a later identity is not the first line": {
			raw: "\n0 0 0 0 73747265616d 10 20 1 30\n", identity: hubclient.Identity{Known: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSessions(t)
			writeSessionTold(t, s, tc.raw)
			got := sessionTold(t, s)
			want := ToldSnapshot{Present: true, Raw: tc.raw, Identity: tc.identity, ToldMS: tc.at, Twice: tc.twice, Revision: tc.rev}
			if got != want {
				t.Fatalf("snapshot = %#v, want %#v", got, want)
			}
			if raw, err := os.ReadFile(s.memory.counts("codex", "session")); err != nil || string(raw) != tc.raw {
				t.Fatalf("reading changed the told state: %q, %v", raw, err)
			}
		})
	}
}

func TestSessionsToldObservesPresenceAndSameRevisionChanges(t *testing.T) {
	s := newSessions(t)
	missing := sessionTold(t, s)
	if missing != (ToldSnapshot{}) {
		t.Fatalf("a missing file has told state: %#v", missing)
	}
	writeSessionTold(t, s, "")
	empty := sessionTold(t, s)
	if !empty.Present || empty.Raw != missing.Raw || empty == missing {
		t.Fatalf("empty and missing files cannot be distinguished: %#v, %#v", empty, missing)
	}
	first := "0 0 0 0 73747265616d 9 100 0 7\n"
	writeSessionTold(t, s, first)
	before := sessionTold(t, s)
	writeSessionTold(t, s, "0 0 0 0 73747265616d 9 100 1 7\n")
	twice := sessionTold(t, s)
	if before == twice || before.Revision != twice.Revision || !twice.Twice {
		t.Fatalf("a second telling at the same revision was missed: %#v, %#v", before, twice)
	}
	unlock, err := s.Lock(hookLockBudget)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Remove(s.memory.counts("codex", "session"))
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if pruned := sessionTold(t, s); pruned != missing {
		t.Fatalf("a pruned file still has told state: %#v", pruned)
	}
	writeSessionTold(t, s, "0 0 0 0 73747265616d 9 200 0 7\n")
	recreated := sessionTold(t, s)
	if before == recreated || before.Revision != recreated.Revision || recreated.ToldMS != 200 {
		t.Fatalf("a recreated file reusing the revision was missed: %#v, %#v", before, recreated)
	}
	// Details after the first line are not parsed, but still participate in snapshot equality.
	writeSessionTold(t, s, first+"additional detail\x00\n")
	detail := sessionTold(t, s)
	if before == detail || before.Identity != detail.Identity || before.Revision != detail.Revision || before.ToldMS != detail.ToldMS {
		t.Fatalf("complete bytes did not retain unparsed changes: %#v, %#v", before, detail)
	}
}

func TestSessionsToldReturnsReadErrorsWithoutFreshAllowance(t *testing.T) {
	s := newSessions(t)
	path := s.memory.counts("codex", "session")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := s.Lock(hookLockBudget)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	snapshot, err := s.Told("codex", "session")
	var readErr *os.PathError
	if !errors.As(err, &readErr) || readErr.Path != path || snapshot != (ToldSnapshot{}) {
		t.Fatalf("an unreadable told file became fresh state: %#v, %v", snapshot, err)
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		t.Fatalf("the unreadable told path changed: %v, %v", info, err)
	}
}

func TestSessionsProtectAndLockKeepDirectoryProtectionOutsideTheLock(t *testing.T) {
	s := NewSessions(filepath.Join(t.TempDir(), "hub.token"))
	protected := 0
	s.memory.restrict = func(path string) error {
		if path != s.Dir() {
			t.Fatalf("protected %q, want sessions directory", path)
		}
		protected++
		// Taking the same lock while protection runs proves Protect does not hold it.
		unlock, err := s.Lock(0)
		if err != nil {
			return err
		}
		unlock()
		return config.OwnerOnly(path)
	}
	if err := s.Protect(); err != nil || protected != 1 {
		t.Fatalf("directory protection held the shared lock: %v, calls %d", err, protected)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(s.Dir()); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("session directory permissions: %v, %v", info, err)
		}
	}
	unlock, err := s.Lock(hookLockBudget)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if protected != 1 {
		t.Fatal("locking an existing directory reapplied its recursive protection")
	}
}

const sessionsLockTimeoutTestBudget = 100 * time.Millisecond

func assertSessionsLockTimedOut(t *testing.T, err error, elapsed time.Duration) {
	t.Helper()
	minimum := sessionsLockTimeoutTestBudget
	if runtime.GOOS == "windows" {
		// The native wait rounds down to milliseconds and may expire a clock tick early.
		minimum -= 20 * time.Millisecond
	}
	// A busy machine can wake the test late, so the upper limit only tells a wait that ended from
	// one that hangs.
	maximum := sessionsLockTimeoutTestBudget + 10*time.Second
	if !errors.Is(err, ErrSessionsLocked) || elapsed < minimum || elapsed > maximum {
		t.Fatalf("held sessions lock returned %v after %s, want timeout in [%s, %s]", err, elapsed, minimum, maximum)
	}
}

func TestSessionsLockSharesTheStableHookLockAndBudget(t *testing.T) {
	s := newSessions(t)
	unlock, err := s.Lock(hookLockBudget)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(filepath.Join(s.Dir(), sessionsLock))
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	started := time.Now()
	other, err := s.memory.lock(sessionsLockTimeoutTestBudget)
	elapsed := time.Since(started)
	if err == nil {
		other()
	}
	unlock()
	assertSessionsLockTimedOut(t, err, elapsed)
	// Reverse the callers: an existing hook lock must also hold the exported API off.
	held, err := s.memory.lock(hookLockBudget)
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := s.Lock(0)
	if err == nil {
		blocked()
	}
	held()
	if !errors.Is(err, failSessionsLock) {
		t.Fatalf("the exported API ignored a hook's lock: %v", err)
	}
	again, err := s.Lock(0)
	if err != nil {
		t.Fatalf("a released lock could not be retaken: %v", err)
	}
	again()
	after, err := os.Stat(filepath.Join(s.Dir(), sessionsLock))
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("locking replaced the stable lock file: %v", err)
	}
}

func TestSessionsReturnsProtectionAndLockErrors(t *testing.T) {
	s := NewSessions(filepath.Join(t.TempDir(), "hub.token"))
	refused := errors.New("protection refused")
	s.memory.restrict = func(string) error { return refused }
	if err := s.Protect(); !errors.Is(err, refused) {
		t.Fatalf("protection failure was hidden: %v", err)
	}
	// Lock also protects a directory when it must create one; this remains best effort within
	// the existing hook contract rather than creating an unprotected lock directory.
	s = NewSessions(filepath.Join(t.TempDir(), "hub.token"))
	s.memory.restrict = func(string) error { return refused }
	if unlock, err := s.Lock(hookLockBudget); !errors.Is(err, refused) || unlock != nil {
		t.Fatalf("lock creation hid a protection failure: %v", err)
	}
	s = newSessions(t)
	if err := os.Mkdir(filepath.Join(s.Dir(), sessionsLock), 0o700); err != nil {
		t.Fatal(err)
	}
	if unlock, err := s.Lock(hookLockBudget); err == nil || unlock != nil || errors.Is(err, failSessionsLock) {
		t.Fatalf("an unusable lock path became a timeout or lock: %v", err)
	}
	parent := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s = NewSessions(filepath.Join(parent, "hub.token"))
	if err := s.Protect(); err == nil {
		t.Fatal("a sessions directory under a regular file was protected")
	}
}

func TestSessionsLockRefusesProtectionFailureAndClosesTheFile(t *testing.T) {
	s := newSessions(t)
	original := protectSessionsLock
	t.Cleanup(func() { protectSessionsLock = original })
	refused := errors.New("lock permissions refused")
	var opened *os.File
	protectSessionsLock = func(f *os.File) error {
		opened = f
		return refused
	}
	if unlock, err := s.Lock(hookLockBudget); !errors.Is(err, refused) || unlock != nil {
		t.Fatalf("failed lock protection was hidden: %v", err)
	}
	if opened == nil {
		t.Fatal("the lock file was not opened before protection")
	}
	// Fd returns this sentinel after Close on every platform. Stat's failure varies: Windows
	// can report an invalid handle instead of wrapping os.ErrClosed.
	if fd := opened.Fd(); fd != ^uintptr(0) {
		t.Fatalf("the refused lock descriptor leaked: %v", fd)
	}
	if _, err := opened.Stat(); err == nil {
		t.Fatal("the refused lock file remained usable after protection failed")
	}
	protectSessionsLock = original
	unlock, err := s.Lock(hookLockBudget)
	if err != nil {
		t.Fatalf("the refused lock did not recover when protection recovered: %v", err)
	}
	unlock()
}

func TestSessionsWakePathKeepsReservationFieldsThroughHookConsumption(t *testing.T) {
	s := newSessions(t)
	const body = `{"version":1,"client":"codex","mark":{"stream":"stream","cursor":5},"attempts":[` +
		`{"id":"old","kind":"queue","slot":0,"token":"old-token","message":"old prompt","answer":"submitted","consumed_ms":1,"extra":{"detail":true}},` +
		`{"id":"current","kind":"queue","slot":1,"token":"current-token","message":"current prompt","written_ms":200,"extra":[1,2,3]}],"extra":"envelope"}`
	writeWake(t, s.memory, "codex", "session", body)
	s.memory.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	if err := s.memory.consumeWake("codex", "session", "current prompt"); err != nil {
		t.Fatal(err)
	}
	doc := wakeOf(t, s.memory, "session")
	attempts := doc["attempts"].([]any)
	old, current := attempts[0].(map[string]any), attempts[1].(map[string]any)
	if old["id"] != "old" || old["kind"] != "queue" || old["slot"] != float64(0) || old["consumed_ms"] != float64(1) || old["extra"] == nil {
		t.Fatalf("compaction lost the old reservation's identity or quota: %v", old)
	}
	if old["token"] != nil || old["message"] != nil || old["answer"] != nil {
		t.Fatalf("long-consumed prompt details were not compacted: %v", old)
	}
	if current["id"] != "current" || current["kind"] != "queue" || current["token"] != "current-token" || current["message"] != "current prompt" || current["extra"] == nil || current["consumed_ms"] != float64(s.memory.now().UnixMilli()) {
		t.Fatalf("consumption lost current reservation fields: %v", current)
	}
	if doc["extra"] != "envelope" || doc["mark"] == nil || doc["client"] != "codex" {
		t.Fatalf("consumption lost envelope fields: %v", doc)
	}
}
