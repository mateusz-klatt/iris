package restorecheck

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/mateusz-klatt/iris/internal/config"
	"golang.org/x/sys/windows"
)

func TestRestoreRefusesALockedBackupWithoutChangingIt(t *testing.T) {
	src := backup(t, false)
	before, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	handle := lockBackupByte(t, src)
	scratch := filepath.Join(t.TempDir(), "scratch")
	var out bytes.Buffer
	if err := Run(context.Background(), src, scratch, Options{}, &out); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatalf("locked backup: %v\n%s", err, &out)
	}
	if _, err := os.Stat(filepath.Join(scratch, "hub.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed copy left a database: %v", err)
	}
	if err := windows.UnlockFileEx(handle, 0, 1, 0, &windows.Overlapped{}); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(src); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("backup changed: %v", err)
	}
}

func TestRestoreCheckFailsIfTheBackupIsLockedAfterCopy(t *testing.T) {
	assertFinalReadLocked(t, backup(t, false))
}

func assertFinalReadLocked(t *testing.T, source string) {
	t.Helper()
	changeSourceAfterCopy(t, func() {
		lockBackupByte(t, source)
	})

	var out bytes.Buffer
	err := Run(t.Context(), source, filepath.Join(t.TempDir(), "scratch"), Options{}, &out)
	_, detail, found := strings.Cut(out.String(), "FAIL verify that the backup is unchanged: ")
	if err == nil || !found || !strings.Contains(detail, windows.ERROR_LOCK_VIOLATION.Error()) {
		t.Fatalf("restore-check did not report the final read lock: %v\n%s", err, &out)
	}
}

// lockBackupByte keeps a mandatory lock on the first byte until the file closes.
func lockBackupByte(t *testing.T, path string) windows.Handle {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	handle := windows.Handle(file.Fd())
	if err := windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{}); err != nil {
		t.Fatal(err)
	}
	return handle
}

func TestRestoreCheckRevalidatesWindowsJunction(t *testing.T) {
	raw, err := os.ReadFile(backup(t, false))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, target := range []string{"original", "replacement"} {
		path := filepath.Join(root, target)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "backup.db"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "input")
	source := filepath.Join(link, "backup.db")
	makeJunction := func(target string) {
		dir := filepath.Join(root, target)
		createBackupJunction(t, link, dir)
		resolved, err := resolveBackupPath(source)
		if err != nil {
			t.Fatal(err)
		}
		assertSameWindowsBackup(t, resolved, filepath.Join(dir, "backup.db"))
	}
	makeJunction("original")
	var out bytes.Buffer
	if err := Run(t.Context(), source, filepath.Join(root, "stable"), Options{}, &out); err != nil {
		t.Fatalf("restore-check rejected the stable junction: %v\n%s", err, &out)
	}
	t.Run("open through the junction before a locked final read", func(t *testing.T) {
		assertFinalReadLocked(t, source)
	})
	changeSourceAfterCopy(t, func() {
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		makeJunction("replacement")
	})

	out.Reset()
	err = Run(t.Context(), source, filepath.Join(root, "scratch"), Options{}, &out)
	if err == nil || !strings.Contains(out.String(), "FAIL verify that the backup is unchanged: the backup resolves to a different file") {
		t.Fatalf("restore-check did not report the retargeted junction: %v\n%s", err, &out)
	}
}

func TestRestoreCheckOpensTheWindowsPathWithDotDot(t *testing.T) {
	// This Go setting lets its path walker follow the junction before applying the parent component.
	t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",winsymlink=0")
	expected := backup(t, true)
	other := backup(t, false)
	target := filepath.Join(filepath.Dir(other), "child")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(expected), "input")
	createBackupJunction(t, link, target)

	// Preserve the parent component so Win32 receives the original path.
	source := link + `\..\backup.db`
	assertSameWindowsBackup(t, source, expected)
	var out bytes.Buffer
	err := Run(t.Context(), source, filepath.Join(t.TempDir(), "scratch"), Options{}, &out)
	if err != nil || !strings.Contains(out.String(), "ok   1 of 1 sessions active at backup time are recovering, none live") {
		t.Fatalf("restore-check did not rehearse the backup Win32 opens: %v\n%s", err, &out)
	}
}

func createBackupJunction(t *testing.T, link, target string) {
	t.Helper()
	// Use absolute paths through quoted environment expansion. A temporary directory
	// name is data even if it contains CMD metacharacters.
	cmd := exec.CommandContext(t.Context(), "cmd.exe")
	cmd.Env = append(cmd.Environ(), "IRIS_RESTORECHECK_JUNCTION_LINK="+link, "IRIS_RESTORECHECK_JUNCTION_TARGET="+target)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /v:off /c mklink /J "%IRIS_RESTORECHECK_JUNCTION_LINK%" "%IRIS_RESTORECHECK_JUNCTION_TARGET%"`}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create junction %q to %q: %v\n%s", link, target, err, out)
	}
	t.Cleanup(func() {
		if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	})
}

func assertSameWindowsBackup(t *testing.T, path, expected string) {
	t.Helper()
	want, err := os.Stat(expected)
	if err != nil {
		t.Fatal(err)
	}
	if actual, err := os.Stat(path); err != nil || !os.SameFile(want, actual) {
		t.Fatalf("path %q did not identify backup %q: %v", path, expected, err)
	}
}

func TestResolveBackupPathKeepsLongWindowsPaths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("a", 130), strings.Repeat("b", 130))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "backup.db")
	if err := os.WriteFile(path, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved, err := resolveBackupPath(path)
	if err != nil || !strings.HasPrefix(resolved, `\\?\`) {
		t.Fatalf("resolve long file path: %q, %v", resolved, err)
	}
	assertSameWindowsBackup(t, resolved, path)
}

func TestResolveBackupPathReportsUnavailableInput(t *testing.T) {
	if _, err := resolveBackupPath(filepath.Join(t.TempDir(), "missing.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing backup: %v", err)
	}
	if _, err := resolvedBackupHandlePath(windows.InvalidHandle); !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
		t.Fatalf("invalid backup handle: %v", err)
	}
}

func TestScratchCopyHasAProtectedOwnerOnlyDACL(t *testing.T) {
	src, scratch := backup(t, false), t.TempDir()
	// Give new children an inheritable ACE so a copy left to inherit fails this test.
	if err := config.OwnerOnly(scratch); err != nil {
		t.Fatal(err)
	}
	copied, err := prepare(t.Context(), src, scratch)
	if err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	want, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		t.Fatal(err)
	}
	actual, err := windows.GetNamedSecurityInfo(copied.path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	got := actual.String()
	_, gotACEs, _ := strings.Cut(got, "(")
	_, wantACEs, _ := strings.Cut(want.String(), "(")
	if !strings.HasPrefix(got, "D:P") || gotACEs != wantACEs {
		t.Fatalf("scratch copy DACL = %s, want %s", got, want)
	}
}
