package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestBackupHasAProtectedOwnerOnlyDACL(t *testing.T) {
	src, dir := live(t), t.TempDir()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	wantFile := sddlEntries(t, "D:P(A;;FA;;;"+sid+")")
	wantDir := sddlEntries(t, "D:P(A;OICI;FA;;;"+sid+")")
	wantInherited := sddlEntries(t, "D:(A;ID;FA;;;"+sid+")")

	var checkedStaging bool
	realMark := markCopy
	t.Cleanup(func() { markCopy = realMark })
	markCopy = func(ctx context.Context, path string) error {
		checkedStaging = true
		stageDir := filepath.Dir(path)
		assertDACL(t, stageDir, true, wantDir)
		assertDACL(t, path, true, wantFile)
		// A journal file created by SQLite inside stageDir inherits only the owner's ACE.
		journal := path + "-journal"
		if err := os.WriteFile(journal, []byte("j"), 0o600); err != nil {
			t.Fatal(err)
		}
		assertDACL(t, journal, false, wantInherited)
		if err := os.Remove(journal); err != nil {
			t.Fatal(err)
		}
		return realMark(ctx, path)
	}

	dest := filepath.Join(dir, "backup.db")
	if err := Run(t.Context(), src, dest, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !checkedStaging {
		t.Fatal("markCopy was not called")
	}
	assertDACL(t, dest, true, wantFile)
	if _, err := os.Stat(dest + ".partial"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging directory left behind: %v", err)
	}
}

func sddlEntries(t *testing.T, sddl string) string {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	_, aces, _ := strings.Cut(sd.String(), "(")
	return "(" + aces
}

func assertDACL(t *testing.T, path string, protected bool, wantACEs string) {
	t.Helper()
	actual, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	got := actual.String()
	_, gotACEs, _ := strings.Cut(got, "(")
	if (protected && !strings.HasPrefix(got, "D:P")) || "("+gotACEs != wantACEs {
		t.Fatalf("%s DACL = %s, want protected=%v ACEs %s", path, got, protected, wantACEs)
	}
}
