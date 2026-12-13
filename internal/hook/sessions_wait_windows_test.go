//go:build windows

package hook

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"golang.org/x/sys/windows"
)

const windowsSessionsWaitTestBudget = 5 * time.Second

func holdWindowsSessionsLock(t *testing.T) (fileMemory, func()) {
	t.Helper()
	m := newFileMemory(t)
	unlock, err := m.lock(0)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(unlock)
	t.Cleanup(release)
	return m, release
}

func windowsSessionsLockWait(t *testing.T) (fileMemory, *os.File, func()) {
	t.Helper()
	m, release := holdWindowsSessionsLock(t)
	f, err := os.OpenFile(filepath.Join(m.dir, sessionsLock), os.O_RDWR|sessionsLockOpenFlags, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	return m, f, release
}

func TestWindowsSessionsLockWaitAcquiresAfterRelease(t *testing.T) {
	m, release := holdWindowsSessionsLock(t)
	queued := make(chan struct{})
	markQueued := sync.OnceFunc(func() { close(queued) })
	originalWait := waitForSessionsLockEvent
	t.Cleanup(func() { waitForSessionsLockEvent = originalWait })
	waitForSessionsLockEvent = func(event windows.Handle, ms uint32) (uint32, error) {
		// Only an ERROR_IO_PENDING result reaches this wait on the kernel event.
		markQueued()
		return originalWait(event, ms)
	}

	var unlock func()
	var err error
	done := make(chan struct{})
	go func() {
		unlock, err = m.lock(windowsSessionsWaitTestBudget)
		close(done)
	}()
	select {
	case <-queued:
	case <-done:
		t.Error("contended acquisition returned before the kernel queued it")
	case <-time.After(windowsSessionsWaitTestBudget + time.Second):
		t.Error("contended acquisition did not reach the pending checkpoint")
	}
	release()
	<-done
	if unlock != nil {
		t.Cleanup(unlock)
	}
	if err != nil || unlock == nil {
		t.Fatalf("queued waiter did not take the released lock: %v", err)
	}
	if unlock, err := m.lock(0); !errors.Is(err, failSessionsLock) {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("queued waiter did not gain exclusive ownership: %v", err)
	}
}

func TestWindowsSessionsLockWaitExpiresWithHolderStillLocked(t *testing.T) {
	m, release := holdWindowsSessionsLock(t)
	original := newSessionsLockEvent
	t.Cleanup(func() { newSessionsLockEvent = original })
	var completed windows.Handle
	newSessionsLockEvent = func() (windows.Handle, error) {
		event, err := original()
		if err != nil {
			return 0, err
		}
		// Keep the completion observable after the waiter closes its own handle.
		process := windows.CurrentProcess()
		if err := windows.DuplicateHandle(process, event, process, &completed, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
			_ = windows.CloseHandle(event)
			t.Errorf("duplicate the completion event: %v", err)
			return 0, err
		}
		t.Cleanup(func() { _ = windows.CloseHandle(completed) })
		return event, nil
	}
	originalWait := waitForSessionsLockEvent
	t.Cleanup(func() { waitForSessionsLockEvent = originalWait })
	var waitMS, waitStatus uint32
	var waitErr error
	waitForSessionsLockEvent = func(event windows.Handle, ms uint32) (uint32, error) {
		waitMS = ms
		waitStatus, waitErr = originalWait(event, ms)
		return waitStatus, waitErr
	}

	// Keep the budget a whole number of milliseconds at the native wait boundary.
	// The kernel wait and the elapsed time measurement still use real time.
	started := time.Now()
	m.mono = func() time.Time { return started }
	unlock, err := m.lock(sessionsLockTimeoutTestBudget)
	elapsed := time.Since(started)
	if unlock != nil {
		unlock()
	}
	assertSessionsLockTimedOut(t, err, elapsed)
	if want := uint32(sessionsLockTimeoutTestBudget / time.Millisecond); waitMS != want || waitStatus != uint32(windows.WAIT_TIMEOUT) || waitErr != nil {
		t.Fatalf("native wait used %d ms, returned status %d, %v; want %d ms and WAIT_TIMEOUT", waitMS, waitStatus, waitErr, want)
	}

	status, err := windows.WaitForSingleObject(completed, uint32(windowsSessionsWaitTestBudget/time.Millisecond))
	if err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("expired request did not complete while the holder still owned the lock: status %d, %v", status, err)
	}
	release()
	unlock, err = m.lock(0)
	if err != nil {
		t.Fatalf("a new acquisition failed after the expired wait and release: %v", err)
	}
	unlock()
}

