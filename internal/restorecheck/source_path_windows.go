package restorecheck

import (
	"os"

	"golang.org/x/sys/windows"
)

func resolveBackupPath(path string) (string, error) {
	// Resolve the file Windows actually opens. A path walk can follow an alias before
	// handling a .. component and resolve to a different file.
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	return resolvedBackupHandlePath(windows.Handle(file.Fd()))
}

func resolvedBackupHandlePath(handle windows.Handle) (string, error) {
	buf := make([]uint16, windows.MAX_PATH)
	for {
		// Zero requests a normalized DOS path, which can retain an extended path prefix.
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if n < uint32(len(buf)) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		// A short buffer returns the required size, including the terminating NUL.
		buf = make([]uint16, n)
	}
}
