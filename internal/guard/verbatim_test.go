package guard

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

func TestGuardRefusesWindowsTrailingSpaceCheckoutWithoutRunningGit(t *testing.T) {
	ctx := t.Context()
	const bad = `\\?\C:\outer\child `
	if _, err := gitHookPath(ctx, bad); !errors.Is(err, gitinfo.ErrVerbatimGitRoot) {
		t.Fatalf("gitHookPath(%q) = %v, want ErrVerbatimGitRoot", bad, err)
	}
	if _, err := staged(ctx, bad); !errors.Is(err, gitinfo.ErrVerbatimGitRoot) {
		t.Fatalf("staged(%q) = %v, want ErrVerbatimGitRoot", bad, err)
	}

	if runtime.GOOS != "windows" {
		return
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(base, "child")
	if out, err := exec.Command("git", "init", "--initial-branch=main", sibling).CombinedOutput(); err != nil {
		t.Fatalf("git init sibling: %v\n%s", err, out)
	}
	verbatim := `\\?\` + sibling + " "
	if err := os.MkdirAll(filepath.Join(verbatim, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(verbatim, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verbatim, ".git", "HEAD"), []byte("ref: refs/heads/space\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(verbatim) })

	if err := Install(ctx, filepath.Join(sibling+" ", "sub"), "iris"); !errors.Is(err, gitinfo.ErrVerbatimGitRoot) {
		t.Fatalf("Install below trailing-space checkout = %v, want ErrVerbatimGitRoot", err)
	}
	if _, err := os.Stat(filepath.Join(sibling, ".git", "hooks", "pre-commit")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Install touched sibling pre-commit hook: %v", err)
	}
}
