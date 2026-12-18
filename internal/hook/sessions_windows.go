//go:build windows

package hook

import (
	"os"
	"runtime"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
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
	openAttentionFile        = windows.CreateFile
	attentionFileInfo        = windows.GetFileInformationByHandle
	attentionFileType        = windows.GetFileType
	attentionOwnerOnly       = config.HandleOwnedAndOwnerOnly
	readAttentionFile        = windows.ReadFile
	setAttentionFileTime     = windows.SetFileTime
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

// Keep an unchanged attention file only when one open handle (excluding write and
// delete sharing) confirms a regular, single-link non-reparse file owned by the
// current user with an owner-only DACL and the exact expected content.
func (m fileMemory) refreshAttention(path, want string, deadline time.Time) bool {
	mono := m.monoClock()
	pathp, err := windows.UTF16PtrFromString(extendedWindowsPath(path))
	if err != nil || deadlineExpired(mono, deadline) {
		return false
	}
	h, err := openAttentionFile(
		pathp,
		windows.GENERIC_READ|windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var info windows.ByHandleFileInformation
	if deadlineExpired(mono, deadline) || attentionFileInfo(h, &info) != nil {
		return false
	}
	const nonRegular = windows.FILE_ATTRIBUTE_DIRECTORY | windows.FILE_ATTRIBUTE_REPARSE_POINT | windows.FILE_ATTRIBUTE_DEVICE
	if deadlineExpired(mono, deadline) {
		return false
	}
	ft, ftErr := attentionFileType(h)
	if ftErr != nil || ft != windows.FILE_TYPE_DISK || info.FileAttributes&nonRegular != 0 || info.NumberOfLinks != 1 {
		return false
	}
	if deadlineExpired(mono, deadline) || !attentionOwnerOnly(h) {
		return false
	}
	got, err := readAttentionHandle(h, len(want), mono, deadline)
	if err != nil || string(got) != want {
		return false
	}
	now := m.clock()()
	if !needsTimeRefresh(time.Unix(0, info.LastWriteTime.Nanoseconds()), now) {
		return true
	}
	ts := windows.NsecToFiletime(now.UnixNano())
	return !deadlineExpired(mono, deadline) && setAttentionFileTime(h, nil, &ts, &ts) == nil
}

func readAttentionHandle(h windows.Handle, wantLen int, now func() time.Time, deadline time.Time) ([]byte, error) {
	buf := make([]byte, wantLen+1)
	total := 0
	for total < len(buf) {
		var n uint32
		if deadlineExpired(now, deadline) {
			return nil, os.ErrDeadlineExceeded
		}
		if err := readAttentionFile(h, buf[total:], &n, nil); err != nil {
			return nil, err
		}
		if n == 0 {
			break
		}
		total += int(n)
	}
	return buf[:total], nil
}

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
