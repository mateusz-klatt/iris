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

func TestWindowsRefreshAttentionKeepsAndReplaces(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()

	newAttentionFile := func(t *testing.T, session string, now time.Time) (fileMemory, string) {
		t.Helper()
		m := newFileMemory(t)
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

	t.Run("keeps unchanged owner-only file through one handle and throttles time refresh", func(t *testing.T) {
		now := time.Unix(1_750_000_000, 0)
		m, path := newAttentionFile(t, "keep", now)
		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}

		// Spy on every handle operation to confirm checks and time refresh share one handle.
		origOpen, origInfo, origType, origOwner, origSetTime := openAttentionFile, attentionFileInfo, attentionFileType, attentionOwnerOnly, setAttentionFileTime
		t.Cleanup(func() {
			openAttentionFile, attentionFileInfo, attentionFileType, attentionOwnerOnly, setAttentionFileTime = origOpen, origInfo, origType, origOwner, origSetTime
		})
		var opened, infoH, typeH, ownerH, setTimeH windows.Handle
		var openCount, setTimeCount int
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
			openCount, setTimeCount = 0, 0
			opened, infoH, typeH, ownerH, setTimeH = 0, 0, 0, 0, 0
			if err := m.updateAttention("claude", "keep", func(*toldState) bool { return true }); err != nil {
				t.Fatalf("updateAttention(recent): %v", err)
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(ts) {
				t.Fatalf("recent file changed: same=%t mtime=%v want=%v err=%v", os.SameFile(before, after), after.ModTime(), ts, err)
			}
			if openCount != 1 || infoH != opened || typeH != opened || ownerH != opened || setTimeCount != 0 {
				t.Fatalf("handle checks: opens=%d setTime=%d handles=(%v,%v,%v,%v)", openCount, setTimeCount, opened, infoH, typeH, ownerH)
			}
		}

		// Past 24 h old or future refreshes the same handle in place.
		for _, ts := range []time.Time{now.Add(-48 * time.Hour), now.Add(25 * time.Hour)} {
			if err := os.Chtimes(path, ts, ts); err != nil {
				t.Fatal(err)
			}
			openCount, setTimeCount = 0, 0
			opened, infoH, typeH, ownerH, setTimeH = 0, 0, 0, 0, 0
			if err := m.updateAttention("claude", "keep", func(*toldState) bool { return true }); err != nil {
				t.Fatalf("updateAttention(stale): %v", err)
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(now) {
				t.Fatalf("stale file not refreshed in place: same=%t mtime=%v want=%v err=%v", os.SameFile(before, after), after.ModTime(), now, err)
			}
			if openCount != 1 || infoH != opened || typeH != opened || ownerH != opened || setTimeCount != 1 || setTimeH != opened {
				t.Fatalf("stale handle checks: opens=%d setTime=%d handles=(%v,%v,%v,%v,%v)", openCount, setTimeCount, opened, infoH, typeH, ownerH, setTimeH)
			}
		}
	})

	t.Run("updateAttention ignores temp prep error only when unchanged and kept", func(t *testing.T) {
		now := time.Unix(1_750_000_000, 0)
		m, path := newAttentionFile(t, "prep", now)
		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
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
		after, err := os.Lstat(path)
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("unchanged owner-only file was replaced despite prep error: %v, %v", after, err)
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
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.updateAttention("claude", "hardlink", func(*toldState) bool { return true }); err != nil {
				t.Fatal(err)
			}
			after, err := os.Lstat(path)
			if err != nil || os.SameFile(before, after) {
				t.Fatalf("hard-linked attention file was not replaced: %v, %v", after, err)
			}
			linkInfo, err := os.Lstat(secondLink)
			if err != nil || !os.SameFile(before, linkInfo) {
				t.Fatalf("second link no longer points at original file: %v, %v", linkInfo, err)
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
				before, err := os.Lstat(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := m.updateAttention("claude", "dacl-"+tc.name, func(*toldState) bool { return true }); err != nil {
					t.Fatal(err)
				}
				after, err := os.Lstat(path)
				if err != nil || os.SameFile(before, after) {
					t.Fatalf("%s attention file was not replaced: %v, %v", tc.name, after, err)
				}
				if !m.refreshAttention(path) {
					t.Fatalf("replaced %s file did not pass refreshAttention", tc.name)
				}
			})
		}

		t.Run("real symlink when permitted", func(t *testing.T) {
			now := time.Unix(1_750_000_000, 0)
			m := newFileMemory(t)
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
			targetInfo, err := os.Lstat(target)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.updateAttention("claude", "symlink", func(*toldState) bool { return true }); err != nil {
				t.Fatal(err)
			}
			after, err := os.Lstat(path)
			if err != nil || !after.Mode().IsRegular() || os.SameFile(targetInfo, after) {
				t.Fatalf("symlinked attention file was not replaced with regular file: %v, %v", after, err)
			}
		})
	})

	t.Run("rejects every error and non-regular or wrong-owner condition", func(t *testing.T) {
		now := time.Unix(1_750_000_000, 0)
		m, path := newAttentionFile(t, "faults", now)

		if m.refreshAttention("bad\x00path") {
			t.Fatal("NUL path was accepted")
		}
		if m.refreshAttention(filepath.Join(m.dir, "missing.attention")) {
			t.Fatal("missing file was accepted")
		}
		if m.refreshAttention(m.dir) {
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
				if m.refreshAttention(path) {
					t.Fatalf("%s was accepted", tc.name)
				}
			})
		}
	})
}
