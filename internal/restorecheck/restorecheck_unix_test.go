//go:build !windows

package restorecheck

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScratchDirectoryMustBeListable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can list the scratch directory regardless of mode bits")
	}
	src, scratch := backup(t, false), t.TempDir()
	path := filepath.Join(scratch, "hub.db")
	first := []byte("existing rehearsal")
	if err := os.WriteFile(path, first, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(scratch, 0o700) })
	if _, err := prepare(src, scratch); !errors.Is(err, os.ErrPermission) {
		t.Errorf("expected a listing permission error, got %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, first) {
		t.Fatalf("existing scratch copy changed: %v", err)
	}
}

func TestScratchDirectoryMustBeCreatable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can create the scratch directory regardless of mode bits")
	}
	src, parent := backup(t, false), t.TempDir()
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	scratch := filepath.Join(parent, "scratch")
	if _, err := prepare(src, scratch); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected a creation permission error, got %v", err)
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch directory was created: %v", err)
	}
}

// Under a symlinked working directory, `..` means one directory to the operating system and
// another to filepath.Abs. The check names the copy by one absolute path, so the copy it writes
// is the copy it rehearses.
func TestARelativeScratchUnderASymlinkedDirectoryIsOneCopy(t *testing.T) {
	root := t.TempDir()
	physical := filepath.Join(root, "physical", "work")
	if err := os.MkdirAll(physical, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "logical", "work")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(physical, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(link) // sets PWD to the logical path, which os.Getwd and filepath.Abs then use
	var out bytes.Buffer
	if err := Run(t.Context(), backup(t, true), filepath.Join("..", "scratch"), Options{}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(root, "logical", "scratch", "hub.db")); err != nil {
		t.Fatalf("the rehearsed copy is not where Abs puts it: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "physical", "scratch")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a second copy was written beside the physical directory: %v", err)
	}
}

func TestRestoreCheckFindsSidecarsBesideLinkedBackup(t *testing.T) {
	src := backup(t, false)
	dir := t.TempDir()
	link := filepath.Join(dir, "snapshot.db")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src+"-wal", []byte("separate WAL"), 0o600); err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(dir, "scratch")
	err := Run(t.Context(), link, scratch, Options{}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "-wal") || !strings.Contains(err.Error(), "sidecar") {
		t.Fatalf("restore-check missed the linked backup's WAL: %v", err)
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sidecar refusal created scratch: %v", err)
	}
}

func TestRestoreCheckRefusesWhenSidecarsCannotBeInspected(t *testing.T) {
	// The input name fits in a directory entry, but adding a SQLite suffix does not.
	src := filepath.Join(t.TempDir(), strings.Repeat("x", 255))
	if err := os.WriteFile(src, []byte("backup"), 0o600); err != nil {
		t.Skipf("the scratch filesystem does not support a 255-byte filename: %v", err)
	}

	scratch := filepath.Join(t.TempDir(), "scratch")
	err := Run(t.Context(), src, scratch, Options{}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "inspect the backup's -wal sidecar") {
		t.Fatalf("restore-check did not report the sidecar inspection error: %v", err)
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sidecar inspection failure created scratch: %v", err)
	}
}
