//go:build !windows

package hook

import (
	"os"
	"time"
)

const sessionsLockOpenFlags = 0

func waitSessionsLock(f *os.File, deadline time.Time, now func() time.Time) bool {
	return closeIfLockFailed(f, pollSessionsLock(f, deadline, now, time.Sleep))
}

func touchSessionsLock(f *os.File, now time.Time) { _ = os.Chtimes(f.Name(), now, now) }

// protectSessionsLock normalizes permissions on the open file rather than a path another
// process could replace. Keeping the OS call injectable also exercises refusal and close.
var protectSessionsLock = func(f *os.File) error { return f.Chmod(0o600) }
