//go:build windows

package hook

import (
	"os"
	"runtime"
	"time"

	"golang.org/x/sys/windows"
)

const sessionsLockOpenFlags = windows.O_FILE_FLAG_OVERLAPPED

// Windows inherits the sessions directory's owner-only DACL and has no Unix umask to repair.
var protectSessionsLock = func(*os.File) error { return nil }

var (
	newSessionsLockEvent     = func() (windows.Handle, error) { return windows.CreateEvent(nil, 1, 0, nil) }
	submitSessionsLock       = windows.LockFileEx
	waitForSessionsLockEvent = windows.WaitForSingleObject
	sessionsLockFileTime     = windows.GetFileTime
)

func touchSessionsLock(f *os.File, now time.Time) {
	handle := windows.Handle(f.Fd())
	var mod windows.Filetime
	if err := sessionsLockFileTime(handle, nil, nil, &mod); err == nil && !needsTimeRefresh(time.Unix(0, mod.Nanoseconds()), now) {
		return
	}
	ts := windows.NsecToFiletime(now.UnixNano())
	_ = windows.SetFileTime(handle, nil, &ts, &ts)
}

// Windows mode bits cannot prove the owner DACL, so keep publishing the
// protected temporary file without calling Lstat.
func (fileMemory) refreshAttention(string) bool { return false }

func waitSessionsLock(f *os.File, deadline time.Time, now func() time.Time) bool {
	event, err := newSessionsLockEvent()
	if err != nil {
		return closeIfLockFailed(f, false)
	}
	// The low bit keeps the lock completion off Go's I/O completion port even if Fd
	// could not detach the handle. Go's overlapped files only signal explicit events.
	handle := windows.Handle(f.Fd())
	op := &windows.Overlapped{HEvent: event | 1}
	var pin runtime.Pinner
	pin.Pin(op)
	finish := func() {
		pin.Unpin()
		_ = windows.CloseHandle(event)
	}
	err = submitSessionsLock(handle, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, op)
	if err != windows.ERROR_IO_PENDING {
		finish()
		return closeIfLockFailed(f, err == nil)
	}

	// WaitForSingleObject takes milliseconds. Round down to stay within the deadline.
	remaining := max(0, deadline.Sub(now())) / time.Millisecond
	ms := uint32(min(remaining, windows.INFINITE-1))
	if status, _ := waitForSessionsLockEvent(event, ms); status == windows.WAIT_OBJECT_0 {
		var transferred uint32
		err := windows.GetOverlappedResult(handle, op, &transferred, false)
		finish()
		return closeIfLockFailed(f, err == nil)
	}

	// CancelIoEx requests cancellation without waiting for completion. Keep the handle
	// and OVERLAPPED alive until the request is reaped, outside the hook's deadline.
	_ = windows.CancelIoEx(handle, op)
	go func() {
		var transferred uint32
		_ = windows.GetOverlappedResult(handle, op, &transferred, true)
		finish()
		// Closing also releases a grant that raced with cancellation.
		_ = f.Close()
	}()
	return false
}
