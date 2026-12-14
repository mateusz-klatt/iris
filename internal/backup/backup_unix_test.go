//go:build !windows

package backup

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

// Under a symlinked working directory, `..` means one directory to the operating system and
// another to filepath.Abs. Backup resolves both source and destination once at the start so
// VACUUM INTO, marking, checking and linking all refer to the same files.
func TestBackupUsesOneAbsolutePathUnderSymlinkedWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	physical := filepath.Join(root, "physical", "work")
	if err := os.MkdirAll(physical, 0o700); err != nil {
		t.Fatal(err)
	}
	logical := filepath.Join(root, "logical")
	link := filepath.Join(logical, "work")
	if err := os.MkdirAll(logical, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(physical, link); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(logical, "hub.db")
	s, err := store.Open(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	a, err := s.Call(t.Context(), "sessions", store.Request{Client: "codex", Host: "h", SessionID: "a", Cwd: "/repo", Worktree: "/repo", Source: "hook"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Call(t.Context(), "sessions", store.Request{Client: "codex", Host: "h", SessionID: "b", Cwd: "/repo", Worktree: "/repo", Source: "hook"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(t.Context(), "messages", store.Request{ExecutionID: a["execution_id"].(string), Generation: a["generation"].(int64), Key: "k", To: []string{b["agent"].(map[string]any)["name"].(string)}, Body: "kept"}); err != nil {
		t.Fatal(err)
	}

	t.Chdir(link)
	const name = "file:backup?a=1#b%20.db"
	var out bytes.Buffer
	if err := Run(t.Context(), filepath.Join("..", "hub.db"), filepath.Join("..", name), &out); err != nil {
		t.Fatal(err)
	}
	logicalDest := filepath.Join(logical, name)
	db, _ := sql.Open("sqlite", readOnly(logicalDest))
	defer func() { _ = db.Close() }()
	var body string
	if err := db.QueryRow("SELECT body FROM Message").Scan(&body); err != nil || body != "kept" {
		t.Fatalf("backup at %s lacks WAL message: %q %v", logicalDest, body, err)
	}
	if _, err := os.Stat(filepath.Join(root, "physical", name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup was written beside the physical directory: %v", err)
	}
}
