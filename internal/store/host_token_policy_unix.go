//go:build !windows

package store

import (
	"errors"
	"os"
	"path/filepath"
)

var syncHostTokenMarkerDirectory = func(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func publishHostTokenMarkerFile(temporary, path string) error {
	if err := os.Link(temporary, path); err != nil {
		return err
	}
	return syncPublishedHostTokenMarker(path, false)
}

// Keep the marker visible on sync failure. A later startup retries this barrier
// even if enforcement was already saved in a prepared SQLite database.
func syncPublishedHostTokenMarker(path string, _ bool) error {
	return syncHostTokenMarkerDirectory(filepath.Dir(path))
}
