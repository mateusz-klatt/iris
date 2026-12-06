//go:build linux || darwin || windows

package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLockConfigurationSerializesWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config", "service.json")
	first, err := LockConfiguration(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	info, err := os.Stat(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		t.Fatalf("lock has mode %v, want a private regular file", info.Mode())
	}

	type result struct {
		unlock func()
		err    error
	}
	entered, acquired := make(chan struct{}), make(chan result)
	go func() {
		close(entered)
		unlock, err := LockConfiguration(path)
		select {
		case acquired <- result{unlock, err}:
		case <-t.Context().Done():
			if unlock != nil {
				unlock()
			}
		}
	}()
	<-entered
	select {
	case got := <-acquired:
		if got.unlock != nil {
			got.unlock()
		}
		t.Fatalf("second writer returned while first held the lock: %v", got.err)
	case <-time.After(50 * time.Millisecond):
	}
	first()
	select {
	case got := <-acquired:
		if got.err != nil {
			t.Fatal(got.err)
		}
		first()
		got.unlock()
	case <-time.After(5 * time.Second):
		t.Fatal("second writer did not acquire the released lock")
	}
	current, err := os.Stat(path + ".lock")
	if err != nil || !os.SameFile(info, current) {
		t.Fatalf("release changed the lock file: %v", err)
	}
}

func TestLockConfigurationReleasesOnProcessDeath(t *testing.T) {
	const childPath = "IRIS_TEST_SERVICE_LOCK_CHILD_PATH"
	if path := os.Getenv(childPath); path != "" {
		unlock, err := LockConfiguration(path)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		fmt.Println("locked")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	path := filepath.Join(t.TempDir(), "service.json")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, exe, "-test.run=^TestLockConfigurationReleasesOnProcessDeath$")
	child.Env = append(os.Environ(), childPath+"="+path)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	}()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); strings.TrimSpace(line) != "locked" || err != nil {
		t.Fatalf("child never acquired the lock: %q, %v", line, err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("child left normally")
	}
	acquired := make(chan error, 1)
	go func() {
		unlock, err := LockConfiguration(path)
		if err == nil {
			unlock()
		}
		acquired <- err
	}()
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("the child process's lock did not release")
	}
}

func TestLockConfigurationReportsPathFailures(t *testing.T) {
	if unlock, err := LockConfiguration(""); unlock != nil || err == nil {
		t.Fatal("accepted an empty settings path")
	}
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "service.json")
	if err := os.Mkdir(path+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, settings := range []string{filepath.Join(file, "service.json"), path} {
		unlock, err := LockConfiguration(settings)
		if unlock != nil {
			unlock()
			t.Fatalf("accepted obstructed path %s", settings)
		}
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) || !strings.Contains(err.Error(), "service lock") {
			t.Errorf("path failure lost its context: %v", err)
		}
	}
}

// A lock replaced between its open and its lock is opened again, so the writer holds the file
// the path names. One that keeps being replaced gives up rather than hold a stale lock.
func TestLockConfigurationReopensAReplacedLock(t *testing.T) {
	settings := filepath.Join(t.TempDir(), "service.json")
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stranger, err := os.Lstat(other)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lstatConfigurationLock = os.Lstat })
	for _, tc := range []struct {
		name     string
		replaced int
		wantErr  bool
	}{{"once", 1, false}, {"removed once", -1, false}, {"every time", lockReplacedAttempts, true}} {
		calls := 0
		lstatConfigurationLock = func(path string) (os.FileInfo, error) {
			calls++
			switch {
			case tc.replaced < 0 && calls == 1:
				return nil, os.ErrNotExist
			case calls <= tc.replaced:
				return stranger, nil
			}
			return os.Lstat(path)
		}
		unlock, err := LockConfiguration(settings)
		if unlock != nil {
			unlock()
		}
		want := tc.replaced + 1
		if tc.replaced < 0 {
			want = 2
		}
		if tc.wantErr {
			want = lockReplacedAttempts
		}
		if (err != nil) != tc.wantErr || calls != want || tc.wantErr && !strings.Contains(err.Error(), "replaced while locking") {
			t.Fatalf("%s: err %v, lstat calls %d, want %d", tc.name, err, calls, want)
		}
	}
}

// Settings are read whole while small, and refused when they are not a regular file or are
// far larger than any real service.json. A missing file reports os.ErrNotExist.
func TestReadConfiguration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service.json")
	if _, err := ReadConfiguration(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing settings: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"listen":"127.0.0.1:1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if raw, err := ReadConfiguration(path); err != nil || string(raw) != `{"listen":"127.0.0.1:1"}` {
		t.Fatalf("read %q, %v", raw, err)
	}
	if err := os.WriteFile(path, make([]byte, settingsLimit+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if raw, err := ReadConfiguration(path); raw != nil || err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("oversized settings: %d bytes, %v", len(raw), err)
	}
	if _, err := ReadConfiguration(dir); err == nil {
		t.Fatal("read a directory as settings")
	}
}
