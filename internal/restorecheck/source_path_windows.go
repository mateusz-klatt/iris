package restorecheck

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func resolveBackupPath(path string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved, nil
	}
	// Go's path walk can reject a directory junction that Windows follows when opening
	// the file. The handle still lets us inspect sidecars beside the actual target.
	return resolveOpenedBackupPath(path)
}

func resolveOpenedBackupPath(path string) (string, error) {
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
