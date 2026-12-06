package service

import (
	"os"

	"golang.org/x/sys/windows"
)

// openConfigurationLock opens or creates the lock without following a link: a reparse point
// at the path is opened itself, and its handle then fails the regular-file check.
func openConfigurationLock(path string) (*os.File, error) {
	return openWindowsConfiguration(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.OPEN_ALWAYS)
}

// openConfigurationForRead shares delete access, so a writer can rename or remove the
// settings while a reader has them open.
func openConfigurationForRead(path string) (*os.File, error) {
	return openWindowsConfiguration(path, windows.GENERIC_READ, windows.OPEN_EXISTING)
}

func openWindowsConfiguration(path string, access, disposition uint32) (*os.File, error) {
	// Errors name the path, as os.OpenFile's do; errors.Is still sees the cause.
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(name, access, share, nil, disposition, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

func lockConfigurationFile(file *os.File) error {
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &windows.Overlapped{})
}

func unlockConfigurationFile(file *os.File) {
	_ = windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &windows.Overlapped{})
}
