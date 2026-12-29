package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

func TestLockDeadlineChecksEveryStepAndCapsSleep(t *testing.T) {
	t.Run("expired before stat", func(t *testing.T) {
		clock := time.Unix(1_000, 0)
		m := fileMemory{
			dir:      filepath.Join(t.TempDir(), "sessions"),
			mono:     func() time.Time { return clock },
			restrict: config.OwnerOnly,
		}
		if _, err := m.lockDeadline(clock); !errors.Is(err, failSessionsLock) {
			t.Fatalf("lockDeadline = %v, want failSessionsLock", err)
		}
		if _, err := os.Stat(m.dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expired lockDeadline created sessions dir: %v", err)
		}
	})

	t.Run("expired after directory creation before OpenFile", func(t *testing.T) {
		clock := time.Unix(1_000, 0)
		deadline := clock.Add(10 * time.Millisecond)
		m := fileMemory{
			dir:  filepath.Join(t.TempDir(), "sessions"),
			mono: func() time.Time { return clock },
			restrict: func(p string) error {
				clock = deadline
				return config.OwnerOnly(p)
			},
		}
		if _, err := m.lockDeadline(deadline); !errors.Is(err, failSessionsLock) {
			t.Fatalf("lockDeadline after directory = %v, want failSessionsLock", err)
		}
		if _, err := os.Stat(filepath.Join(m.dir, sessionsLock)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expired lockDeadline created .lock: %v", err)
		}
	})

	t.Run("expired after a missing lock lookup prevents creation", func(t *testing.T) {
		m := newSessions(t).memory
		clock := time.Unix(1_000, 0)
		deadline := clock.Add(hookLockBudget)
		m.mono = func() time.Time { return clock }
		original := openSessionsLock
		t.Cleanup(func() { openSessionsLock = original })
		openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
			if flags&os.O_CREATE != 0 {
				t.Fatal("requested creation before checking absence or after the deadline")
			}
			clock = deadline
			return original(path, flags, perm)
		}
		if unlock, err := m.lockDeadline(deadline); unlock != nil || !errors.Is(err, failSessionsLock) {
			t.Fatalf("missing lock at deadline: %v", err)
		}
		if _, err := os.Stat(filepath.Join(m.dir, sessionsLock)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expired lock lookup created .lock: %v", err)
		}
	})

	t.Run("expired before protectSessionsLock", func(t *testing.T) {
		clock := time.Unix(1_000, 0)
		deadline := clock.Add(10 * time.Millisecond)
		m := fileMemory{
			dir:      filepath.Join(t.TempDir(), "sessions"),
			mono:     func() time.Time { return clock },
			restrict: config.OwnerOnly,
		}
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		origProtect := protectSessionsLock
		t.Cleanup(func() { protectSessionsLock = origProtect })
		protected := false
		protectSessionsLock = func(f *os.File) error {
			protected = true
			return origProtect(f)
		}
		if err := os.WriteFile(filepath.Join(m.dir, sessionsLock), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		original := openSessionsLock
		t.Cleanup(func() { openSessionsLock = original })
		openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
			if flags&os.O_CREATE != 0 {
				t.Fatal("existing lock reopened with O_CREATE")
			}
			f, err := original(path, flags, perm)
			clock = deadline
			return f, err
		}
		if _, err := m.lockDeadline(deadline); !errors.Is(err, failSessionsLock) {
			t.Fatalf("lockDeadline before protect = %v, want failSessionsLock", err)
		}
		if protected {
			t.Fatal("protectSessionsLock ran past deadline")
		}
	})

	t.Run("expired after protect before tryLockFile", func(t *testing.T) {
		clock := time.Unix(1_000, 0)
		deadline := clock.Add(10 * time.Millisecond)
		m := fileMemory{
			dir:      filepath.Join(t.TempDir(), "sessions"),
			mono:     func() time.Time { return clock },
			restrict: config.OwnerOnly,
		}
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		origProtect := protectSessionsLock
		t.Cleanup(func() { protectSessionsLock = origProtect })
		protectSessionsLock = func(f *os.File) error {
			clock = deadline
			return origProtect(f)
		}
		if _, err := m.lockDeadline(deadline); !errors.Is(err, failSessionsLock) {
			t.Fatalf("lockDeadline before tryLockFile = %v, want failSessionsLock", err)
		}
	})

	t.Run("caps retry sleep to remaining budget and stops on zero remainder", func(t *testing.T) {
		clock := time.Unix(1_000, 0)
		m := fileMemory{
			dir:      filepath.Join(t.TempDir(), "sessions"),
			restrict: config.OwnerOnly,
		}
		holder, err := m.lock(hookLockBudget)
		if err != nil {
			t.Fatal(err)
		}
		defer holder()

		var sleeps []time.Duration
		m.mono = func() time.Time { return clock }
		m.pause = func(d time.Duration) {
			sleeps = append(sleeps, d)
			clock = clock.Add(d)
		}
		// 2.5 ms budget: first pause is 2 ms, second pause is capped to 500 us, then stops.
		deadline := clock.Add(2*time.Millisecond + 500*time.Microsecond)
		if _, err := m.lockDeadline(deadline); !errors.Is(err, failSessionsLock) {
			t.Fatalf("lockDeadline = %v, want failSessionsLock", err)
		}
		if len(sleeps) != 2 || sleeps[0] != lockRetry || sleeps[1] != 500*time.Microsecond {
			t.Fatalf("sleeps = %v, want [%v, 500µs]", sleeps, lockRetry)
		}

		// Caller deadline smaller than hookLockBudget wins in lockBudgetDeadline.
		m.now = func() time.Time { return clock }
		short := clock.Add(15 * time.Millisecond)
		if got := m.lockBudgetDeadline(short); !got.Equal(short) {
			t.Fatalf("lockBudgetDeadline(short) = %v, want %v", got, short)
		}
		long := clock.Add(time.Second)
		if got := m.lockBudgetDeadline(long); !got.Equal(clock.Add(hookLockBudget)) {
			t.Fatalf("lockBudgetDeadline(long) = %v, want +50ms", got)
		}
	})

	t.Run("rem <= 0 immediately after failed tryLockFile skips sleep", func(t *testing.T) {
		clock := time.Unix(1_000, 0)
		m := fileMemory{
			dir:      filepath.Join(t.TempDir(), "sessions"),
			restrict: config.OwnerOnly,
		}
		holder, err := m.lock(hookLockBudget)
		if err != nil {
			t.Fatal(err)
		}
		defer holder()

		deadline := clock.Add(5 * time.Millisecond)
		calls := 0
		m.mono = func() time.Time {
			calls++
			// Call 5 is deadline.Sub(now()) immediately after first failed tryLockFile.
			if calls >= 5 {
				clock = deadline
			}
			return clock
		}
		m.pause = func(d time.Duration) {
			t.Fatalf("unexpected sleep %v when rem <= 0", d)
		}
		if _, err := m.lockDeadline(deadline); !errors.Is(err, failSessionsLock) {
			t.Fatalf("lockDeadline = %v, want failSessionsLock", err)
		}
	})

	t.Run("acquireOnly lock succeeds even when OpenFile and protect exceed 50ms", func(t *testing.T) {
		clock := time.Unix(1_000, 0)
		m := fileMemory{
			dir:      filepath.Join(t.TempDir(), "sessions"),
			mono:     func() time.Time { return clock },
			restrict: config.OwnerOnly,
		}
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		origProtect := protectSessionsLock
		t.Cleanup(func() { protectSessionsLock = origProtect })
		protectSessionsLock = func(f *os.File) error {
			// Slow OpenFile/protect on Windows must not skip the first tryLockFile under acquireOnly.
			clock = clock.Add(2 * hookLockBudget)
			return origProtect(f)
		}
		unlock, err := m.lock(hookLockBudget)
		if err != nil {
			t.Fatalf("acquireOnly lock failed after slow protect: %v", err)
		}
		unlock()
	})
}

