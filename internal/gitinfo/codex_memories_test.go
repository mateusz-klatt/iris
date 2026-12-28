package gitinfo

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// checkoutIn makes dir a git worktree, with only what Find needs.
func checkoutIn(t *testing.T, dir string) string {
	t.Helper()
	writeFile(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/main\n")
	return dir
}

// Codex makes the git repository in its memory folder itself, and makes it anew every few days. A
// session there works outside git, or each new history would become a project (#986).
func TestCodexMemoriesAreOutsideGit(t *testing.T) {
	for name, codexHome := range map[string]func(t *testing.T) string{
		"CODEX_HOME": func(t *testing.T) string {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			return home
		},
		"the default folder": func(t *testing.T) string {
			user := t.TempDir()
			t.Setenv("CODEX_HOME", "")
			t.Setenv("HOME", user)
			t.Setenv("USERPROFILE", user)
			return filepath.Join(user, ".codex")
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := codexHome(t)
			memories := checkoutIn(t, filepath.Join(home, "memories"))
			notes := filepath.Join(memories, "notes")
			if err := os.Mkdir(notes, 0o755); err != nil {
				t.Fatal(err)
			}
			inside := []string{memories, notes}
			if runtime.GOOS != "windows" {
				links := t.TempDir()
				for name, target := range map[string]string{"codex": home, "remembered": memories} {
					if err := os.Symlink(target, filepath.Join(links, name)); err != nil {
						t.Fatal(err)
					}
				}
				inside = append(inside, filepath.Join(links, "codex", "memories"), filepath.Join(links, "remembered"))
			}
			for _, dir := range inside {
				if repo, err := Find(dir); !errors.Is(err, ErrNotRepo) {
					t.Errorf("Find(%q) = %+v, %v; want ErrNotRepo", dir, repo, err)
				}
			}
			// A person can keep the settings in git, and any project can be called memories.
			for _, dir := range []string{checkoutIn(t, home), checkoutIn(t, filepath.Join(t.TempDir(), "memories"))} {
				if repo, err := Find(dir); err != nil || repo.Worktree != dir {
					t.Errorf("Find(%q) = %+v, %v; want a checkout", dir, repo, err)
				}
			}
		})
	}
}