func TestWindowsSessionsLockWaitClosesFileOnSynchronousError(t *testing.T) {
	_, waiter, release := windowsSessionsLockWait(t)
	release()
	originalSubmit := submitSessionsLock
	originalWait := waitForSessionsLockEvent
	t.Cleanup(func() {
		submitSessionsLock = originalSubmit
		waitForSessionsLockEvent = originalWait
	})
	submitted, waited := false, false
	submitSessionsLock = func(windows.Handle, uint32, uint32, uint32, uint32, *windows.Overlapped) error {
		submitted = true
		return windows.ERROR_LOCK_VIOLATION
	}
	waitForSessionsLockEvent = func(event windows.Handle, _ uint32) (uint32, error) {
		waited = true
		return originalWait(event, 0)
	}
	if waitSessionsLock(waiter, time.Now().Add(windowsSessionsWaitTestBudget), time.Now) {
		_ = waiter.Close()
		t.Fatal("acquisition succeeded despite the injected submission error")
	}
	if !submitted || waited {
		t.Fatalf("synchronous error path submitted = %t, waited = %t", submitted, waited)
	}
	if fd := waiter.Fd(); fd != ^uintptr(0) {
		t.Fatalf("synchronous submission error left the lock file open: %v", fd)
	}
}

func TestWindowsSessionsLockWaitClosesFileWhenEventCreationFails(t *testing.T) {
	_, waiter, _ := windowsSessionsLockWait(t)
	original := newSessionsLockEvent
	t.Cleanup(func() { newSessionsLockEvent = original })
	newSessionsLockEvent = func() (windows.Handle, error) { return 0, windows.ERROR_NOT_ENOUGH_MEMORY }
	deadline := time.Now().Add(windowsSessionsWaitTestBudget)
	if waitSessionsLock(waiter, deadline, time.Now) {
		_ = waiter.Close()
		t.Fatal("the waiter acquired the lock despite failing to create a completion event")
	}
	if fd := waiter.Fd(); fd != ^uintptr(0) {
		t.Fatalf("event creation failure left the lock file open: %v", fd)
	}
}

func TestWindowsSessionsLockWaitClosesFileOnCancelledCompletion(t *testing.T) {
	_, waiter, _ := windowsSessionsLockWait(t)
	handle := windows.Handle(waiter.Fd())
	deadline := time.Now().Add(windowsSessionsWaitTestBudget)
	var cancelErr error
	if waitSessionsLock(waiter, deadline, func() time.Time {
		cancelErr = windows.CancelIoEx(handle, nil)
		return time.Now()
	}) {
		_ = waiter.Close()
		t.Fatal("a cancelled pending request acquired the lock")
	}
	if cancelErr != nil {
		t.Fatalf("could not cancel the pending wait: %v", cancelErr)
	}
	if fd := waiter.Fd(); fd != ^uintptr(0) {
		t.Fatalf("the failed wait left its lock file open: %v", fd)
	}
}

func TestWindowsSessionsLockRejectsLateAcquireOnlyGrant(t *testing.T) {
	m := newFileMemory(t)
	release, err := m.lock(0)
	if err != nil {
		t.Fatal(err)
	}
	release()

	start := time.Unix(1_000, 0)
	clockReads := 0
	m.mono = func() time.Time {
		clockReads++
		if clockReads == 1 {
			return start
		}
		return start.Add(hookLockBudget)
	}
	m.now = func() time.Time {
		t.Error("an expired acquisition tried to refresh the lock timestamp")
		return start
	}
	if unlock, err := m.lock(hookLockBudget); !errors.Is(err, failSessionsLock) || unlock != nil {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("late acquireOnly grant was accepted: %v", err)
	}

	m.now, m.mono = nil, nil
	unlock, err := m.lock(0)
	if err != nil {
		t.Fatalf("the discarded grant left the lock held: %v", err)
	}
	unlock()
}