func TestAcquireOnlyNonSuccessionAndOFFWritersCompletePast50ms(t *testing.T) {
	t.Run("attention, wake, prune, retainGeneration, recall, and OFF evidence complete past 50ms hold", func(t *testing.T) {
		clock := time.Unix(1_800_000_000, 0)
		m := fileMemory{
			dir:      filepath.Join(t.TempDir(), "sessions"),
			now:      func() time.Time { return clock },
			mono:     func() time.Time { return clock },
			restrict: config.OwnerOnly,
			pause:    func(d time.Duration) { clock = clock.Add(d) },
		}

		// 1. Attention writers (updateAttention + Runner.attentionNote + toldRevision + forgetAttention)
		// advance past 50ms inside lock hold and inside temp prepare and still complete.
		if err := m.updateAttention("codex", "att", func(s *toldState) bool {
			clock = clock.Add(2 * hookLockBudget)
			s.Rev = 7
			return true
		}); err != nil {
			t.Fatalf("updateAttention past 50ms hold = %v", err)
		}
		if rev, err := m.toldRevision("codex", "att"); err != nil || rev != 7 {
			t.Fatalf("toldRevision past 50ms = (%d, %v), want (7, nil)", rev, err)
		}
		r := Runner{
			Memory: m,
			Now: func() time.Time {
				// Advance >50ms inside attentionNote's lock hold after acquisition and before m.replace.
				clock = clock.Add(2 * hookLockBudget)
				return clock
			},
		}
		ev := Event{Client: ClientCodex, Kind: KindPrompt, SessionID: "att"}
		if note := r.attentionNote(context.Background(), ev, pending(100, 2, 0), false, 7); note == "" {
			t.Fatal("attentionNote dropped note when hold exceeded 50ms")
		}
		if err := m.forgetAttention("codex", "att"); err != nil {
			t.Fatalf("forgetAttention = %v", err)
		}

		// 2. Wake writers (writeWake + consumeWake across both lock phases + m.replace) complete past 50ms.
		writeWake(t, m, "codex", "w1", `{"version":1,"attempts":[{"id":"a1","kind":"queue","slot":0,"token":"tok","message":"hello"}]}`)
		origRestrict := m.restrict
		mSlowWake := m
		mSlowWake.restrict = func(p string) error {
			clock = clock.Add(2 * hookLockBudget)
			return origRestrict(p)
		}
		if err := mSlowWake.consumeWake("codex", "w1", "hello"); err != nil {
			t.Fatalf("consumeWake past 50ms hold = %v", err)
		}
		if got := newestAttempt(wakeOf(t, m, "w1"))["consumed_ms"]; got == nil {
			t.Fatal("consumeWake failed to mark attempt consumed after >50ms hold")
		}

		// 3. prune (all pruneLimit=64 stale files) completes even when each entry advances >50ms.
		old := clock.Add(-memoryAge - time.Hour)
		for i := range pruneLimit {
			p := m.name("claude", "prune-"+string(rune('a'+i/26))+string(rune('a'+i%26)))
			if err := os.WriteFile(p, []byte("1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		origLstat := lstatSessionFile
		t.Cleanup(func() { lstatSessionFile = origLstat })
		mPruneClock := clock
		lstatSessionFile = func(p string) (os.FileInfo, error) {
			mPruneClock = mPruneClock.Add(10 * time.Millisecond)
			return origLstat(p)
		}
		mPrune := m
		mPrune.mono = func() time.Time { return mPruneClock }
		if err := mPrune.prune(); err != nil {
			t.Fatalf("prune past 50ms = %v", err)
		}
		for _, info := range mustList(t, m.dir) {
			if strings.Contains(filepath.Base(m.name("claude", "")), info.Name()) {
				continue
			}
			if info.Name() != sessionsLock && info.Name() != wakeDir && !strings.HasPrefix(info.Name(), ".") {
				if info.ModTime().Before(clock.Add(-memoryAge)) {
					t.Fatalf("prune stopped early under OFF/v0.1.15 semantics, left %s", info.Name())
				}
			}
		}
		lstatSessionFile = origLstat

		// 4. retainGeneration + RecallGeneration + OFF evidence (Remember, Forget, InspectEvidence)
		// all complete even when reads and temp restrictions inside the hold advance >50ms.
		origOpen := generationFileOpen
		t.Cleanup(func() { generationFileOpen = origOpen })
		generationFileOpen = func(p string) (*os.File, error) {
			clock = clock.Add(2 * hookLockBudget)
			return origOpen(p)
		}
		mSlowEv := m
		mSlowEv.restrict = func(p string) error {
			clock = clock.Add(2 * hookLockBudget)
			return origRestrict(p)
		}
		marker := mSlowEv.retainGeneration("claude", "ret", 3)
		if marker.Damaged || m.Recall("claude", "ret") != 3 {
			t.Fatalf("retainGeneration past 50ms = (%+v, G%d), want undamaged G3", marker, m.Recall("claude", "ret"))
		}
		if gen, err := mSlowEv.RecallGeneration("claude", "ret"); err != nil || gen != 3 {
			t.Fatalf("RecallGeneration past 50ms = (G%d, %v), want (G3, nil)", gen, err)
		}
		mSlowEv.Remember("claude", "off-rec", 5)
		if m.Recall("claude", "off-rec") != 5 {
			t.Fatalf("OFF Remember past 50ms = G%d, want G5", m.Recall("claude", "off-rec"))
		}
		if snap, err := mSlowEv.inspectEvidenceDeadline("claude", "off-rec", clock.Add(DefaultDeadline), false, true); err != nil || snap.Generation != 5 {
			t.Fatalf("OFF inspectEvidenceDeadline past 50ms = (%+v, %v), want G5/nil", snap, err)
		}
		if damaged := mSlowEv.forget("claude", "off-rec", 5); damaged != "" {
			t.Fatalf("OFF forget past 50ms returned damaged=%q", damaged)
		}
		if m.Recall("claude", "off-rec") != 0 {
			t.Fatal("OFF forget left generation behind")
		}
		generationFileOpen = origOpen
	})

	t.Run("updateAttention, writePreparedSessionFile, consumeWake, and replace error and contention paths", func(t *testing.T) {
		clock := time.Unix(1_800_000_000, 0)
		m := fileMemory{
			dir:      filepath.Join(t.TempDir(), "sessions"),
			now:      func() time.Time { return clock },
			mono:     func() time.Time { return clock },
			restrict: config.OwnerOnly,
		}
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		writeWake(t, m, "codex", "s", `{"version":1,"attempts":[{"id":"a1","kind":"queue","slot":0,"token":"tok","message":"hello"}]}`)

		// Temp restrict error inside m.replace.
		badTemp := m
		badTemp.restrict = func(p string) error {
			if p != m.dir {
				return errors.New("tmp acl")
			}
			return config.OwnerOnly(p)
		}
		if err := badTemp.updateAttention("codex", "s", func(*toldState) bool { return true }); err == nil {
			t.Fatal("expected temp restrict failure")
		}
		// Callback returning false writes nothing cleanly.
		if err := m.updateAttention("codex", "s", func(*toldState) bool { return false }); err != nil {
			t.Fatalf("no-op updateAttention = %v", err)
		}

		// Directory error and temp-prepare error in consumeWake.
		badDir := m
		badDir.restrict = func(string) error { return errors.New("dir err") }
		if err := badDir.consumeWake("codex", "s", "hello"); err == nil {
			t.Fatal("expected consumeWake directory error")
		}
		badTemp.dir = m.dir
		if err := badTemp.consumeWake("codex", "s", "hello"); err == nil {
			t.Fatal("expected consumeWake temp restrict error")
		}

		// Locked contention fails acquisition in updateAttention, toldRevision, forgetAttention.
		holder, err := m.lock(hookLockBudget)
		if err != nil {
			t.Fatal(err)
		}
		defer holder()
		mPause := m
		mPause.pause = func(d time.Duration) { clock = clock.Add(d) }
		if err := mPause.updateAttention("codex", "s", func(*toldState) bool {
			t.Fatal("callback ran while lock missed")
			return true
		}); !errors.Is(err, failSessionsLock) {
			t.Fatalf("contended updateAttention = %v, want failSessionsLock", err)
		}
		if rev, err := mPause.toldRevision("codex", "s"); !errors.Is(err, failSessionsLock) || rev != fromReplay {
			t.Fatalf("toldRevision = (%d, %v), want (%d, failSessionsLock)", rev, err, fromReplay)
		}
		if err := mPause.forgetAttention("codex", "s"); !errors.Is(err, failSessionsLock) {
			t.Fatalf("forgetAttention = %v, want failSessionsLock", err)
		}

		// writePreparedSessionFile error when temp vanished.
		if err := writePreparedSessionFile(filepath.Join(m.dir, "nonexistent-tmp"), "x"); err == nil {
			t.Fatal("expected error writing missing temp file")
		}
	})
}

// afterSessionFileRead runs after the named file's bounded read and close.
func afterSessionFileRead(t *testing.T, path string, after func()) (restore func()) {
	t.Helper()
	original := closeSessionReadFile
	restore = func() { closeSessionReadFile = original }
	t.Cleanup(restore)
	closeSessionReadFile = func(f *os.File) error {
		err := original(f)
		if f.Name() == path {
			after()
		}
		return err
	}
	return restore
}

// expireAtGuardAfterAbsentRecord returns a clock that reaches deadline at a removal guard in
// cleanupExpiredEnd when execPath has no exact record. The absent branch of
// readExactRecordDeadline reads the clock once after the stat, and the next read is the guard
// before removing the proof, or the marker when there is no proof. No file operation that
// retries runs between the stat and that guard, so the count starts at a named step and cannot
// shift when Windows retries a rename elsewhere.
func expireAtGuardAfterAbsentRecord(t *testing.T, execPath string, clock *time.Time, deadline time.Time) func() time.Time {
	t.Helper()
	original := exactRecordStat
	t.Cleanup(func() { exactRecordStat = original })
	reads := -1
	exactRecordStat = func(path string) (os.FileInfo, exactRecordID, error) {
		info, id, err := original(path)
		if path == execPath && os.IsNotExist(err) {
			reads = 0
		}
		return info, id, err
	}
	return func() time.Time {
		if reads >= 0 {
			reads++
			if reads == 2 {
				*clock = deadline
			}
		}
		return *clock
	}
}

func TestDeadlineChecksInEvidenceWritersAndScanners(t *testing.T) {
	t.Run("readGenerationDeadline and readEndMarkerDeadline Lstat expiry", func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "missing")
		clock := time.Unix(1_800_000_000, 0)
		deadline := clock.Add(10 * time.Millisecond)
		origOpen := generationFileOpen
		t.Cleanup(func() { generationFileOpen = origOpen })
		generationFileOpen = func(path string) (*os.File, error) {
			clock = deadline
			return nil, os.ErrNotExist
		}
		if _, err := readGenerationDeadline(missing, func() time.Time { return clock }, deadline); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("readGenerationDeadline Lstat expiry = %v, want ErrDeadlineExceeded", err)
		}

		generationFileOpen = origOpen
		marker := filepath.Join(dir, "m.ended")
		if err := os.WriteFile(marker, []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		clock = time.Unix(1_800_000_000, 0)
		deadline = clock.Add(10 * time.Millisecond)
		afterSessionFileRead(t, marker, func() { clock = deadline })
		m := fileMemory{now: func() time.Time { return clock }, mono: func() time.Time { return clock }}
		if _, _, err := m.readEndMarkerDeadline(marker, deadline); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("readEndMarkerDeadline Lstat expiry = %v, want ErrDeadlineExceeded", err)
		}
	})

	t.Run("ON succession evidence holds fail closed cleanly at deadline", func(t *testing.T) {
		start := time.Unix(1_800_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		m := fileMemory{
			dir:      filepath.Join(t.TempDir(), "sessions"),
			now:      func() time.Time { return start },
			mono:     func() time.Time { return clock },
			restrict: config.OwnerOnly,
		}
		m.Remember("claude", "s", 0) // early return on generation <= 0
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		proof := m.name("claude", "s")
		marker := proof + ".ended"
		// Seed the proof directly because the ON publication is best effort.
		if err := os.WriteFile(proof, []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker, []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := start.Add(-memoryAge - time.Hour)
		if err := os.Chtimes(marker, old, old); err != nil {
			t.Fatal(err)
		}

		// Expire after reading .ended, before checking its age.
		restore := afterSessionFileRead(t, marker, func() { clock = deadline })
		m.rememberWithSuccession("claude", "s", 4, deadline, true)
		restore()
		if !clock.Equal(deadline) || m.Recall("claude", "s") != 2 {
			t.Fatal("rememberWithSuccession ON modified proof past deadline")
		}

		// With no exact record, expire at the guard before cleanup removes the old proof.
		clock = start
		mAbsent := m
		mAbsent.mono = expireAtGuardAfterAbsentRecord(t, executionPath(proof), &clock, deadline)
		mAbsent.rememberWithSuccession("claude", "s", 4, deadline, true)
		if !clock.Equal(deadline) || m.Recall("claude", "s") != 2 {
			t.Fatal("rememberWithSuccession ON removed proof past deadline with no exact record")
		}
		if _, err := os.Lstat(marker); err != nil {
			t.Fatalf("rememberWithSuccession ON removed marker past deadline with no exact record: %v", err)
		}
		exactRecordStat = statExactRecordFile

		// Expire after cleanup reads the exact record, before it removes the old proof.
		clock = start
		execPath := writeTestExecutionRecord(t, m, "claude", "s", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 2, ExecutionID: testExecutionID("a"),
		})
		restore = afterSessionFileRead(t, execPath, func() { clock = deadline })
		m.rememberWithSuccession("claude", "s", 4, deadline, true)
		restore()
		if !clock.Equal(deadline) || m.Recall("claude", "s") != 2 {
			t.Fatal("rememberWithSuccession ON removed proof past deadline")
		}

		// With no generation file and a newer exact record, the marker is the only
		// removal candidate. Expire after reading the exact record.
		clock = start
		mClean := m
		mClean.dir = filepath.Join(t.TempDir(), "sessions")
		execPath = writeTestExecutionRecord(t, mClean, "claude", "s", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 3, ExecutionID: testExecutionID("b"),
		})
		mk2 := mClean.name("claude", "s") + ".ended"
		if err := os.WriteFile(mk2, []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(mk2, old, old); err != nil {
			t.Fatal(err)
		}
		restore = afterSessionFileRead(t, execPath, func() { clock = deadline })
		mClean.rememberWithSuccession("claude", "s", 4, deadline, true)
		restore()
		if !clock.Equal(deadline) {
			t.Fatal("rememberWithSuccession ON did not read the exact record")
		}
		if _, err := os.Lstat(mk2); err != nil {
			t.Fatalf("rememberWithSuccession ON removed marker past deadline: %v", err)
		}

		// With neither a generation file nor an exact record, expire at the guard before
		// cleanup removes the marker.
		clock = start
		mBare := m
		mBare.dir = filepath.Join(t.TempDir(), "sessions")
		if err := mBare.directory(); err != nil {
			t.Fatal(err)
		}
		mk3 := mBare.name("claude", "s") + ".ended"
		if err := os.WriteFile(mk3, []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(mk3, old, old); err != nil {
			t.Fatal(err)
		}
		mBare.mono = expireAtGuardAfterAbsentRecord(t, executionPath(mBare.name("claude", "s")), &clock, deadline)
		mBare.rememberWithSuccession("claude", "s", 4, deadline, true)
		exactRecordStat = statExactRecordFile
		if !clock.Equal(deadline) {
			t.Fatal("rememberWithSuccession ON did not reach the marker removal guard")
		}
		if _, err := os.Lstat(mk3); err != nil {
			t.Fatalf("rememberWithSuccession ON removed marker past deadline with no exact record: %v", err)
		}

		// forget error on dir under file, and ON expiry before floor write / .ended replace.
		fileParent := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(fileParent, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		badM := fileMemory{dir: filepath.Join(fileParent, "sessions"), restrict: config.OwnerOnly}
		if got := badM.forget("claude", "s", 2); got != badM.name("claude", "s")+".ended" {
			t.Fatalf("forget on bad dir = %q", got)
		}
		badTempForget := fileMemory{
			dir: mClean.dir,
			restrict: func(p string) error {
				if p != mClean.dir {
					return errors.New("temp restrict")
				}
				return config.OwnerOnly(p)
			},
		}
		if got := badTempForget.forget("claude", "s", 2); got != badTempForget.name("claude", "s")+".ended" {
			t.Fatalf("forget on temp restrict err = %q", got)
		}

		clock = start
		mForget := m
		mForget.dir = filepath.Join(t.TempDir(), "sessions")
		if err := mForget.directory(); err != nil {
			t.Fatal(err)
		}
		forgetProof := mForget.name("claude", "s")
		forgetMarker := forgetProof + ".ended"
		if err := os.WriteFile(forgetProof, []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Expire after confirming there is no .ended marker, before publishing it.
		origLstat := lstatSessionFile
		t.Cleanup(func() { lstatSessionFile = origLstat })
		deadlineChecksAfterLstat := 0
		lstatSessionFile = func(path string) (os.FileInfo, error) {
			if path == forgetMarker {
				deadlineChecksAfterLstat = 2
				return nil, os.ErrNotExist
			}
			return origLstat(path)
		}
		mForget.mono = func() time.Time {
			if deadlineChecksAfterLstat > 0 {
				deadlineChecksAfterLstat--
				if deadlineChecksAfterLstat == 0 {
					clock = deadline
				}
			}
			return clock
		}
		got := mForget.forgetEvidence("claude", "s", 3, deadline, true)
		lstatSessionFile = origLstat
		mForget.mono = m.mono
		if !clock.Equal(deadline) || got != forgetMarker {
			t.Fatalf("forgetEvidence ON did not fail before .ended replacement: %q", got)
		}
		if mForget.Recall("claude", "s") != 3 {
			t.Fatal("forgetEvidence ON deleted proof even though .ended replace failed")
		}
		clock = start
		if err := os.WriteFile(forgetMarker, []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Expire after reading the existing floor, before writing it to the temp file.
		restore = afterSessionFileRead(t, forgetMarker, func() { clock = deadline })
		got = mForget.forgetEvidence("claude", "s", 1, deadline, true)
		restore()
		if !clock.Equal(deadline) || got != forgetMarker {
			t.Fatalf("forgetEvidence ON did not fail before the floor write: %q", got)
		}
		// Failing to rewrite the prepared temp file to raise the floor keeps the existing marker.
		clock = start
		var preparedTmp string
		mForgetTmp := mForget
		mForgetTmp.restrict = func(p string) error {
			if p != mForgetTmp.dir {
				preparedTmp = p
			}
			return config.OwnerOnly(p)
		}
		restore = afterSessionFileRead(t, forgetMarker, func() {
			_ = os.Remove(preparedTmp)
		})
		got = mForgetTmp.forgetEvidence("claude", "s", 1, deadline, true)
		restore()
		if preparedTmp == "" || got != forgetMarker {
			t.Fatalf("forgetEvidence ON with vanished temp = %q (tmp=%q), want %q", got, preparedTmp, forgetMarker)
		}
		if ended, err := ReadGeneration(forgetMarker); err != nil || ended != 3 {
			t.Fatalf("forgetEvidence ON altered existing .ended on temp write failure: (%d, %v)", ended, err)
		}

		// ON: pruneWithSuccession(true) expiry inside stale removal loop stops cleanly.
		clock = start
		mPrune := m
		mPrune.dir = filepath.Join(t.TempDir(), "sessions")
		if err := mPrune.directory(); err != nil {
			t.Fatal(err)
		}
		stale := mPrune.name("claude", "old")
		if err := os.WriteFile(stale, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(stale, old, old); err != nil {
			t.Fatal(err)
		}
		origProtect := protectSessionsLock
		t.Cleanup(func() { protectSessionsLock = origProtect })
		var lockProtected bool
		protectSessionsLock = func(f *os.File) error {
			lockProtected = true
			return origProtect(f)
		}
		mPrune.now = func() time.Time {
			if lockProtected {
				// Timestamping the granted lock consumes the remaining hold budget.
				clock = deadline
			}
			return start
		}
		if err := mPrune.pruneWithSuccession(deadline, true, nil); err != nil {
			t.Fatal(err)
		}
		if mPrune.Recall("claude", "old") != 1 {
			t.Fatal("prune ON removed entry after deadline expired")
		}
	})

	t.Run("replaceSessionFileDeadline, Antigravity writes, and ScanAntigravityWakeSession acquireOnly", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			dir := t.TempDir()
			src := filepath.Join(dir, "src")
			dst := filepath.Join(dir, "dst")
			if err := os.WriteFile(src, []byte("a"), 0o600); err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1_000, 0)
			if err := replaceSessionFileDeadline(src, dst, now, false, func() time.Time { return now }, nil); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("replaceSessionFileDeadline expired = %v, want ErrDeadlineExceeded", err)
			}
		}

		// Antigravity writeAntigravityJSONDeadline expired when renameAntigravityStateFile is hooked.
		dir := t.TempDir()
		origRename := renameAntigravityStateFile
		t.Cleanup(func() { renameAntigravityStateFile = origRename })
		renameAntigravityStateFile = func(string, string) error {
			t.Fatal("renameAntigravityStateFile ran past deadline")
			return nil
		}
		now := time.Unix(1_000, 0)
		if err := writeAntigravityJSONDeadline(dir, filepath.Join(dir, "out.json"), antigravityProcState{}, now, func() time.Time { return now }); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("writeAntigravityJSONDeadline expired = %v, want ErrDeadlineExceeded", err)
		}
		renameAntigravityStateFile = origRename

		// ScanAntigravityWakeSession temp-prepare error and completion when hold > budget under acquireOnly.
		_, tokenPath, _ := agyTestEnv(t)
		tDir := t.TempDir()
		tr := filepath.Join(tDir, "t.jsonl")
		if err := os.WriteFile(tr, []byte(`{"step_index":1}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		const convID = "e28a6164-6409-4810-b8ee-df8202a16a0b"
		s := NewSessions(tokenPath)
		writeWakeTestDoc(t, s.WakePath("antigravity", convID), []map[string]any{{
			"id":      "att-1",
			"message": "msg",
			"scan":    map[string]any{"transcript_path": tr},
		}})
		s.memory.restrict = func(p string) error {
			if p != s.Dir() {
				return errors.New("tmp acl fail")
			}
			return config.OwnerOnly(p)
		}
		if _, _, err := ScanAntigravityWakeSession(s, convID, tr, time.Now(), time.Second); err == nil {
			t.Fatal("expected ScanAntigravityWakeSession prepare temp error")
		}

		start := time.Unix(1_800_000_000, 0)
		clock := start
		s.memory.restrict = func(path string) error {
			if strings.HasPrefix(filepath.Base(path), ".tmp-") {
				// Preparing the wake update consumes time after acquisition.
				clock = start.Add(2 * time.Second)
			}
			return config.OwnerOnly(path)
		}
		s.memory.mono = func() time.Time { return clock }
		if _, _, err := ScanAntigravityWakeSession(s, convID, tr, clock, 0); err != nil {
			t.Fatalf("ScanAntigravityWakeSession tryOnce/acquireOnly = %v, want nil", err)
		}
		if clock.Equal(start) {
			t.Fatal("scan did not prepare a wake update under the lock")
		}
	})
}

func testExecutionID(hexDigit string) string {
	return "ex_" + strings.Repeat(hexDigit, 32)
}

// writeTestExecutionRecord writes <hash>.execution strictly as a test helper;
// M2b never writes .execution in production paths.
func writeTestExecutionRecord(t *testing.T, m fileMemory, client, session string, rec sessionproof.Record) string {
	t.Helper()
	if err := m.directory(); err != nil {
		t.Fatal(err)
	}
	raw, err := sessionproof.EncodeRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	execPath := executionPath(m.name(client, session))
	if err := os.WriteFile(execPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return execPath
}

var timeZero time.Time

func TestExactRecordDeadlineCheckpointsAnd60msAntigravitySync(t *testing.T) {
	t.Run("writeAntigravityJSONDeadline checks expiry before every mutating step", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "state.json")
		clock := time.Unix(1_800_000_000, 0)
		deadline := clock.Add(10 * time.Millisecond)

		// 1) Expired before createAntigravityTemp.
		origCreate := createAntigravityTemp
		t.Cleanup(func() { createAntigravityTemp = origCreate })
		createAntigravityTemp = func(string, string) (*os.File, error) {
			t.Fatal("createAntigravityTemp ran past deadline")
			return nil, nil
		}
		if err := writeAntigravityJSONDeadline(dir, target, antigravityProcState{}, clock, func() time.Time { return clock }); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("pre-create expiry = %v, want ErrDeadlineExceeded", err)
		}
		createAntigravityTemp = origCreate

		// 2) Expired after createAntigravityTemp, before f.Write. A second handle on the temp
		// file outlives its removal and shows that nothing was written: a later guard would
		// return the same error, so the error alone cannot prove the pre-write guard held.
		var probe *os.File
		var probeErr error
		createAntigravityTemp = func(dir, pattern string) (*os.File, error) {
			f, err := origCreate(dir, pattern)
			if err == nil {
				// OpenGenerationFile shares delete access, so the writer can still remove
				// the temp file while the probe holds it open.
				probe, probeErr = OpenGenerationFile(f.Name())
			}
			clock = deadline
			return f, err
		}
		if err := writeAntigravityJSONDeadline(dir, target, antigravityProcState{}, deadline, func() time.Time { return clock }); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("pre-write expiry = %v, want ErrDeadlineExceeded", err)
		}
		createAntigravityTemp = origCreate
		if probe == nil {
			t.Fatalf("temp file not probed: %v", probeErr)
		}
		info, err := probe.Stat()
		_ = probe.Close()
		if err != nil || info.Size() != 0 {
			t.Fatalf("temp file after pre-write expiry: %v, want an empty file", err)
		}
		clock = deadline.Add(-10 * time.Millisecond)

		// 3) Expired after f.Write, before syncAntigravityTemp.
		calls := 0
		origSync := syncAntigravityTemp
		t.Cleanup(func() { syncAntigravityTemp = origSync })
		syncAntigravityTemp = func(*os.File) error {
			t.Fatal("syncAntigravityTemp ran past deadline")
			return nil
		}
		if err := writeAntigravityJSONDeadline(dir, target, antigravityProcState{}, deadline, func() time.Time {
			calls++
			if calls == 3 {
				return deadline
			}
			return clock
		}); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("pre-sync expiry = %v, want ErrDeadlineExceeded", err)
		}

		// 4) Expired during syncAntigravityTemp, before protectPath.
		origProtect := protectPath
		t.Cleanup(func() { protectPath = origProtect })
		syncAntigravityTemp = func(*os.File) error {
			clock = deadline
			return nil
		}
		protectPath = func(string) error {
			t.Fatal("protectPath ran past deadline")
			return nil
		}
		if err := writeAntigravityJSONDeadline(dir, target, antigravityProcState{}, deadline, func() time.Time { return clock }); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("pre-protect expiry = %v, want ErrDeadlineExceeded", err)
		}

		// 5) Expired during protectPath, before renameAntigravityStateFile hook.
		clock = deadline.Add(-10 * time.Millisecond)
		syncAntigravityTemp = func(*os.File) error { return nil }
		protectPath = func(path string) error {
			err := origProtect(path)
			clock = deadline
			return err
		}
		origRenameHook := renameAntigravityStateFile
		t.Cleanup(func() { renameAntigravityStateFile = origRenameHook })
		renameAntigravityStateFile = func(string, string) error {
			t.Fatal("renameAntigravityStateFile ran past deadline")
			return nil
		}
		if err := writeAntigravityJSONDeadline(dir, target, antigravityProcState{}, deadline, func() time.Time { return clock }); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("pre-rename hook expiry = %v, want ErrDeadlineExceeded", err)
		}
		renameAntigravityStateFile = origRenameHook

		for _, info := range mustList(t, dir) {
			if strings.HasPrefix(info.Name(), ".tmp-") {
				t.Fatalf("leftover temp file %s", info.Name())
			}
		}
	})

	t.Run("Antigravity Stop idle update succeeds across 60ms replace while shorter hook Deadline caps writeBudget", func(t *testing.T) {
		root, tokenPath, _ := agyTestEnv(t)
		const convID = "e28a6164-6409-4810-b8ee-df8202a16a0c"
		tr := filepath.Join(root, "transcript.jsonl")
		if err := os.WriteFile(tr, []byte(`{"step_index":0}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		origRename := renameAntigravityStateFile
		t.Cleanup(func() { renameAntigravityStateFile = origRename })
		renameAntigravityStateFile = func(oldpath, newpath string) error {
			time.Sleep(60 * time.Millisecond)
			return os.Rename(oldpath, newpath)
		}
		stopPayload := `{"conversationId":"` + convID + `","transcriptPath":` + `"` + filepath.ToSlash(tr) + `"` + `,"executionNum":0,"continuationActive":false,"fullyIdle":true,"terminationReason":"NO_TOOL_CALL","workspacePaths":["/repo"]}`
		_ = (Runner{
			ClientName:      "antigravity",
			EventName:       "Stop",
			Stdin:           strings.NewReader(stopPayload),
			PinnedConfigDir: func() (string, error) { return filepath.Dir(tokenPath), nil },
			Getenv: func(k string) string {
				if k == "IRIS_TOKEN_FILE" {
					return tokenPath
				}
				return ""
			},
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, errors.New("no agy") },
		}).Run()
		conv, ok := ReadAntigravityConvState(filepath.Dir(tokenPath), convID)
		if !ok || !conv.Idle {
			t.Fatalf("60ms replace dropped Stop idle update: ok=%v conv=%+v", ok, conv)
		}
		renameAntigravityStateFile = origRename

		// A short outer deadline leaves no time to replace the file after protectPath.
		const convShort = "e28a6164-6409-4810-b8ee-df8202a16a0d"
		stopShort := `{"conversationId":"` + convShort + `","executionNum":0,"continuationActive":false,"fullyIdle":true,"terminationReason":"NO_TOOL_CALL","workspacePaths":["/repo"]}`
		origProtect := protectPath
		t.Cleanup(func() { protectPath = origProtect })
		protectPath = func(path string) error {
			time.Sleep(35 * time.Millisecond)
			return origProtect(path)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		_ = (Runner{
			ClientName:      "antigravity",
			EventName:       "Stop",
			Stdin:           strings.NewReader(stopShort),
			PinnedConfigDir: func() (string, error) { return filepath.Dir(tokenPath), nil },
			Getenv: func(k string) string {
				if k == "IRIS_TOKEN_FILE" {
					return tokenPath
				}
				return ""
			},
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, errors.New("no agy") },
		}).execute(ctx, &runState{})
		if convShortState, ok := ReadAntigravityConvState(filepath.Dir(tokenPath), convShort); ok && convShortState.Idle {
			t.Fatalf("20ms capped writeBudget recorded idle update past 35ms protect: %+v", convShortState)
		}
	})

	t.Run("rememberWithDeadline delegates non-fileMemory to Memory.Remember", func(t *testing.T) {
		hub := &recoveryHub{}
		rememberWithDeadline(fakeMemory{hub}, "claude", "s", 2, time.Now().Add(time.Second))
	})

	t.Run("shell reconcile threads remaining caller deadline into acquisition budget", func(t *testing.T) {
		clock := time.Unix(1_800_000_000, 0)
		var slept time.Duration
		m := fileMemory{
			dir:      filepath.Join(t.TempDir(), "sessions"),
			now:      func() time.Time { return clock },
			mono:     func() time.Time { return clock },
			pause:    func(d time.Duration) { slept += d; clock = clock.Add(d) },
			restrict: config.OwnerOnly,
		}
		holder, err := m.lock(hookLockBudget)
		if err != nil {
			t.Fatal(err)
		}
		defer holder()

		// Simulate shell context with only 4ms left (well under 50ms hookLockBudget).
		ctx, cancel := context.WithDeadline(context.Background(), clock.Add(4*time.Millisecond))
		defer cancel()
		r := Runner{Memory: m}
		ev := Event{Client: ClientClaude, SessionID: "s"}
		hub := newOneCallHub()
		state := &runState{}
		call := shellCall{attempt: r.newRegistrationAttempt(ctx, state, ev, "shell session")}
		_, err = r.reconcileSession(ctx, state, hub, ev, gitinfo.Repo{Worktree: "/repo"}, map[string]string{}, call)
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("reconcileSession err = %v, want ErrDeadlineExceeded after publication used the remaining budget", err)
		}
		if len(*hub.sent) != 1 || *hub.registered != 0 {
			t.Fatalf("combined requests = %d, separate registrations = %d, want (1, 0)", len(*hub.sent), *hub.registered)
		}
		if slept != 4*time.Millisecond {
			t.Fatalf("reconcileSession slept %v waiting on held lock, want 4ms caller cap instead of fresh 50ms", slept)
		}
		if m.Recall(string(ev.Client), ev.SessionID) != 0 {
			t.Fatal("publication wrote proof past caller acquisition cap")
		}
	})
}

func denyExecutionOpen(t *testing.T, forbiddenPath string) {
	t.Helper()
	origGen := generationFileOpen
	origExact := exactRecordOpen
	t.Cleanup(func() {
		generationFileOpen = origGen
		exactRecordOpen = origExact
	})
	generationFileOpen = func(path string) (*os.File, error) {
		if path == forbiddenPath {
			t.Fatalf("OFF mode opened %s; .execution content must never be opened or parsed under OFF", path)
		}
		return origGen(path)
	}
	exactRecordOpen = func(path string, id exactRecordID) (*os.File, error) {
		if path == forbiddenPath {
			t.Fatalf("OFF mode opened exact %s; .execution content must never be opened or parsed under OFF", path)
		}
		return origExact(path, id)
	}
}

func TestEndRetirementLifecycleEnablePublishDisableExpireCleanReenable(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	token := filepath.Join(t.TempDir(), "hub.token")
	s := NewSessions(token)
	s.memory.now = func() time.Time { return clock }
	// Charge lock retries to the hold budget without charging filesystem or scheduler latency.
	budgetClock := clock
	s.memory.mono = func() time.Time { return budgetClock }
	s.memory.pause = func(d time.Duration) { budgetClock = budgetClock.Add(d) }

	const (
		client  = "claude"
		session = "sess-lifecycle"
	)
	prefix := s.memory.name(client, session)
	execPath := executionPath(prefix)
	marker := prefix + ".ended"

	// Enable -> publish (Remember + test-helper .execution).
	s.memory.rememberWithSuccession(client, session, 2, time.Time{}, true)
	rec := sessionproof.Record{
		Version:     sessionproof.FormatVersion,
		Origin:      sessionproof.OriginHook,
		Generation:  2,
		ExecutionID: testExecutionID("a"),
	}
	writeTestExecutionRecord(t, s.memory, client, session, rec)

	snap, err := s.InspectEvidence(client, session, time.Time{}, true, false)
	if err != nil {
		t.Fatalf("InspectEvidence ON = %v", err)
	}
	if snap.GenerationState != sessionproof.FileValid || snap.Generation != 2 ||
		snap.RecordState != sessionproof.FileValid || snap.Record != rec ||
		snap.EndedState != sessionproof.FileAbsent {
		t.Fatalf("unexpected initial ON snapshot: %+v", snap)
	}

	// Simulate an ended state leaving both <hash> and .execution present beside .ended=2.
	if err := os.WriteFile(marker, []byte("2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(marker, clock, clock); err != nil {
		t.Fatal(err)
	}

	// Disable (OFF): inspect does not open .execution and reports FileSkipped.
	t.Run("disable OFF skips execution open and cleans on expire", func(t *testing.T) {
		denyExecutionOpen(t, execPath)

		offSnap, err := s.InspectEvidence(client, session, time.Time{}, false, false)
		if err != nil || offSnap.RecordState != sessionproof.FileSkipped || offSnap.Ended != 2 {
			t.Fatalf("InspectEvidence OFF pre-expiry = (%+v, %v)", offSnap, err)
		}

		// Expire past memoryAge.
		clock = clock.Add(memoryAge + time.Hour)

		// Failure while deleting <hash>.execution MUST keep .ended effective!
		origRemove := removeSessionFile
		t.Cleanup(func() { removeSessionFile = origRemove })
		boom := errors.New("busy execution file")
		removeSessionFile = func(path string) error {
			if path == execPath {
				return boom
			}
			return origRemove(path)
		}

		_, err = s.InspectEvidence(client, session, time.Time{}, false, true)
		if err != nil {
			t.Fatalf("InspectEvidence OFF on cleanup failure returned error %v", err)
		}
		if _, err := os.Lstat(marker); err != nil {
			t.Fatalf(".ended was deleted despite .execution cleanup failure: %v", err)
		}
		s.memory.rememberWithSuccession(client, session, 2, time.Time{}, false)
		if g := s.memory.Recall(client, session); g != 0 {
			t.Fatalf("Recall returned G%d despite failed cleanup keeping .ended", g)
		}
		if _, ended, berr := s.RecallBindingGeneration(client, session); berr != nil || ended != 2 {
			t.Fatalf("veto broken: ended=%d berr=%v", ended, berr)
		}

		// Allow cleanup to finish: retires .execution via Lstat/Remove and removes .ended LAST.
		removeSessionFile = origRemove
		var removalOrder []string
		removeSessionFile = func(path string) error {
			removalOrder = append(removalOrder, filepath.Base(path))
			return origRemove(path)
		}
		cleanedSnap, err := s.InspectEvidence(client, session, time.Time{}, false, true)
		if err != nil {
			t.Fatalf("InspectEvidence OFF clean = %v", err)
		}
		if cleanedSnap.GenerationState != sessionproof.FileAbsent ||
			cleanedSnap.RecordState != sessionproof.FileSkipped ||
			cleanedSnap.EndedState != sessionproof.FileAbsent {
			t.Fatalf("unexpected cleaned OFF snapshot: %+v", cleanedSnap)
		}
		if len(removalOrder) == 0 || removalOrder[len(removalOrder)-1] != filepath.Base(marker) {
			t.Fatalf(".ended was not deleted LAST; order=%v", removalOrder)
		}
	})

	// Re-enable (ON): confirm everything is clean and absent, then publish G=3.
	reSnap, err := s.InspectEvidence(client, session, time.Time{}, true, false)
	if err != nil {
		t.Fatalf("InspectEvidence re-enabled = %v", err)
	}
	if reSnap.GenerationState != sessionproof.FileAbsent ||
		reSnap.RecordState != sessionproof.FileAbsent ||
		reSnap.EndedState != sessionproof.FileAbsent {
		t.Fatalf("re-enabled snapshot not clean: %+v", reSnap)
	}
	s.memory.rememberWithSuccession(client, session, 3, time.Time{}, true)
	rec3 := sessionproof.Record{
		Version:     sessionproof.FormatVersion,
		Origin:      sessionproof.OriginHook,
		Generation:  3,
		ExecutionID: testExecutionID("b"),
	}
	writeTestExecutionRecord(t, s.memory, client, session, rec3)
	finalSnap, err := s.InspectEvidence(client, session, time.Time{}, true, false)
	if err != nil || finalSnap.Generation != 3 || finalSnap.Record != rec3 {
		t.Fatalf("re-enabled publish snapshot = (%+v, %v)", finalSnap, err)
	}
}

func TestEndRetirementAbsentPermutationsAndCleanupFailures(t *testing.T) {
	for _, tc := range []struct {
		name              string
		hashGen           int
		execRec           *sessionproof.Record
		corruptExec       bool
		endedGen          int
		successionEnabled bool
		wantCleaned       bool
		wantHashKept      bool
		wantExecKept      bool
	}{
		{
			name:              "both hash and execution absent under OFF",
			endedGen:          2,
			successionEnabled: false,
			wantCleaned:       true,
		},
		{
			name:              "both hash and execution absent under ON",
			endedGen:          2,
			successionEnabled: true,
			wantCleaned:       true,
		},
		{
			name:              "only hash present under ON",
			hashGen:           2,
			endedGen:          2,
			successionEnabled: true,
			wantCleaned:       true,
		},
		{
			name:              "only execution present under OFF",
			execRec:           &sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: testExecutionID("1")},
			endedGen:          2,
			successionEnabled: false,
			wantCleaned:       true,
		},
		{
			name:              "only execution present under ON",
			execRec:           &sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: testExecutionID("2")},
			endedGen:          2,
			successionEnabled: true,
			wantCleaned:       true,
		},
		{
			name:              "shim prior<=ended retired with hash under ON",
			hashGen:           3,
			execRec:           &sessionproof.Record{Version: 1, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: testExecutionID("3"), PriorGeneration: 2, PriorExecutionID: testExecutionID("2")},
			endedGen:          2,
			successionEnabled: true,
			wantCleaned:       true,
			wantHashKept:      false,
			wantExecKept:      false,
		},
		{
			name:              "newer hook execution kept under ON while ended retires",
			hashGen:           4,
			execRec:           &sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 4, ExecutionID: testExecutionID("4")},
			endedGen:          2,
			successionEnabled: true,
			wantCleaned:       true,
			wantHashKept:      true,
			wantExecKept:      true,
		},
		{
			name:              "shim prior<=ended with hash>ended under OFF keeps ended veto",
			hashGen:           3,
			execRec:           &sessionproof.Record{Version: 1, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: testExecutionID("3"), PriorGeneration: 2, PriorExecutionID: testExecutionID("2")},
			endedGen:          2,
			successionEnabled: false,
			wantCleaned:       false,
			wantHashKept:      true,
			wantExecKept:      true,
		},
		{
			name:              "absent execution with hash>ended under OFF retires ended only",
			hashGen:           4,
			endedGen:          2,
			successionEnabled: false,
			wantCleaned:       true,
			wantHashKept:      true,
		},
		{
			name:              "corrupt execution retired by name when hash absent under OFF",
			corruptExec:       true,
			endedGen:          2,
			successionEnabled: false,
			wantCleaned:       true,
		},
		{
			name:              "corrupt execution blocks end retirement under ON",
			hashGen:           2,
			corruptExec:       true,
			endedGen:          2,
			successionEnabled: true,
			wantCleaned:       false,
			wantHashKept:      true,
			wantExecKept:      true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := time.Unix(1_800_000_000, 0)
			m := fileMemory{dir: filepath.Join(t.TempDir(), "sessions"), now: func() time.Time { return clock }, restrict: config.OwnerOnly}
			if err := m.directory(); err != nil {
				t.Fatal(err)
			}
			prefix := m.name("claude", "s")
			execPath := executionPath(prefix)
			marker := prefix + ".ended"
			if tc.hashGen > 0 {
				if err := os.WriteFile(prefix, []byte(strings.Join([]string{"", ""}, "")), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := writePreparedSessionFile(prefix, strings.TrimSpace(string(rune('0'+tc.hashGen)))); err != nil {
					t.Fatal(err)
				}
			}
			if tc.execRec != nil {
				writeTestExecutionRecord(t, m, "claude", "s", *tc.execRec)
			}
			if tc.corruptExec {
				if err := os.WriteFile(execPath, []byte("{corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(marker, []byte(string(rune('0'+tc.endedGen))), 0o600); err != nil {
				t.Fatal(err)
			}
			if !tc.successionEnabled {
				denyExecutionOpen(t, execPath)
			}

			cleaned, _ := m.cleanupExpiredEnd(prefix, tc.endedGen, clock.Add(hookLockBudget), tc.successionEnabled)
			if cleaned != tc.wantCleaned {
				t.Fatalf("cleaned = %v, want %v", cleaned, tc.wantCleaned)
			}
			_, markerErr := os.Lstat(marker)
			if tc.wantCleaned && !errors.Is(markerErr, os.ErrNotExist) {
				t.Fatalf(".ended survived cleanup: %v", markerErr)
			}
			if !tc.wantCleaned && markerErr != nil {
				t.Fatalf(".ended vanished when cleanup refused: %v", markerErr)
			}
			_, hashErr := os.Lstat(prefix)
			if tc.wantHashKept && hashErr != nil {
				t.Fatalf("<hash> missing when expected kept: %v", hashErr)
			}
			if !tc.wantHashKept && !errors.Is(hashErr, os.ErrNotExist) {
				t.Fatalf("<hash> survived cleanup: %v", hashErr)
			}
			_, execErr := os.Lstat(execPath)
			if tc.wantExecKept && execErr != nil {
				t.Fatalf(".execution missing when expected kept: %v", execErr)
			}
			if !tc.wantExecKept && !errors.Is(execErr, os.ErrNotExist) {
				t.Fatalf(".execution survived cleanup: %v", execErr)
			}
		})
	}

	t.Run("cleanup failures on hash, lstat, execution, and marker preserve .ended and order", func(t *testing.T) {
		clock := time.Unix(1_800_000_000, 0)
		m := fileMemory{dir: filepath.Join(t.TempDir(), "sessions"), now: func() time.Time { return clock }, mono: func() time.Time { return clock }, restrict: config.OwnerOnly}
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		prefix := m.name("claude", "fail")
		execPath := executionPath(prefix)
		marker := prefix + ".ended"
		reset := func() {
			_ = os.WriteFile(prefix, []byte("2"), 0o600)
			_ = os.WriteFile(execPath, []byte("{bad"), 0o600)
			_ = os.WriteFile(marker, []byte("2"), 0o600)
			old := clock.Add(-memoryAge - time.Hour)
			_ = os.Chtimes(marker, old, old)
		}

		// Damaged <hash> rejects cleanupExpiredEnd.
		_ = os.WriteFile(prefix, []byte("bad"), 0o600)
		_ = os.WriteFile(marker, []byte("2"), 0o600)
		if ok, err := m.cleanupExpiredEnd(prefix, 2, clock.Add(hookLockBudget), false); ok || err == nil {
			t.Fatalf("expected damaged <hash> cleanup failure, got (%v, %v)", ok, err)
		}
		if _, err := os.Lstat(marker); err != nil {
			t.Fatalf(".ended removed despite damaged <hash>: %v", err)
		}

		// Non-ENOENT lstatSessionFile error on .execution keeps .ended.
		reset()
		origLstat := lstatSessionFile
		t.Cleanup(func() { lstatSessionFile = origLstat })
		lstatSessionFile = func(p string) (os.FileInfo, error) {
			if p == execPath {
				return nil, os.ErrPermission
			}
			return origLstat(p)
		}
		if ok, err := m.cleanupExpiredEnd(prefix, 2, clock.Add(hookLockBudget), false); ok || !errors.Is(err, os.ErrPermission) {
			t.Fatalf("lstat error = (%v, %v), want false/ErrPermission", ok, err)
		}
		if _, err := os.Lstat(marker); err != nil {
			t.Fatalf(".ended removed after lstat error: %v", err)
		}
		lstatSessionFile = origLstat

		// removeSessionFile fails on <hash>, then <hash>.ended; each keeps .ended intact.
		origRemove := removeSessionFile
		t.Cleanup(func() { removeSessionFile = origRemove })
		for _, failPath := range []string{prefix, marker} {
			reset()
			removeSessionFile = func(p string) error {
				if p == failPath {
					return errors.New("unlink failed")
				}
				return origRemove(p)
			}
			if ok, err := m.cleanupExpiredEnd(prefix, 2, clock.Add(hookLockBudget), false); ok || err == nil {
				t.Fatalf("remove fail on %s returned (%v, %v)", failPath, ok, err)
			}
			if _, err := os.Lstat(marker); err != nil {
				t.Fatalf(".ended vanished after remove error on %s: %v", failPath, err)
			}
		}
		removeSessionFile = origRemove

		// rememberWithSuccession refuses to overwrite expired .ended when cleanupExpiredEnd fails.
		reset()
		removeSessionFile = func(p string) error {
			if p == execPath {
				return errors.New("keep marker")
			}
			return origRemove(p)
		}
		m.rememberWithSuccession("claude", "fail", 1, clock.Add(hookLockBudget), false)
		if _, err := os.Lstat(marker); err != nil {
			t.Fatalf("rememberWithSuccession dropped .ended when cleanup failed: %v", err)
		}
		if g := m.Recall("claude", "fail"); g != 0 {
			t.Fatalf("rememberWithSuccession revived generation G%d despite cleanup failure", g)
		}
		removeSessionFile = origRemove

		// Each operation advances the clock before the next cleanup checkpoint.
		for _, tc := range []struct {
			name               string
			succession         bool
			expireAfterStat    bool
			expireAfterRemoval string
			kept               []string
		}{
			{name: "OFF lstat", kept: []string{prefix, execPath, marker}},
			{name: "ON read exact record", succession: true, kept: []string{prefix, execPath, marker}},
			{name: "remove generation", expireAfterStat: true, kept: []string{prefix, execPath, marker}},
			{name: "remove execution", expireAfterRemoval: prefix, kept: []string{execPath, marker}},
			{name: "remove marker", expireAfterRemoval: execPath, kept: []string{marker}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reset()
				if tc.succession {
					writeTestExecutionRecord(t, m, "claude", "fail", sessionproof.Record{
						Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
						Generation: 2, ExecutionID: testExecutionID("c"),
					})
				}
				start := clock
				deadline := start.Add(hookLockBudget)
				t.Cleanup(func() {
					clock = start
					lstatSessionFile = origLstat
					removeSessionFile = origRemove
				})
				// Expiry is one-shot: only the first clock read after the named step sees the
				// deadline. If the guard there were missing, later guards would see time before
				// the deadline and cleanup would succeed, failing the test.
				expireNext, fired := false, false
				expire := func() {
					if !fired {
						fired, expireNext = true, true
					}
				}
				mc := m
				mc.mono = func() time.Time {
					if expireNext {
						expireNext = false
						return deadline
					}
					return start
				}
				switch {
				case tc.expireAfterStat:
					lstatSessionFile = func(path string) (os.FileInfo, error) {
						info, err := origLstat(path)
						if path == execPath {
							expire()
						}
						return info, err
					}
				case tc.expireAfterRemoval != "":
					removeSessionFile = func(path string) error {
						err := origRemove(path)
						if path == tc.expireAfterRemoval && err == nil {
							expire()
						}
						return err
					}
				default:
					afterSessionFileRead(t, prefix, expire)
					// Expiry after the generation read must stop cleanup before it looks at
					// .execution: a stat under OFF, or an exact-record read under ON.
					lstatSessionFile = func(path string) (os.FileInfo, error) {
						if path == execPath && fired {
							t.Errorf("cleanup at %s stat .execution after expiry", tc.name)
						}
						return origLstat(path)
					}
					origStat := exactRecordStat
					t.Cleanup(func() { exactRecordStat = origStat })
					exactRecordStat = func(path string) (os.FileInfo, exactRecordID, error) {
						if path == execPath && fired {
							t.Errorf("cleanup at %s read the exact record after expiry", tc.name)
						}
						return origStat(path)
					}
				}
				if ok, err := mc.cleanupExpiredEnd(prefix, 2, deadline, tc.succession); ok || !errors.Is(err, os.ErrDeadlineExceeded) || !fired {
					t.Fatalf("cleanup at %s deadline = (%v, %v), step reached = %v", tc.name, ok, err, fired)
				}
				// Each guard stops the removal right after it, so later files survive.
				for _, path := range tc.kept {
					if _, err := os.Lstat(path); err != nil {
						t.Fatalf("cleanup at %s removed %s past deadline: %v", tc.name, filepath.Base(path), err)
					}
				}
			})
		}

		// Explicit P2 #2 regression: <hash>=3, .ended=2, shim G=3 prior=2 keeps .ended under OFF,
		// then retires cleanly upon re-enable ON.
		prefixShim := m.name("claude", "shim-veto")
		execShim := executionPath(prefixShim)
		markerShim := prefixShim + ".ended"
		if err := os.WriteFile(prefixShim, []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeTestExecutionRecord(t, m, "claude", "shim-veto", sessionproof.Record{
			Version:          sessionproof.FormatVersion,
			Origin:           sessionproof.OriginShim,
			Generation:       3,
			ExecutionID:      testExecutionID("8"),
			PriorGeneration:  2,
			PriorExecutionID: testExecutionID("7"),
		})
		_ = os.WriteFile(markerShim, []byte("2\n"), 0o600)
		old := clock.Add(-memoryAge - time.Hour)
		_ = os.Chtimes(markerShim, old, old)
		denyExecutionOpen(t, execShim)
		snapOff, err := (&Sessions{tokenPath: filepath.Join(filepath.Dir(m.dir), "hub.token"), memory: m}).InspectEvidence("claude", "shim-veto", clock.Add(hookLockBudget), false, true)
		if err != nil || snapOff.EndedState != sessionproof.FileValid || snapOff.Ended != 2 || snapOff.Generation != 3 {
			t.Fatalf("OFF retirement dropped shim veto: %+v, %v", snapOff, err)
		}
		if _, err := os.Lstat(execShim); err != nil {
			t.Fatalf("OFF dropped .execution unexpectedly: %v", err)
		}
		// Re-enable ON: exact record read parses prior<=2 and retires <hash>=3, .execution, and .ended.
		generationFileOpen = OpenGenerationFile
		exactRecordOpen = openExactRecordFile
		snapOn, err := (&Sessions{tokenPath: filepath.Join(filepath.Dir(m.dir), "hub.token"), memory: m}).InspectEvidence("claude", "shim-veto", clock.Add(hookLockBudget), true, true)
		if err != nil || snapOn.EndedState != sessionproof.FileAbsent || snapOn.GenerationState != sessionproof.FileAbsent || snapOn.RecordState != sessionproof.FileAbsent {
			t.Fatalf("ON re-enable did not retire shim veto: %+v, %v", snapOn, err)
		}
	})
}

// refreshedFileInfo reports a file as modified at modTime.
type refreshedFileInfo struct {
	os.FileInfo
	modTime time.Time
}

func (i refreshedFileInfo) ModTime() time.Time { return i.modTime }

func TestOFFImmunityAndIndependentInspectAndForgetAndPrune(t *testing.T) {
	t.Run("readExactRecordDeadline states and deadline expiry after ErrNotExist", func(t *testing.T) {
		dir := t.TempDir()
		absent := filepath.Join(dir, "absent.execution")
		clock := time.Unix(1_800_000_000, 0)
		deadline := clock.Add(10 * time.Millisecond)

		origStat := exactRecordStat
		origOpen := exactRecordOpen
		t.Cleanup(func() {
			exactRecordStat = origStat
			exactRecordOpen = origOpen
		})
		exactRecordStat = func(string) (os.FileInfo, exactRecordID, error) {
			clock = deadline
			return nil, exactRecordID{}, os.ErrNotExist
		}
		if _, _, err := readExactRecordDeadline(absent, func() time.Time { return clock }, deadline); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("readExactRecordDeadline expired after stat ErrNotExist = %v", err)
		}
		exactRecordStat = origStat

		// Open-time ErrNotExist race (absent vs dangling symlink) + deadline expiry.
		vanish := filepath.Join(dir, "vanish.execution")
		if err := os.WriteFile(vanish, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		exactRecordOpen = func(p string, _ exactRecordID) (*os.File, error) {
			_ = os.Remove(p)
			return nil, os.ErrNotExist
		}
		if _, st, err := readExactRecordDeadline(vanish, nil, time.Time{}); err != nil || st != sessionproof.FileAbsent {
			t.Fatalf("vanished file on open = (%v, %v), want FileAbsent/nil", st, err)
		}
		clock = time.Unix(1_800_000_000, 0)
		if err := os.WriteFile(vanish, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		exactRecordOpen = func(string, exactRecordID) (*os.File, error) {
			clock = deadline
			return nil, os.ErrNotExist
		}
		if _, _, err := readExactRecordDeadline(vanish, func() time.Time { return clock }, deadline); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("open ErrNotExist deadline = %v, want ErrDeadlineExceeded", err)
		}
		clock = time.Unix(1_800_000_000, 0)
		exactRecordOpen = func(p string, id exactRecordID) (*os.File, error) {
			clock = deadline
			return origOpen(p, id)
		}
		if _, _, err := readExactRecordDeadline(vanish, func() time.Time { return clock }, deadline); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("post-open ErrDeadlineExceeded = %v, want ErrDeadlineExceeded", err)
		}
		if runtime.GOOS != "windows" {
			exactRecordOpen = func(p string, _ exactRecordID) (*os.File, error) {
				_ = os.Remove(p)
				if err := os.Symlink(filepath.Join(dir, "missing"), p); err != nil {
					t.Fatal(err)
				}
				return nil, os.ErrNotExist
			}
			if _, st, err := readExactRecordDeadline(vanish, nil, time.Time{}); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
				t.Fatalf("dangling symlink race = (%v, %v), want FileDamaged", st, err)
			}
		}
		exactRecordOpen = origOpen

		// exactRecordStat unexpected non-ENOENT error counts as damaged.
		exactRecordStat = func(string) (os.FileInfo, exactRecordID, error) {
			return nil, exactRecordID{}, os.ErrPermission
		}
		if _, st, err := readExactRecordDeadline(vanish, nil, time.Time{}); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
			t.Fatalf("stat permission err = (%v, %v), want FileDamaged", st, err)
		}
		exactRecordStat = origStat

		// Directory at .execution is damaged, not absent.
		dirPath := filepath.Join(dir, "dir.execution")
		if err := os.MkdirAll(dirPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, st, err := readExactRecordDeadline(dirPath, nil, time.Time{}); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
			t.Fatalf("dir execution = (%v, %v), want FileDamaged/ErrInvalidRecord", st, err)
		}

		if runtime.GOOS != "windows" {
			dangling := filepath.Join(dir, "dangling.execution")
			if err := os.Symlink(filepath.Join(dir, "missing-target"), dangling); err != nil {
				t.Fatal(err)
			}
			if _, st, err := readExactRecordDeadline(dangling, nil, time.Time{}); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
				t.Fatalf("dangling symlink = (%v, %v), want FileDamaged/ErrInvalidRecord", st, err)
			}
		}
	})

	t.Run("InspectEvidence independent reads, absent dir, OFF immunity, and deadline exits", func(t *testing.T) {
		token := filepath.Join(t.TempDir(), "hub.token")
		s := NewSessions(token)
		// Empty client/session and absent sessions dir have no side effects.
		if snap, err := s.InspectEvidence("", "s", time.Time{}, true, true); err != nil || snap != (sessionproof.Snapshot{}) {
			t.Fatalf("empty client snapshot = (%+v, %v)", snap, err)
		}
		for _, on := range []bool{false, true} {
			snap, err := s.InspectEvidence("claude", "s", time.Time{}, on, true)
			if err != nil {
				t.Fatalf("absent dir inspect(on=%v) = %v", on, err)
			}
			wantRec := sessionproof.FileSkipped
			if on {
				wantRec = sessionproof.FileAbsent
			}
			if snap.GenerationState != sessionproof.FileAbsent || snap.EndedState != sessionproof.FileAbsent || snap.RecordState != wantRec {
				t.Fatalf("absent dir snap(on=%v) = %+v", on, snap)
			}
			if _, statErr := os.Lstat(s.Dir()); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("InspectEvidence created sessions dir on absent session: %v", statErr)
			}
		}
		// Already-expired caller deadline stops before directory or lock I/O on both OFF and ON.
		past := time.Now().Add(-time.Second)
		if _, err := s.InspectEvidence("claude", "s", past, false, false); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("InspectEvidence OFF expired = %v, want ErrDeadlineExceeded", err)
		}
		if _, err := s.InspectEvidence("claude", "s", past, true, false); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("InspectEvidence ON expired = %v, want ErrDeadlineExceeded", err)
		}

		// Bad dir path returns lock error cleanly.
		fileParent := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(fileParent, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		badS := NewSessions(filepath.Join(fileParent, "sessions", "hub.token"))
		if _, err := badS.InspectEvidence("claude", "s", time.Time{}, false, false); err == nil {
			t.Fatal("expected InspectEvidence error when sessions dir parent is a file")
		}

		// Damaged <hash> must not hide valid .ended (or valid .execution under ON).
		clock := time.Unix(1_800_000_000, 0)
		s.memory.now = func() time.Time { return clock }
		s.memory.mono = func() time.Time { return clock }
		if err := s.Protect(); err != nil {
			t.Fatal(err)
		}
		prefix := s.memory.name("claude", "independent")
		if err := os.WriteFile(prefix, []byte("not-a-gen"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(prefix+".ended", []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		rec3 := sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 3, ExecutionID: testExecutionID("d")}
		writeTestExecutionRecord(t, s.memory, "claude", "independent", rec3)

		snap, err := s.InspectEvidence("claude", "independent", clock.Add(hookLockBudget), true, false)
		if err != nil {
			t.Fatalf("InspectEvidence damaged hash = %v", err)
		}
		if snap.GenerationState != sessionproof.FileDamaged ||
			snap.EndedState != sessionproof.FileValid || snap.Ended != 3 ||
			snap.RecordState != sessionproof.FileValid || snap.Record != rec3 {
			t.Fatalf("damaged hash hid other states: %+v", snap)
		}

		// Damaged .ended must not hide valid <hash>, and damaged .execution must not hide valid .ended.
		if err := os.WriteFile(prefix, []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(executionPath(prefix), []byte(`{"version":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snap, err = s.InspectEvidence("claude", "independent", clock.Add(hookLockBudget), true, false)
		if err != nil {
			t.Fatalf("InspectEvidence damaged execution = %v", err)
		}
		if snap.GenerationState != sessionproof.FileValid || snap.Generation != 3 ||
			snap.RecordState != sessionproof.FileDamaged ||
			snap.EndedState != sessionproof.FileValid || snap.Ended != 3 {
			t.Fatalf("damaged execution hid states: %+v", snap)
		}
		if err := os.WriteFile(prefix+".ended", []byte("bad\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		snap, err = s.InspectEvidence("claude", "independent", clock.Add(hookLockBudget), true, false)
		if err != nil || snap.EndedState != sessionproof.FileDamaged || snap.Generation != 3 {
			t.Fatalf("damaged .ended snapshot = (%+v, %v)", snap, err)
		}

		// Expire at the operations between InspectEvidence's independent reads.
		prefix2 := s.memory.name("claude", "deadline-steps")
		marker := prefix2 + ".ended"
		start := clock
		old := start.Add(-memoryAge - time.Hour)
		deadline := start.Add(hookLockBudget)
		for _, tc := range []struct {
			name         string
			cleanExpired bool
		}{
			{"initial marker", true},
			{"during cleanup", true},
			{"post-cleanup reread", true},
			{"generation read", false},
			{"execution read", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if err := os.WriteFile(prefix2, []byte("2\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				writeTestExecutionRecord(t, s.memory, "claude", "deadline-steps", sessionproof.Record{
					Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
					Generation: 2, ExecutionID: testExecutionID("e"),
				})
				if err := os.WriteFile(marker, []byte("2\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(marker, old, old); err != nil {
					t.Fatal(err)
				}

				// Keep the fake clock monotonic so hitting deadline leaves zero remaining time
				// (no second try) and verify that each guard stops before the next file step.
				m := s.memory
				expired := false
				expire := func() { expired = true }
				m.mono = func() time.Time {
					if expired {
						return deadline
					}
					return start
				}
				origLstat, origRemove, origOpen, origExactStat := lstatSessionFile, removeSessionFile, generationFileOpen, exactRecordStat
				t.Cleanup(func() {
					clock = start
					lstatSessionFile, removeSessionFile, generationFileOpen, exactRecordStat = origLstat, origRemove, origOpen, origExactStat
				})
				var openedAfterExpiry, removedAfterExpiry, exactStatAfterExpiry bool
				generationFileOpen = func(path string) (*os.File, error) {
					if expired {
						openedAfterExpiry = true
					}
					return origOpen(path)
				}
				exactRecordStat = func(path string) (os.FileInfo, exactRecordID, error) {
					if expired {
						exactStatAfterExpiry = true
					}
					return origExactStat(path)
				}
				switch tc.name {
				case "initial marker":
					// The wall clock timestamps the acquired lock before the first read.
					m.now = func() time.Time {
						expire()
						return start
					}
				case "during cleanup":
					prefixReads := 0
					afterSessionFileRead(t, prefix2, func() {
						prefixReads++
						if prefixReads == 2 {
							expire()
						}
					})
					removeSessionFile = func(path string) error {
						if expired {
							removedAfterExpiry = true
						}
						return origRemove(path)
					}
				case "generation read":
					afterSessionFileRead(t, marker, expire)
				case "post-cleanup reread":
					// Report every removal as done without touching the file, so that a
					// scanner holding one cannot end the cleanup before the marker.
					removeSessionFile = func(path string) error {
						if path == marker {
							expire()
						}
						return nil
					}
				case "execution read":
					afterSessionFileRead(t, prefix2, expire)
				}
				if _, err := m.inspectEvidenceDeadline("claude", "deadline-steps", deadline, true, tc.cleanExpired); !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("inspect expiry = %v, want ErrDeadlineExceeded", err)
				}
				if !expired || openedAfterExpiry || removedAfterExpiry || exactStatAfterExpiry {
					t.Fatalf("guard did not stop at %s: expired=%t opened=%t removed=%t exactStat=%t", tc.name, expired, openedAfterExpiry, removedAfterExpiry, exactStatAfterExpiry)
				}
			})
		}
	})

	t.Run("forgetEvidence and pruneWithSuccession ON and OFF", func(t *testing.T) {
		clock := time.Now()
		m := fileMemory{dir: filepath.Join(t.TempDir(), "sessions"), now: func() time.Time { return clock }, mono: func() time.Time { return clock }, restrict: config.OwnerOnly}

		// OFF: forgetEvidence cleans <= floor .execution by name without opening, keeps > floor.
		m.Remember("claude", "off-end", 2)
		execOff := writeTestExecutionRecord(t, m, "claude", "off-end", sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: testExecutionID("1")})
		_ = os.WriteFile(execOff, []byte("{corrupt-off"), 0o600) // corrupt bytes must still be unlinked without open under OFF
		denyExecutionOpen(t, execOff)
		if got := m.forgetEvidence("claude", "off-end", 2, time.Time{}, false); got != "" {
			t.Fatalf("forgetEvidence OFF = %q", got)
		}
		if _, err := os.Lstat(execOff); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("forgetEvidence OFF kept corrupt .execution: %v", err)
		}
		if got := m.forget("claude", "off-end", 0); got != "" {
			t.Fatalf("forget(0) = %q", got)
		}
		// Newer proof (> floor) protects both <hash> and .execution under OFF.
		m.Remember("claude", "off-keep", 4)
		execKeep := writeTestExecutionRecord(t, m, "claude", "off-keep", sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 4, ExecutionID: testExecutionID("2")})
		denyExecutionOpen(t, execKeep)
		if got := m.forgetEvidence("claude", "off-keep", 2, time.Time{}, false); got != "" {
			t.Fatalf("forgetEvidence OFF keep = %q", got)
		}
		if _, err := os.Lstat(execKeep); err != nil {
			t.Fatalf("forgetEvidence OFF deleted newer .execution: %v", err)
		}

		// Damaged <hash> returns "" after recording .ended without touching .execution.
		pDmg := m.name("claude", "dmg-hash")
		_ = os.WriteFile(pDmg, []byte("bad"), 0o600)
		if got := m.forgetEvidence("claude", "dmg-hash", 2, time.Time{}, false); got != "" {
			t.Fatalf("forgetEvidence on damaged hash = %q", got)
		}

		// ON: forgetEvidence deletes matching valid .execution, preserves damaged or newer .execution.
		m.rememberWithSuccession("claude", "on-end", 2, time.Time{}, true)
		execOn := writeTestExecutionRecord(t, m, "claude", "on-end", sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: testExecutionID("3")})
		if got := m.forgetEvidence("claude", "on-end", 2, time.Time{}, true); got != "" {
			t.Fatalf("forgetEvidence ON = %q", got)
		}
		if _, err := os.Lstat(execOn); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("forgetEvidence ON left .execution behind: %v", err)
		}

		m.rememberWithSuccession("claude", "on-dmg", 2, time.Time{}, true)
		execOnDmg := executionPath(m.name("claude", "on-dmg"))
		_ = os.WriteFile(execOnDmg, []byte("{corrupt-on"), 0o600)
		if got := m.forgetEvidence("claude", "on-dmg", 2, time.Time{}, true); got != "" {
			t.Fatalf("forgetEvidence ON damaged = %q", got)
		}
		if _, err := os.Lstat(execOnDmg); err != nil {
			t.Fatalf("forgetEvidence ON removed damaged .execution instead of preserving damage: %v", err)
		}

		// pruneWithSuccession: aged .ended expires cleanly under OFF/ON; young <hash> or existing .ended protects .execution;
		// orphaned aged .execution is pruned; non-expired .ended or readEndMarkerDeadline deadline expiry exits cleanly.
		mPrune := fileMemory{dir: filepath.Join(t.TempDir(), "sessions"), now: func() time.Time { return clock }, mono: func() time.Time { return clock }, restrict: config.OwnerOnly}
		mPrune.Remember("claude", "active", 4)
		execActive := writeTestExecutionRecord(t, mPrune, "claude", "active", sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 4, ExecutionID: testExecutionID("4")})
		old := clock.Add(-memoryAge - time.Hour)
		_ = os.Chtimes(execActive, old, old) // young <hash> must protect aged .execution

		mPrune.Remember("claude", "ended-young", 2)
		mPrune.Forget("claude", "ended-young", 2)
		execEnded := writeTestExecutionRecord(t, mPrune, "claude", "ended-young", sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: testExecutionID("5")})
		_ = os.Chtimes(execEnded, old, old) // young .ended protects aged .execution even when <hash> is absent until .ended expires

		execOrphan := writeTestExecutionRecord(t, mPrune, "claude", "orphan", sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 1, ExecutionID: testExecutionID("6")})
		_ = os.Chtimes(execOrphan, old, old)

		// Aged damaged .ended stays in place and is observed; expired valid .ended cleans via cleanupExpiredEnd.
		dmgEnded := mPrune.name("claude", "dmg-ended") + ".ended"
		_ = os.WriteFile(dmgEnded, []byte("bad"), 0o600)
		_ = os.Chtimes(dmgEnded, old, old)

		mPrune.Remember("claude", "aged-ended", 2)
		_ = os.WriteFile(mPrune.name("claude", "aged-ended")+".ended", []byte("2"), 0o600)
		execAgedEnd := writeTestExecutionRecord(t, mPrune, "claude", "aged-ended", sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: testExecutionID("7")})
		_ = os.Chtimes(mPrune.name("claude", "aged-ended"), old, old)
		_ = os.Chtimes(mPrune.name("claude", "aged-ended")+".ended", old, old)
		_ = os.Chtimes(execAgedEnd, old, old)

		var observed []string
		if err := mPrune.pruneWithSuccession(time.Time{}, true, func(note string) {
			observed = append(observed, note)
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(execActive); err != nil {
			t.Fatalf("prune deleted active session's .execution: %v", err)
		}
		if _, err := os.Lstat(execEnded); err != nil {
			t.Fatalf("prune bypassed fresh .ended and deleted .execution: %v", err)
		}
		if _, err := os.Lstat(execOrphan); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("prune left orphaned stale .execution: %v", err)
		}
		if _, err := os.Lstat(dmgEnded); err != nil {
			t.Fatalf("prune deleted damaged aged .ended: %v", err)
		}
		if len(observed) != 1 || observed[0] != damagedGenerationObservation(dmgEnded) {
			t.Fatalf("observed = %v, want [%s]", observed, damagedGenerationObservation(dmgEnded))
		}
		if _, err := os.Lstat(execAgedEnd); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("prune left expired ended .execution: %v", err)
		}
		if _, err := os.Lstat(mPrune.name("claude", "aged-ended") + ".ended"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("prune left expired .ended: %v", err)
		}

		// Runner SessionStart records damaged .ended observation during prune and leaves file in place.
		getenv := failureEnv(t)
		root := gitRepo(t)
		rm := sessionsFor(getenv)
		_ = rm.directory()
		hookDmgEnded := rm.name("claude", "sess-dmg") + ".ended"
		_ = os.WriteFile(hookDmgEnded, []byte("bad\n"), 0o600)
		_ = os.Chtimes(hookDmgEnded, old, old)
		_ = (Runner{
			ClientName: "claude", EventName: "SessionStart", Stdin: strings.NewReader(`{"session_id":"sess-new","cwd":` + quote(root) + `,"hook_event_name":"SessionStart"}`),
			Hub: &recoveryHub{generation: 1}, Memory: rm, Getenv: getenv, after: never, logAfter: never,
		}).Run()
		if _, err := os.Lstat(hookDmgEnded); err != nil {
			t.Fatalf("SessionStart prune removed damaged .ended: %v", err)
		}
		notes, nerr := ReadRecentObservations(getenv("IRIS_TOKEN_FILE"), 10)
		if nerr != nil || len(notes) != 1 || notes[0].Error != damagedGenerationObservation(hookDmgEnded) {
			t.Fatalf("SessionStart observations = %+v, %v", notes, nerr)
		}

		// Valid .ended touched fresh after ReadDir is skipped during prune, and readEndMarkerDeadline expiry exits prune cleanly.
		mRace := fileMemory{dir: filepath.Join(t.TempDir(), "sessions"), now: func() time.Time { return clock }, mono: func() time.Time { return clock }, restrict: config.OwnerOnly}
		_ = mRace.directory()
		raceEnded := mRace.name("claude", "fresh-before-lock") + ".ended"
		_ = os.WriteFile(raceEnded, []byte("2"), 0o600)
		_ = os.Chtimes(raceEnded, old, old)
		// ReadDir sees the aged marker; the check under the lock sees it refreshed. The file
		// itself stays aged, so no write to it can meet a scanner's handle.
		origStat := statSessionReadFile
		t.Cleanup(func() { statSessionReadFile = origStat })
		statSessionReadFile = func(f *os.File) (os.FileInfo, error) {
			info, err := origStat(f)
			if f.Name() == raceEnded && err == nil {
				info = refreshedFileInfo{FileInfo: info, modTime: clock}
			}
			return info, err
		}
		if err := mRace.pruneWithSuccession(clock.Add(hookLockBudget), true, nil); err != nil {
			t.Fatal(err)
		}
		statSessionReadFile = origStat
		if _, err := os.Lstat(raceEnded); err != nil {
			t.Fatalf("prune removed non-expired .ended: %v", err)
		}

		// Expire once, at the first clock read after the aged marker is opened. If prune
		// fell back to a read without a deadline, later reads would see time before the
		// deadline and cleanup would remove the marker. Prune must not reopen it.
		deadline := clock.Add(hookLockBudget)
		opens, expireNext := 0, false
		origOpen := generationFileOpen
		t.Cleanup(func() { generationFileOpen = origOpen })
		generationFileOpen = func(path string) (*os.File, error) {
			f, err := origOpen(path)
			if path == raceEnded {
				opens++
				if opens == 1 {
					expireNext = true
				}
			}
			return f, err
		}
		mExpire := mRace
		mExpire.mono = func() time.Time {
			if expireNext {
				expireNext = false
				return deadline
			}
			return clock
		}
		if err := mExpire.pruneWithSuccession(deadline, true, nil); err != nil {
			t.Fatal(err)
		}
		generationFileOpen = origOpen
		if opens != 1 {
			t.Fatalf("prune opened the aged .ended marker %d times, want once", opens)
		}
		if _, err := os.Lstat(raceEnded); err != nil {
			t.Fatalf("prune deleted .ended after deadline expired in readEndMarkerDeadline: %v", err)
		}
		// Expiry between Lstat and Remove in ON pruneWithSuccession leaves stale entry untouched.
		mLstatExp := fileMemory{dir: filepath.Join(t.TempDir(), "sessions"), now: func() time.Time { return clock }, mono: func() time.Time { return clock }, restrict: config.OwnerOnly}
		_ = mLstatExp.directory()
		staleFile := filepath.Join(mLstatExp.dir, "stale-entry")
		_ = os.WriteFile(staleFile, []byte("1"), 0o600)
		_ = os.Chtimes(staleFile, old, old)
		pruneClock := clock
		pruneDeadline := pruneClock.Add(hookLockBudget)
		origLstat := lstatSessionFile
		t.Cleanup(func() { lstatSessionFile = origLstat })
		lstatSessionFile = func(p string) (os.FileInfo, error) {
			info, err := origLstat(p)
			if p == staleFile {
				pruneClock = pruneDeadline
			}
			return info, err
		}
		mLstatExp.mono = func() time.Time { return pruneClock }
		if err := mLstatExp.pruneWithSuccession(pruneDeadline, true, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(staleFile); err != nil {
			t.Fatalf("prune ON deleted staleFile after deadline expired during Lstat: %v", err)
		}
	})
}
