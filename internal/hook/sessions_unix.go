//go:build !windows

package hook

import (
	"os"
	"syscall"
	"time"
)

const sessionsLockOpenFlags = 0

func waitSessionsLock(f *os.File, deadline time.Time, now func() time.Time) bool {
	return closeIfLockFailed(f, pollSessionsLock(f, deadline, now, time.Sleep))
}

var (
	statSessionsLock  = (*os.File).Stat
	attentionOwnerUID = os.Geteuid
)

func touchSessionsLock(f *os.File, now time.Time) {
	if info, err := statSessionsLock(f); err == nil && !needsTimeRefresh(info.ModTime(), now) {
		return
	}
	_ = os.Chtimes(f.Name(), now, now)
}

// Keep an unchanged attention file only when it is a private regular file with
// a single link owned by this process; otherwise let updateAttention replace it.
func (m fileMemory) refreshAttention(path, _ string, deadline time.Time) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode() != 0o600 {
		return false
	}
	st := info.Sys().(*syscall.Stat_t)
	if st.Uid != uint32(attentionOwnerUID()) || uint64(st.Nlink) != 1 {
		return false
	}
	now := m.clock()()
	if !needsTimeRefresh(info.ModTime(), now) {
		return true
	}
	if deadlineExpired(m.monoClock(), deadline) {
		return false
	}
	return os.Chtimes(path, now, now) == nil
}

// protectSessionsLock normalizes permissions on the open file rather than a path another
// process could replace. Keeping the OS call injectable also exercises refusal and close.
var protectSessionsLock = func(f *os.File) error { return f.Chmod(0o600) }
