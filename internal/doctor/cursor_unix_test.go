//go:build !windows

package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCursorPermissionFileIsOwnerOnly(t *testing.T) {
	repo := t.TempDir()
	if err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil); err != nil {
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

func TestCursorLiveFilesAreOwnerOnly(t *testing.T) {
	repo := t.TempDir()
	if err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{filepath.Join(".cursor", "cli.json"), filepath.Join(".cursor", "mcp.json")} {
		info, err := os.Stat(filepath.Join(repo, name))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v %v", name, info.Mode(), err)
		}
	}
	for _, name := range []string{".cursor", cursorDataDir} {
		info, err := os.Stat(filepath.Join(repo, name))
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode %v %v", name, info.Mode(), err)
		}
	}
}

func TestCursorAllowReportsAnUnwritableRepository(t *testing.T) {
	repo := t.TempDir()
	if err := os.Chmod(repo, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(repo, 0o700); err != nil {
			t.Error(err)
		}
	})
	err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), "could not write") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), filepath.Join(repo, ".cursor", "cli.json")) {
		t.Fatal(err)
	}
	if _, statErr := os.Lstat(filepath.Join(repo, ".cursor")); !os.IsNotExist(statErr) {
		t.Fatalf("directory created in an unwritable repository: %v", statErr)
	}
}
