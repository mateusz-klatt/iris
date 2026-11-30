//go:build !windows

package doctor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCursorPermissionFileIsOwnerOnly(t *testing.T) {
	repo := t.TempDir()
	if err := cursorCLIAllow(repo); err != nil {
		t.Fatal(err)
	}
	file, err := os.Stat(filepath.Join(repo, ".cursor", "cli.json"))
	if err != nil || !file.Mode().IsRegular() || file.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v, %v", file.Mode(), err)
	}
	dir, err := os.Stat(filepath.Join(repo, ".cursor"))
	if err != nil || !dir.IsDir() || dir.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode %v, %v", dir.Mode(), err)
	}
}
