//go:build linux || darwin

package service

import (
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A lock path that opens but is not a regular file, such as a FIFO left in its place, is refused
// and closed rather than locked, so no writer can believe it holds the configuration.
func TestLockConfigurationRefusesANonRegularLock(t *testing.T) {
	settings := filepath.Join(t.TempDir(), "service.json")
	if err := unix.Mkfifo(settings+".lock", 0o600); err != nil {
		t.Fatal(err)
	}
	unlock, err := LockConfiguration(settings)
	if unlock != nil {
		unlock()
		t.Fatal("locked a FIFO")
	}
	if err == nil || !strings.Contains(err.Error(), "must be a regular file") || !strings.Contains(err.Error(), "lock service configuration") {
		t.Fatalf("non-regular lock was not refused with context: %v", err)
	}
}
