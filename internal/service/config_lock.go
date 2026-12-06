//go:build linux || darwin || windows

package service

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/mateusz-klatt/iris/internal/config"
)

// lockReplacedAttempts bounds how often a lock replaced between its open and its lock is
// opened again before LockConfiguration gives up.
const lockReplacedAttempts = 3

var (
	errLockNotRegular = errors.New("service lock must be a regular file")
	// lstatConfigurationLock is the process boundary for reading what the lock path names now.
	lstatConfigurationLock = os.Lstat
)

// LockConfiguration waits for exclusive access to a service settings path.
// The lock lives beside the settings so replacing the settings cannot release
// it. Keep the lock file in place for other writers. Unlock is idempotent.
//
// The lock is opened without following a link, checked by its handle and, once
// locked, compared with what the path names now. A lock replaced in between is
// opened again, so two writers never hold locks on different files.
func LockConfiguration(settingsPath string) (unlock func(), err error) {
	if settingsPath == "" {
		return nil, errors.New("service settings path is empty")
	}
	path := filepath.Clean(settingsPath) + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create service lock directory: %w", err)
	}
	for attempt := 1; ; attempt++ {
		file, err := openConfigurationLock(path)
		if err != nil {
			return nil, fmt.Errorf("open service lock: %w", err)
		}
		held, err := lockOpenedConfiguration(file, path)
		if held {
			return sync.OnceFunc(func() {
				unlockConfigurationFile(file)
				_ = file.Close()
			}), nil
		}
		// Closing the file releases a lock it may hold.
		_ = file.Close()
		if err == nil && attempt == lockReplacedAttempts {
			err = errors.New("service lock was replaced while locking")
		}
		if err != nil {
			return nil, fmt.Errorf("lock service configuration %s: %w", path, err)
		}
	}
}

// lockOpenedConfiguration locks file when it is a regular file, and keeps the lock only
// while path still names that file. It reports false with no error when the path was
// replaced or removed in between.
func lockOpenedConfiguration(file *os.File, path string) (bool, error) {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false, errLockNotRegular
	}
	if err = lockConfigurationFile(file); err == nil {
		if current, statErr := lstatConfigurationLock(path); statErr != nil || !os.SameFile(info, current) {
			return false, nil
		}
		err = config.OwnerOnly(path)
	}
	return err == nil, err
}

// ReadConfiguration reads service settings no larger than settingsLimit. It does not follow
// a link, does not wait on a FIFO and, on Windows, lets a writer replace the file while it
// is open. A missing file reports an error that matches os.ErrNotExist.
func ReadConfiguration(path string) ([]byte, error) {
	file, err := openConfigurationForRead(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("service settings must be a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, settingsLimit+1))
	if len(raw) > settingsLimit {
		raw, err = nil, errors.New("service settings are too large")
	}
	return raw, err
}

// settingsLimit is far above any real service.json, which holds four short values.
const settingsLimit = 64 << 10
