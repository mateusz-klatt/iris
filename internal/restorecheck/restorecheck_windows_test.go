package restorecheck

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	source := backup(t, false)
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

func TestRestoreCheckFailsIfTheBackupJunctionMovesAfterCopy(t *testing.T) {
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
	t.Cleanup(func() {
		if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	})
	// A directory junction on the local filesystem needs no symlink privilege.
	// The paths passed through cmd are fixed names relative to the temporary directory.
	makeJunction := func(target string) {
		cmd := exec.CommandContext(t.Context(), "cmd.exe", "/d", "/c", "mklink", "/J", "input", target)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create junction to %s: %v\n%s", target, err, out)
		}
	}
	makeJunction("original")
	changeSourceAfterCopy(t, func() {
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		makeJunction("replacement")
	})

	var out bytes.Buffer
	err = Run(t.Context(), filepath.Join(link, "backup.db"), filepath.Join(root, "scratch"), Options{}, &out)
	if err == nil || !strings.Contains(out.String(), "FAIL verify that the backup is unchanged: the backup resolves to a different file") {
		t.Fatalf("restore-check did not report the retargeted junction: %v\n%s", err, &out)
	}
}

func TestScratchCopyHasAProtectedOwnerOnlyDACL(t *testing.T) {
	src, scratch := backup(t, false), t.TempDir()
	// Give new children an inheritable ACE so a copy left to inherit fails this test.
	if err := config.OwnerOnly(scratch); err != nil {
		t.Fatal(err)
	}
	copied, err := prepare(src, scratch)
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
