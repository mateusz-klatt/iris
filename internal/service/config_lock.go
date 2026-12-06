//go:build linux || darwin || windows

package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/mateusz-klatt/iris/internal/config"
)

// LockConfiguration waits for exclusive access to a service settings path.
// The lock lives beside the settings so replacing the settings cannot release
// it. Keep the lock file in place for other writers. Unlock is idempotent.
func LockConfiguration(settingsPath string) (unlock func(), err error) {
	if settingsPath == "" {
		return nil, errors.New("service settings path is empty")
	}
	path := filepath.Clean(settingsPath) + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create service lock directory: %w", err)
	}
	file, err := openConfigurationLock(path)
	if err != nil {
		return nil, fmt.Errorf("open service lock: %w", err)
	}
	if err = protectConfigurationLock(path); err == nil {
		err = lockConfigurationFile(file)
	}
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("lock service configuration %s: %w", path, err)
	}
	return sync.OnceFunc(func() {
		unlockConfigurationFile(file)
		_ = file.Close()
	}), nil
}

func protectConfigurationLock(path string) error {
	// Lstat, not the open file's Stat: on Windows the open follows a link, and the lock must be
	// the file itself.
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return errors.New("service lock must be a regular file")
	}
	return config.OwnerOnly(path)
}
