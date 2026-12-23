//go:build windows

package hook

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"golang.org/x/sys/windows"
)

const windowsSessionsWaitTestBudget = 5 * time.Second

// newWaitingMemory has the computer's clock and no pause of its own, so it waits for the sessions
// lock the way a hook does.
func newWaitingMemory(t *testing.T) fileMemory {
	t.Helper()
	m := newFileMemory(t)
	m.mono, m.pause = nil, nil
	return m
}

func holdWindowsSessionsLock(t *testing.T) (fileMemory, func()) {
	t.Helper()
	m := newWaitingMemory(t)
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
	m := newWaitingMemory(t)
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
	m := newWaitingMemory(t)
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

type windowsFileID struct {
	vol   uint32
	idxHi uint32
	idxLo uint32
}

// readWindowsFileID captures a file's volume serial and index immediately through
// one handle, avoiding os.Lstat's lazy file-ID lookup on Windows.
func readWindowsFileID(t *testing.T, path string) windowsFileID {
	t.Helper()
	pathp, err := windows.UTF16PtrFromString(extendedWindowsPath(path))
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(
		pathp,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		t.Fatal(err)
	}
	return windowsFileID{
		vol:   info.VolumeSerialNumber,
		idxHi: info.FileIndexHigh,
		idxLo: info.FileIndexLow,
	}
}

func TestWindowsRefreshAttentionKeepsAndReplaces(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()

	newAttentionFile := func(t *testing.T, session string, now time.Time) (fileMemory, string) {
		t.Helper()
		m := newWaitingMemory(t)
		m.now = func() time.Time { return now }
		m.mono = func() time.Time { return now }
		if err := m.updateAttention("claude", session, func(s *toldState) bool {
			s.Rev = 3
			return true
		}); err != nil {
			t.Fatal(err)
		}
		path := m.counts("claude", session)
		if err := os.Chtimes(path, now, now); err != nil {
			t.Fatal(err)
		}
		return m, path
	}

	t.Run("deadline stops each filesystem step", func(t *testing.T) {
		steps := []string{"open", "file info", "file type", "owner ACL", "read", "EOF read", "set time"}
		for i, skipped := range steps {
			t.Run(skipped, func(t *testing.T) {
				now := time.Unix(1_750_000_000, 0)
				m, path := newAttentionFile(t, "deadline", now)
				old := now.Add(-48 * time.Hour)
				if err := os.Chtimes(path, old, old); err != nil {
					t.Fatal(err)
				}
				deadline := now.Add(time.Millisecond)
				var calls []string
				m.mono = func() time.Time {
					if len(calls) >= i {
						return deadline
					}
					return now
				}
				origOpen, origInfo, origType, origOwner, origRead, origSetTime := openAttentionFile, attentionFileInfo, attentionFileType, attentionOwnerOnly, readAttentionFile, setAttentionFileTime
				t.Cleanup(func() {
					openAttentionFile, attentionFileInfo, attentionFileType, attentionOwnerOnly, readAttentionFile, setAttentionFileTime = origOpen, origInfo, origType, origOwner, origRead, origSetTime
				})
				openAttentionFile = func(name *uint16, access, share uint32, sa *windows.SecurityAttributes, mode, attrs uint32, template windows.Handle) (windows.Handle, error) {
					calls = append(calls, "open")
					return origOpen(name, access, share, sa, mode, attrs, template)
				}
				attentionFileInfo = func(h windows.Handle, data *windows.ByHandleFileInformation) error {
					calls = append(calls, "file info")
					return origInfo(h, data)
				}
				attentionFileType = func(h windows.Handle) (uint32, error) {
					calls = append(calls, "file type")
					return origType(h)
				}
				attentionOwnerOnly = func(h windows.Handle) bool {
					calls = append(calls, "owner ACL")
					return origOwner(h)
				}
				reads := 0
				readAttentionFile = func(h windows.Handle, buf []byte, n *uint32, op *windows.Overlapped) error {
					calls = append(calls, steps[4+reads])
					reads++
					return origRead(h, buf, n, op)
				}
				setAttentionFileTime = func(h windows.Handle, created, accessed, modified *windows.Filetime) error {
					calls = append(calls, "set time")
					return origSetTime(h, created, accessed, modified)
				}
				if m.refreshAttention(path, (toldState{Rev: 3}).line()+"\n", deadline) {
					t.Fatal("attention refresh succeeded at the deadline")
				}
				if !slices.Equal(calls, steps[:i]) {
					t.Fatalf("filesystem calls = %v, want %v", calls, steps[:i])
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if !info.ModTime().Equal(old) {
					t.Fatalf("modification time = %v, want %v", info.ModTime(), old)
				}
			})
		}
	})

	t.Run("keeps unchanged owner-only file through one handle and throttles time refresh", func(t *testing.T) {
		now := time.Unix(1_750_000_000, 0)
		m, path := newAttentionFile(t, "keep", now)
		beforeID := readWindowsFileID(t, path)

		// Spy on every handle operation to confirm checks, content read, and time refresh share one handle.
		origOpen, origInfo, origType, origOwner, origRead, origSetTime := openAttentionFile, attentionFileInfo, attentionFileType, attentionOwnerOnly, readAttentionFile, setAttentionFileTime
		t.Cleanup(func() {
			openAttentionFile, attentionFileInfo, attentionFileType, attentionOwnerOnly, readAttentionFile, setAttentionFileTime = origOpen, origInfo, origType, origOwner, origRead, origSetTime
		})
		var opened, infoH, typeH, ownerH, readH, setTimeH windows.Handle
		var openCount, readCount, setTimeCount int
		openAttentionFile = func(name *uint16, access, mode uint32, sa *windows.SecurityAttributes, createmode, attrs uint32, templatefile windows.Handle) (windows.Handle, error) {
			openCount++
			h, err := origOpen(name, access, mode, sa, createmode, attrs, templatefile)
			opened = h
			return h, err
		}
		attentionFileInfo = func(h windows.Handle, data *windows.ByHandleFileInformation) error {
			infoH = h
			return origInfo(h, data)
		}
		attentionFileType = func(h windows.Handle) (uint32, error) {
			typeH = h
			return origType(h)
		}
		attentionOwnerOnly = func(h windows.Handle) bool {
			ownerH = h
			return origOwner(h)
		}
		readAttentionFile = func(h windows.Handle, p []byte, done *uint32, ov *windows.Overlapped) error {
			readCount++
			readH = h
			return origRead(h, p, done, ov)
		}
		setAttentionFileTime = func(h windows.Handle, ctime, atime, wtime *windows.Filetime) error {
			setTimeCount++
			setTimeH = h
			return origSetTime(h, ctime, atime, wtime)
		}

		// Within 24 h past or future, updateAttention keeps the file without replacing or calling SetFileTime.
		for _, ts := range []time.Time{now.Add(-time.Hour), now.Add(time.Hour)} {
			if err := os.Chtimes(path, ts, ts); err != nil {
				t.Fatal(err)
			}
			openCount, readCount, setTimeCount = 0, 0, 0
			opened, infoH, typeH, ownerH, readH, setTimeH = 0, 0, 0, 0, 0, 0
			if err := m.updateAttention("claude", "keep", func(*toldState) bool { return true }); err != nil {
				t.Fatalf("updateAttention(recent): %v", err)
			}
			after, err := os.Lstat(path)
			afterID := readWindowsFileID(t, path)
			if err != nil || afterID != beforeID || !after.ModTime().Equal(ts) {
				t.Fatalf("recent file changed: before=%+v after=%+v mtime=%v want=%v err=%v", beforeID, afterID, after.ModTime(), ts, err)
			}
			if openCount != 1 || readCount == 0 || infoH != opened || typeH != opened || ownerH != opened || readH != opened || setTimeCount != 0 {
				t.Fatalf("handle checks: opens=%d reads=%d setTime=%d handles=(%v,%v,%v,%v,%v)", openCount, readCount, setTimeCount, opened, infoH, typeH, ownerH, readH)
			}
		}

		// Past 24 h old or future refreshes the same handle in place.
		for _, ts := range []time.Time{now.Add(-48 * time.Hour), now.Add(25 * time.Hour)} {
			if err := os.Chtimes(path, ts, ts); err != nil {
				t.Fatal(err)
			}
			openCount, readCount, setTimeCount = 0, 0, 0
			opened, infoH, typeH, ownerH, readH, setTimeH = 0, 0, 0, 0, 0, 0
			if err := m.updateAttention("claude", "keep", func(*toldState) bool { return true }); err != nil {
				t.Fatalf("updateAttention(stale): %v", err)
			}
			after, err := os.Lstat(path)
			afterID := readWindowsFileID(t, path)
			if err != nil || afterID != beforeID || !after.ModTime().Equal(now) {
				t.Fatalf("stale file not refreshed in place: before=%+v after=%+v mtime=%v want=%v err=%v", beforeID, afterID, after.ModTime(), now, err)
			}
			if openCount != 1 || readCount == 0 || infoH != opened || typeH != opened || ownerH != opened || readH != opened || setTimeCount != 1 || setTimeH != opened {
				t.Fatalf("stale handle checks: opens=%d reads=%d setTime=%d handles=(%v,%v,%v,%v,%v,%v)", openCount, readCount, setTimeCount, opened, infoH, typeH, ownerH, readH, setTimeH)
			}
		}
	})

	t.Run("replaces file swapped between initial read and checked handle", func(t *testing.T) {
		want := (toldState{Rev: 3}).line() + "\n"
		for _, tc := range []struct {
			name    string
			swapped string
		}{
			{"different content", (toldState{Rev: 99}).line() + "\n"},
			{"trailing extra bytes", want + "extra\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				now := time.Unix(1_750_000_000, 0)
				session := "swap-" + tc.name
				m, path := newAttentionFile(t, session, now)
				other := filepath.Join(m.dir, "swapped-owner-only")
				if err := os.WriteFile(other, []byte(tc.swapped), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := config.OwnerOnly(other); err != nil {
					t.Fatal(err)
				}
				otherID := readWindowsFileID(t, other)

				origOpen := openAttentionFile
				t.Cleanup(func() { openAttentionFile = origOpen })
				swappedOnce := false
				openAttentionFile = func(name *uint16, access, mode uint32, sa *windows.SecurityAttributes, createmode, attrs uint32, templatefile windows.Handle) (windows.Handle, error) {
					if !swappedOnce {
						swappedOnce = true
						if err := os.Rename(other, path); err != nil {
							t.Fatalf("swap attention file before handle open: %v", err)
						}
					}
					return origOpen(name, access, mode, sa, createmode, attrs, templatefile)
				}

				if err := m.updateAttention("claude", session, func(*toldState) bool { return true }); err != nil {
					t.Fatalf("updateAttention after path swap: %v", err)
				}
				if !swappedOnce {
					t.Fatal("openAttentionFile was not called")
				}
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Fatalf("content after swap = %q (%v), want %q", got, err, want)
				}
				if afterID := readWindowsFileID(t, path); afterID == otherID {
					t.Fatalf("swapped file was kept instead of replaced: id=%+v", afterID)
				}
			})
		}
	})

	t.Run("checked handle blocks rename, delete, and write until keep decision", func(t *testing.T) {
		now := time.Unix(1_750_000_000, 0)
		m, path := newAttentionFile(t, "share-mode", now)
		want := (toldState{Rev: 3}).line() + "\n"
		beforeID := readWindowsFileID(t, path)
		origOwner := attentionOwnerOnly
		t.Cleanup(func() { attentionOwnerOnly = origOwner })
		var checked bool
		var renameErr, removeErr, writeErr, readErr error
		var readRaw []byte
		attentionOwnerOnly = func(h windows.Handle) bool {
			checked = true
			renameErr = os.Rename(path, path+".moved")
			removeErr = os.Remove(path)
			if wf, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
				_ = wf.Close()
			} else {
				writeErr = err
			}
			readRaw, readErr = os.ReadFile(path)
			return origOwner(h)
		}
		if err := m.updateAttention("claude", "share-mode", func(*toldState) bool { return true }); err != nil {
			t.Fatalf("updateAttention: %v", err)
		}
		if !checked {
			t.Fatal("attentionOwnerOnly was not called")
		}
		if renameErr == nil || removeErr == nil || writeErr == nil {
			t.Fatalf("open handle allowed mutation: renameErr=%v removeErr=%v writeErr=%v", renameErr, removeErr, writeErr)
		}
		if readErr != nil || string(readRaw) != want {
			t.Fatalf("open handle blocked concurrent read: %q (%v)", readRaw, readErr)
		}
		if afterID := readWindowsFileID(t, path); afterID != beforeID {
			t.Fatalf("unchanged file was not kept: before=%+v after=%+v", beforeID, afterID)
		}
	})

	t.Run("updateAttention ignores temp prep error only when unchanged and kept", func(t *testing.T) {
		now := time.Unix(1_750_000_000, 0)
		m, path := newAttentionFile(t, "prep", now)
		beforeID := readWindowsFileID(t, path)
		prepFailure := errors.New("temp prep failed")
		brokenPrep := m
		brokenPrep.restrict = func(p string) error {
			if p != m.dir {
				return prepFailure
			}
			return config.OwnerOnly(p)
		}
		// Unchanged valid owner-only file reaches updateAttention's keep-in-place return nil.
		if err := brokenPrep.updateAttention("claude", "prep", func(*toldState) bool { return true }); err != nil {
			t.Fatalf("unchanged owner-only file failed on temp prep error: %v", err)
		}
		if afterID := readWindowsFileID(t, path); afterID != beforeID {
			t.Fatalf("unchanged owner-only file was replaced despite prep error: before=%+v after=%+v", beforeID, afterID)
		}
		// Changed content must still replace and surface the temp prep error.
		if err := brokenPrep.updateAttention("claude", "prep", func(s *toldState) bool {
			s.Rev = 4
			return true
		}); !errors.Is(err, prepFailure) {
			t.Fatalf("changed file = %v, want %v", err, prepFailure)
		}
	})

	t.Run("replaces hard link, exposed DACL, unprotected DACL, and symlink", func(t *testing.T) {
		t.Run("hard link", func(t *testing.T) {
			now := time.Unix(1_750_000_000, 0)
			m, path := newAttentionFile(t, "hardlink", now)
			secondLink := filepath.Join(filepath.Dir(m.dir), "second-link")
			if err := os.Link(path, secondLink); err != nil {
				t.Fatal(err)
			}
			beforeID := readWindowsFileID(t, path)
			if err := m.updateAttention("claude", "hardlink", func(*toldState) bool { return true }); err != nil {
				t.Fatal(err)
			}
			if afterID := readWindowsFileID(t, path); afterID == beforeID {
				t.Fatalf("hard-linked attention file was not replaced: id=%+v", afterID)
			}
			if linkID := readWindowsFileID(t, secondLink); linkID != beforeID {
				t.Fatalf("second link no longer points at original file: before=%+v link=%+v", beforeID, linkID)
			}
		})

		for _, tc := range []struct {
			name      string
			sddl      string
			protected bool
		}{
			{"extra grant", "D:P(A;;FA;;;" + sid + ")(A;;FR;;;WD)", true},
			{"unprotected DACL", "D:(A;;FA;;;" + sid + ")", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				now := time.Unix(1_750_000_000, 0)
				m, path := newAttentionFile(t, "dacl-"+tc.name, now)
				sd, err := windows.SecurityDescriptorFromString(tc.sddl)
				if err != nil {
					t.Fatal(err)
				}
				acl, _, err := sd.DACL()
				if err != nil {
					t.Fatal(err)
				}
				infoFlags := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
				if tc.protected {
					infoFlags = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
				}
				if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, infoFlags, nil, nil, acl, nil); err != nil {
					t.Fatal(err)
				}
				beforeID := readWindowsFileID(t, path)
				if err := m.updateAttention("claude", "dacl-"+tc.name, func(*toldState) bool { return true }); err != nil {
					t.Fatal(err)
				}
				if afterID := readWindowsFileID(t, path); afterID == beforeID {
					t.Fatalf("%s attention file was not replaced: id=%+v", tc.name, afterID)
				}
				if !m.refreshAttention(path, (toldState{Rev: 3}).line()+"\n", time.Time{}) {
					t.Fatalf("replaced %s file did not pass refreshAttention", tc.name)
				}
			})
		}

		t.Run("real symlink when permitted", func(t *testing.T) {
			now := time.Unix(1_750_000_000, 0)
			m := newWaitingMemory(t)
			m.now, m.mono = func() time.Time { return now }, func() time.Time { return now }
			if err := m.directory(); err != nil {
				t.Fatal(err)
			}
			line := (toldState{Rev: 3}).line() + "\n"
			target := filepath.Join(filepath.Dir(m.dir), "target-attention")
			if err := os.WriteFile(target, []byte(line), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := config.OwnerOnly(target); err != nil {
				t.Fatal(err)
			}
			path := m.counts("claude", "symlink")
			if err := os.Symlink(target, path); err != nil {
				// Creating symlinks on Windows may require developer mode or elevation.
				// Reparse-point rejection is still verified unconditionally below.
				return
			}
			targetID := readWindowsFileID(t, target)
			if err := m.updateAttention("claude", "symlink", func(*toldState) bool { return true }); err != nil {
				t.Fatal(err)
			}
			after, err := os.Lstat(path)
			afterID := readWindowsFileID(t, path)
			if err != nil || !after.Mode().IsRegular() || afterID == targetID {
				t.Fatalf("symlinked attention file was not replaced with regular file: mode=%v target=%+v after=%+v err=%v", after, targetID, afterID, err)
			}
		})
	})

	t.Run("rejects every error and non-regular or wrong-owner condition", func(t *testing.T) {
		now := time.Unix(1_750_000_000, 0)
		m, path := newAttentionFile(t, "faults", now)
		want := (toldState{Rev: 3}).line() + "\n"

		if m.refreshAttention("bad\x00path", want, time.Time{}) {
			t.Fatal("NUL path was accepted")
		}
		if m.refreshAttention(filepath.Join(m.dir, "missing.attention"), want, time.Time{}) {
			t.Fatal("missing file was accepted")
		}
		if m.refreshAttention(m.dir, want, time.Time{}) {
			t.Fatal("directory was accepted")
		}

		for _, tc := range []struct {
			name  string
			stale bool
			fault func(t *testing.T)
		}{
			{
				name: "GetFileInformationByHandle error",
				fault: func(t *testing.T) {
					orig := attentionFileInfo
					t.Cleanup(func() { attentionFileInfo = orig })
					attentionFileInfo = func(windows.Handle, *windows.ByHandleFileInformation) error {
						return windows.ERROR_ACCESS_DENIED
					}
				},
			},
			{
				name: "GetFileType error",
				fault: func(t *testing.T) {
					orig := attentionFileType
					t.Cleanup(func() { attentionFileType = orig })
					attentionFileType = func(windows.Handle) (uint32, error) {
						return 0, windows.ERROR_INVALID_HANDLE
					}
				},
			},
			{
				name: "non-disk file type",
				fault: func(t *testing.T) {
					orig := attentionFileType
					t.Cleanup(func() { attentionFileType = orig })
					attentionFileType = func(windows.Handle) (uint32, error) {
						return windows.FILE_TYPE_PIPE, nil
					}
				},
			},
			{
				name: "reparse point attribute",
				fault: func(t *testing.T) {
					orig := attentionFileInfo
					t.Cleanup(func() { attentionFileInfo = orig })
					attentionFileInfo = func(h windows.Handle, data *windows.ByHandleFileInformation) error {
						if err := orig(h, data); err != nil {
							return err
						}
						data.FileAttributes |= windows.FILE_ATTRIBUTE_REPARSE_POINT
						return nil
					}
				},
			},
			{
				name: "device attribute",
				fault: func(t *testing.T) {
					orig := attentionFileInfo
					t.Cleanup(func() { attentionFileInfo = orig })
					attentionFileInfo = func(h windows.Handle, data *windows.ByHandleFileInformation) error {
						if err := orig(h, data); err != nil {
							return err
						}
						data.FileAttributes |= windows.FILE_ATTRIBUTE_DEVICE
						return nil
					}
				},
			},
			{
				name: "owner or DACL rejected",
				fault: func(t *testing.T) {
					orig := attentionOwnerOnly
					t.Cleanup(func() { attentionOwnerOnly = orig })
					attentionOwnerOnly = func(windows.Handle) bool { return false }
				},
			},
			{
				name: "ReadFile error",
				fault: func(t *testing.T) {
					orig := readAttentionFile
					t.Cleanup(func() { readAttentionFile = orig })
					readAttentionFile = func(windows.Handle, []byte, *uint32, *windows.Overlapped) error {
						return windows.ERROR_ACCESS_DENIED
					}
				},
			},
			{
				name:  "SetFileTime error",
				stale: true,
				fault: func(t *testing.T) {
					orig := setAttentionFileTime
					t.Cleanup(func() { setAttentionFileTime = orig })
					setAttentionFileTime = func(windows.Handle, *windows.Filetime, *windows.Filetime, *windows.Filetime) error {
						return windows.ERROR_ACCESS_DENIED
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ts := now.Add(-time.Hour)
				if tc.stale {
					ts = now.Add(-48 * time.Hour)
				}
				if err := os.Chtimes(path, ts, ts); err != nil {
					t.Fatal(err)
				}
				tc.fault(t)
				if m.refreshAttention(path, want, time.Time{}) {
					t.Fatalf("%s was accepted", tc.name)
				}
			})
		}
	})
}
