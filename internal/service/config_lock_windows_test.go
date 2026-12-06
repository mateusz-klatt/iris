package service

import (
	"os"
	"path/filepath"
	"testing"
)

// A path Windows cannot name is refused before any file is opened.
func TestOpenWindowsConfigurationRefusesAnUnnamablePath(t *testing.T) {
	if f, err := openConfigurationForRead("service\x00.json"); err == nil {
		_ = f.Close()
		t.Fatal("opened a path with a NUL")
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
