package gitinfo

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNeedsVerbatimRootRefusesWindowsTrailingDotOrSpace(t *testing.T) {
	for _, tc := range []struct {
		root string
		want bool
	}{
		{`\\?\C:\outer\child `, true},
		{`\\?\C:\outer\child \sub`, true},
		{`\\?\UNC\srv\share\child.`, true},
		{`\\?\UNC\srv \share\normal`, true},
		{`\\?\UNC\srv\share.\normal`, true},
		{`\\?\UNC\srv\share\normal`, false},
		{`\\?\C:\outer\normal`, false},
		{`\\?\C:\outer\child /sub`, true},
		{`\\?\C:\outer\child \.`, true},
		{`\\?\invalid`, true},
		{`C:\outer\child `, true},
		{`C:\outer\child.`, true},
		{`C:\outer\child \sub`, true},
		{`\\srv\share\child `, true},
		{`//srv/share/child `, true},
		{`//srv/share/normal`, false},
		{`C:\outer\normal`, false},
		{`/tmp/child `, false},
		{`relative/child `, false},
	} {
		if got := NeedsVerbatimRoot(tc.root); got != tc.want {
			t.Errorf("NeedsVerbatimRoot(%q) = %v, want %v", tc.root, got, tc.want)
		}
	}

	ctx := t.Context()
	const bad = `\\?\C:\outer\child `
	var a Attempt
	if _, err := StatusScope(ctx, bad, FullScope, &a); !errors.Is(err, ErrVerbatimGitRoot) || a.Started() {
		t.Fatalf("StatusScope(%q) = %v, started=%v; want ErrVerbatimGitRoot without starting git", bad, err, a.Started())
	}
	if _, err := Gitlinks(ctx, bad); !errors.Is(err, ErrVerbatimGitRoot) {
		t.Fatalf("Gitlinks(%q) = %v, want ErrVerbatimGitRoot", bad, err)
	}
	if _, _, err := LineEndings(ctx, bad); !errors.Is(err, ErrVerbatimGitRoot) {
		t.Fatalf("LineEndings(%q) = %v, want ErrVerbatimGitRoot", bad, err)
	}
}

func TestWindowsTrailingSpaceCheckoutDoesNotReadSiblingGitStatus(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("trailing-space directory names need Windows verbatim semantics")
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
	if err := os.WriteFile(filepath.Join(sibling, "sibling-only.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	verbatim := `\\?\` + sibling + " "
	for _, dir := range []string{
		filepath.Join(verbatim, ".git", "refs", "heads"),
		filepath.Join(verbatim, "sub"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(verbatim, ".git", "HEAD"), []byte("ref: refs/heads/space\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(verbatim) })

	repo, err := Find(filepath.Join(sibling+" ", "sub"))
	if err != nil {
		t.Fatalf("Find below trailing-space checkout: %v", err)
	}
	if repo.Branch != "space" {
		t.Fatalf("Find resolved sibling instead of trailing-space checkout: %+v", repo)
	}
	if status, err := Status(t.Context(), repo.Worktree); !errors.Is(err, ErrVerbatimGitRoot) {
		t.Fatalf("Status(%q) = %v, %v; want ErrVerbatimGitRoot (must not read sibling)", repo.Worktree, status, err)
	}
}
