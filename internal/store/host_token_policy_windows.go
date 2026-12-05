package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func publishHostTokenMarkerFile(temporary, path string) error {
	from, err := hostTokenMarkerWindowsPath(temporary)
	if err != nil {
		return err
	}
	to, err := hostTokenMarkerWindowsPath(path)
	if err != nil {
		return err
	}
	// Both names are in the same directory. With only WRITE_THROUGH, Win32
	// refuses an existing target and cannot fall back to a cross-volume copy.
	if err := windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "move", Old: temporary, New: path, Err: err}
	}
	return nil
}

func hostTokenMarkerWindowsPath(path string) (*uint16, error) {
	path = filepath.Clean(path)
	// Startup already resolved the database and marker to absolute paths.
	// The Win32 extended namespace preserves long paths without a manifest.
	switch {
	case strings.HasPrefix(path, `\\?\`), strings.HasPrefix(path, `\\.\`), strings.HasPrefix(path, `\??\`):
	case strings.HasPrefix(path, `\\`):
		path = `\\?\UNC\` + strings.TrimPrefix(path, `\\`)
	default:
		path = `\\?\` + path
	}
	return windows.UTF16PtrFromString(path)
}

// Windows exposes a file flush here. Use it when startup relies on the marker
// alone. Once SQLite also requires enforcement, reopening the marker for
// writing offers no additional directory durability.
func syncPublishedHostTokenMarker(path string, modeCommitted bool) error {
	if modeCommitted {
		return nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return errors.Join(syncHostTokenMarkerFile(file), file.Close())
}
