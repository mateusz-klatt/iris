//go:build !windows

package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCursorProjectApprovalDoesNotBlockIfAFileBecomesAFifo(t *testing.T) {
	data, repo, command, hub, token, rel := approvalFixture(t)
	writeApproval(t, data, rel, "[]\n")
	if err := syscall.Mkfifo(filepath.Join(data, "replacement-fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	orig := openRegular
	t.Cleanup(func() { openRegular = orig })
	openRegular = func(root *os.Root, name string) (*os.File, error) {
		if err := root.Rename(filepath.Join(filepath.Base(data), "replacement-fifo"), name); err != nil {
			return nil, err
		}
		return orig(root, name)
	}
	done := make(chan error, 1)
	go func() {
		done <- cursorProjectApproval(data, repo, testCursorServerName, command, hub, token)
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") || !strings.Contains(err.Error(), "cursor-agent was not run") {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reading the approval blocked on a fifo")
	}
}

func TestCursorLimitsDoesNotBlockOnAFifo(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "cli-config.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	withCursorConfig(t, fifo, nil)
	done := make(chan error, 1)
	go func() {
		_, err := loadCursorLimits()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") || !strings.Contains(err.Error(), "left unread") || !strings.Contains(err.Error(), "cursor-agent was not run") {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reading cli-config.json blocked on a fifo")
	}
}

func TestCursorProjectApprovalReportsAnUnreadableDataDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory mode bits")
	}
	data, repo, command, hub, token, _ := approvalFixture(t)
	if err := os.Chmod(data, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(data, 0o700) })
	err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token)
	if err == nil || strings.Contains(err.Error(), "not in the scratch data directory") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	err = cursorProjectApproval(filepath.Join(data, "child"), repo, testCursorServerName, command, hub, token)
	if err == nil || strings.Contains(err.Error(), "not in the scratch data directory") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
}

func TestCursorLimitsReportsAFileTheAccountCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file mode bits")
	}
	path := filepath.Join(t.TempDir(), "cli-config.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o200); err != nil {
		t.Fatal(err)
	}
	withCursorConfig(t, path, nil)
	if _, err := loadCursorLimits(); err == nil || !strings.Contains(err.Error(), "could not read") || !strings.Contains(err.Error(), "cursor-agent was not run") || strings.Contains(err.Error(), "not a regular file") {
		t.Fatal(err)
	}
}

func TestCursorScratchConfigIsOwnerOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "cli-config.json")
	if err := os.WriteFile(path, []byte(`{"permissions":{"deny":["Shell(curl)"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	withCursorConfig(t, path, nil)
	limits, err := loadCursorLimits()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeCursorScratchConfig(dir, limits); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, cursorConfigDirName, "cli-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
}
