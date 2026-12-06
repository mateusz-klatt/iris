//go:build linux || darwin

package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// A link at the lock path is refused rather than followed, so two writers cannot lock
// different targets of one path.
func TestLockConfigurationRefusesALinkedLock(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "service.json")
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), settings+".lock"); err != nil {
		t.Fatal(err)
	}
	unlock, err := LockConfiguration(settings)
	if unlock != nil {
		unlock()
		t.Fatal("locked through a link")
	}
	if err == nil || !strings.Contains(err.Error(), "open service lock") {
		t.Fatalf("linked lock was not refused: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "elsewhere")); !os.IsNotExist(err) {
		t.Fatalf("the link target was created: %v", err)
	}
}

// Settings that are a FIFO or a link are refused at once: a FIFO would otherwise block the
// reader while it holds the settings lock, and a link would read another file.
func TestReadConfigurationRefusesAFIFOAndALink(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo.json")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := ReadConfiguration(fifo); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "must be a regular file") {
			t.Fatalf("FIFO settings: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading a FIFO blocked")
	}
	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if raw, err := ReadConfiguration(link); err == nil {
		t.Fatalf("read %q through a link", raw)
	}
}
