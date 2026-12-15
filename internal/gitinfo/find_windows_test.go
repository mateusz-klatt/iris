package gitinfo

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindRefusesAPathWithANUL(t *testing.T) {
	if _, err := Find("invalid\x00path"); !errors.Is(err, ErrNotRepo) {
		t.Fatalf("invalid Windows path: %v", err)
	}
}

func TestFindPreservesVerbatimNestedCheckout(t *testing.T) {
	outer := filepath.Join(t.TempDir(), "outer")
	source := filepath.Join(outer, "child-source")
	for _, dir := range []string{outer, source} {
		branch := filepath.Base(dir)
		cmd := exec.Command("git", "init", "-q", "--template=", "--initial-branch="+branch, dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init %q: %v\n%s", dir, err, out)
		}
	}
	child := `\\?\` + strings.ToUpper(outer[:1]) + outer[1:] + `\child `
	if err := os.Rename(source, child); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(child); err != nil {
			t.Error(err)
		}
	})

	repo, err := Find(outer)
	if err != nil || repo.Branch != "outer" {
		t.Fatalf("outer checkout = %+v, %v", repo, err)
	}
	path, err := ResolvePath(repo.Worktree, outer, "child /x")
	if err != nil || path.Dir() != child {
		t.Fatalf("resolve child /x = %q, %v; want parent %q", path.Dir(), err, child)
	}
	nested := Place(path.Dir(), repo, Find, nil)
	if nested.Worktree != child || nested.Branch != "child-source" {
		t.Fatalf("placed checkout = %+v; want %q on branch child-source", nested, child)
	}
	if rel, err := path.RelativeTo(nested.Worktree); err != nil || rel != "x" {
		t.Fatalf("path in the nested checkout = %q, %v; want x", rel, err)
	}
}
