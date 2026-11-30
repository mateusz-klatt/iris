//go:build windows

package hook

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const windowsSessionsWaitTestBudget = 5 * time.Second

func windowsSessionsLockWait(t *testing.T) (fileMemory, *os.File, func()) {
	t.Helper()
	m := newFileMemory(t)
	unlock, err := m.lock(0)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(unlock)
	t.Cleanup(release)
	f, err := os.OpenFile(filepath.Join(m.dir, sessionsLock), os.O_RDWR|sessionsLockOpenFlags, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	return m, f, release
}

func TestWindowsSessionsLockWaitAcquiresAfterRelease(t *testing.T) {
	m, waiter, release := windowsSessionsLockWait(t)
	pending := false
	if !waitSessionsLock(waiter, time.Now().Add(windowsSessionsWaitTestBudget), func() time.Time {
		// The wait clock is consulted only after Windows queues the contended request.
		pending = true
		release()
		return time.Now()
	}) {
		t.Fatal("queued waiter did not take the released lock")
	}
	defer func() { _ = waiter.Close() }()
	if !pending {
		t.Fatal("the contended lock was not queued")
	}
	if unlock, err := m.lock(0); !errors.Is(err, failSessionsLock) {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("queued waiter did not gain exclusive ownership: %v", err)
	}
}

func TestWindowsSessionsLockWaitExpiresWithHolderStillLocked(t *testing.T) {
	m, waiter, release := windowsSessionsLockWait(t)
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
	deadline := time.Unix(1_000, 0)
	pending := false
	if waitSessionsLock(waiter, deadline, func() time.Time {
		pending = true
		return deadline
	}) {
		_ = waiter.Close()
		t.Fatal("queued waiter acquired after its deadline while another handle held the lock")
	}
	if !pending {
		t.Fatal("the contended lock failed before entering the bounded wait")
	}
	newSessionsLockEvent = original
	status, err := windows.WaitForSingleObject(completed, uint32(windowsSessionsWaitTestBudget/time.Millisecond))
	if err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("expired request did not complete while the holder still owned the lock: status %d, %v", status, err)
	}
	release()
	unlock, err := m.lock(windowsSessionsWaitTestBudget)
	if err != nil {
		t.Fatalf("a new acquisition failed after the expired wait and release: %v", err)
	}
	unlock()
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
