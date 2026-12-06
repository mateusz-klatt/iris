package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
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

// symlinkOrSkip makes a symbolic link, and skips only when this account lacks the right to.
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
		t.Skipf("this account cannot create symbolic links: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// A device opens as a lock but is not a regular file, so it is refused on any account,
// with or without the right to create symbolic links.
func TestLockConfigurationRefusesADeviceLock(t *testing.T) {
	file, err := openConfigurationLock("NUL")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if held, err := lockOpenedConfiguration(file, "NUL"); held || !errors.Is(err, errLockNotRegular) {
		t.Fatalf("locked a device: %v, %v", held, err)
	}
}

// A symbolic link at the lock path is opened as the link itself and refused, and its target
// is never created or locked.
func TestLockConfigurationRefusesALinkedLockOnWindows(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "service.json")
	target := filepath.Join(dir, "elsewhere")
	symlinkOrSkip(t, target, settings+".lock")
	unlock, err := LockConfiguration(settings)
	if unlock != nil {
		unlock()
		t.Fatal("locked through a link")
	}
	if !errors.Is(err, errLockNotRegular) {
		t.Fatalf("linked lock was not refused as non-regular: %v", err)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("the link target was created: %v", err)
	}
}

// A device, such as NUL, opens but is not a regular file, so it is refused as settings.
func TestReadConfigurationRefusesADevice(t *testing.T) {
	if raw, err := ReadConfiguration("NUL"); err == nil || !strings.Contains(err.Error(), "must be a regular file") {
		t.Fatalf("read %q from a device: %v", raw, err)
	}
}

// Settings behind a symbolic link are refused rather than read from the target.
func TestReadConfigurationRefusesALinkOnWindows(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "service.json")
	symlinkOrSkip(t, target, link)
	if raw, err := ReadConfiguration(link); err == nil || !strings.Contains(err.Error(), "must be a regular file") {
		t.Fatalf("read %q through a link: %v", raw, err)
	}
}
