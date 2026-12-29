//go:build !windows

package hook

import (
	"os"
	"time"
)

func replaceSessionFileDeadline(oldpath, newpath string, deadline time.Time, _ bool, now func() time.Time, _ func(time.Duration)) error {
	if deadlineExpired(now, deadline) {
		return os.ErrDeadlineExceeded
	}
	return os.Rename(oldpath, newpath)
}

func takeSessionFileDeadline(oldpath, newpath string, deadline time.Time, now func() time.Time) error {
	return replaceSessionFileDeadline(oldpath, newpath, deadline, false, now, nil)
}
