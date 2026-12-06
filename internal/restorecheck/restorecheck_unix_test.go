//go:build !windows

package restorecheck

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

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