func TestWindowsTouchSessionsLockThrottlesFromOpenHandle(t *testing.T) {
	m := newFileMemory(t)
	now := time.Unix(1_750_000_000, 0)
	m.now, m.mono = func() time.Time { return now }, func() time.Time { return now }
	lockPath := filepath.Join(m.dir, sessionsLock)

	unlock, err := m.lock(hookLockBudget)
	if err != nil {
		t.Fatal(err)
	}
	unlock()

	for _, tc := range []struct {
		name string
		ts   time.Time
	}{
		{"recent past", now.Add(-time.Hour)},
		{"recent future", now.Add(time.Hour)},
	} {
		t.Run("keeps "+tc.name, func(t *testing.T) {
			if err := os.Chtimes(lockPath, tc.ts, tc.ts); err != nil {
				t.Fatal(err)
			}
			unlock, err := m.lock(hookLockBudget)
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			if info, err := os.Stat(lockPath); err != nil || !info.ModTime().Equal(tc.ts) {
				t.Fatalf("mtime changed for %s: got %v, want %v (err=%v)", tc.name, info.ModTime(), tc.ts, err)
			}
		})
	}

	for _, tc := range []struct {
		name string
		ts   time.Time
	}{
		{"2 days old", now.Add(-48 * time.Hour)},
		{"25 hours in future", now.Add(25 * time.Hour)},
	} {
		t.Run("refreshes "+tc.name, func(t *testing.T) {
			if err := os.Chtimes(lockPath, tc.ts, tc.ts); err != nil {
				t.Fatal(err)
			}
			unlock, err := m.lock(hookLockBudget)
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			if info, err := os.Stat(lockPath); err != nil || !info.ModTime().Equal(now) {
				t.Fatalf("mtime not refreshed for %s: got %v, want %v (err=%v)", tc.name, info.ModTime(), now, err)
			}
		})
	}

	t.Run("refreshes when GetFileTime fails", func(t *testing.T) {
		recent := now.Add(-time.Hour)
		if err := os.Chtimes(lockPath, recent, recent); err != nil {
			t.Fatal(err)
		}
		orig := sessionsLockFileTime
		t.Cleanup(func() { sessionsLockFileTime = orig })
		sessionsLockFileTime = func(windows.Handle, *windows.Filetime, *windows.Filetime, *windows.Filetime) error {
			return windows.ERROR_ACCESS_DENIED
		}
		unlock, err := m.lock(hookLockBudget)
		if err != nil {
			t.Fatal(err)
		}
		unlock()
		if info, err := os.Stat(lockPath); err != nil || !info.ModTime().Equal(now) {
			t.Fatalf("GetFileTime failure did not refresh mtime: got %v, want %v (err=%v)", info.ModTime(), now, err)
		}
	})
}

func TestWindowsRefreshAttentionAlwaysReplaces(t *testing.T) {
	m := newFileMemory(t)
	now := time.Unix(1_750_000_000, 0)
	m.now, m.mono = func() time.Time { return now }, func() time.Time { return now }
	if err := m.updateAttention("claude", "s", func(s *toldState) bool {
		s.Rev = 3
		return true
	}); err != nil {
		t.Fatal(err)
	}
	path := m.counts("claude", "s")
	if m.refreshAttention(path) {
		t.Fatal("Windows refreshAttention returned true without DACL verification")
	}
	prepFailure := errors.New("temp prep failed")
	brokenPrep := m
	brokenPrep.restrict = func(p string) error {
		if p != m.dir {
			return prepFailure
		}
		return config.OwnerOnly(p)
	}
	if err := brokenPrep.updateAttention("claude", "s", func(*toldState) bool { return true }); !errors.Is(err, prepFailure) {
		t.Fatalf("Windows unchanged updateAttention = %v, want %v", err, prepFailure)
	}
}
