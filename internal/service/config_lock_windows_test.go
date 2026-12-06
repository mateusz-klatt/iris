package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A path Windows cannot name is refused before any file is opened.
func TestOpenWindowsConfigurationRefusesAnUnnamablePath(t *testing.T) {
	f, err := openConfigurationForRead("service\x00.json")
	if f != nil {
		_ = f.Close()
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Path != "service\x00.json" {
		t.Fatalf("a path with a NUL was not refused with its path: %v", err)
	}
}

// A symbolic link at the lock path is opened as the link itself and refused, and its target
// is never created or locked.
func TestLockConfigurationRefusesALinkedLockOnWindows(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "service.json")
	target := filepath.Join(dir, "elsewhere")
	if err := os.Symlink(target, settings+".lock"); err != nil {
		t.Skipf("this account cannot create symbolic links: %v", err)
	}
	unlock, err := LockConfiguration(settings)
	if unlock != nil {
		unlock()
		t.Fatal("locked through a link")
	}
	if err == nil {
		t.Fatal("linked lock was not refused")
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("the link target was created: %v", err)
	}
}

// A device, such as NUL, opens but is not a regular file, so it is refused as settings on any
// account, with or without the right to create symbolic links.
func TestReadConfigurationRefusesADevice(t *testing.T) {
	if raw, err := ReadConfiguration("NUL"); err == nil || !strings.Contains(err.Error(), "must be a regular file") {
		t.Fatalf("read %q from a device: %v", raw, err)
	}
}
