package backup

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/config"
	"golang.org/x/sys/windows"
)

func TestBackupHasAProtectedOwnerOnlyDACL(t *testing.T) {
	src, dir := live(t), t.TempDir()
	// Give new children an inheritable ACE so a copy left to inherit fails this test.
	if err := config.OwnerOnly(dir); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "backup.db")
	if err := Run(t.Context(), src, dest, io.Discard); err != nil {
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
	actual, err := windows.GetNamedSecurityInfo(dest, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	got := actual.String()
	_, gotACEs, _ := strings.Cut(got, "(")
	_, wantACEs, _ := strings.Cut(want.String(), "(")
	if !strings.HasPrefix(got, "D:P") || gotACEs != wantACEs {
		t.Fatalf("backup DACL = %s, want %s", got, want)
	}
}
