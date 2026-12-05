//go:build !windows

package wake

import (
	"os"

	"golang.org/x/sys/unix"
)

func lockSessionsFile(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_EX) }

func unlockSessionsFile(f *os.File) { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }
