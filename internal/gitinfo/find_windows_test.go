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

// Win32 keeps a trailing space in the middle of a path and strips it at the end, so the walk up
// from a plain start can reach a checkout under a name that then opens its sibling.
func TestFindFromAPlainStartBelowATrailingSpace(t *testing.T) {
	for _, sibling := range []bool{true, false} {
		name := "without a sibling"
		if sibling {
			name = "with a sibling"
		}
		t.Run(name, func(t *testing.T) {
			outer := filepath.Join(t.TempDir(), "outer")
			outer = strings.ToUpper(outer[:1]) + outer[1:]
			plain := filepath.Join(outer, "child")
			source := filepath.Join(outer, "spaced-source")
			dirs := []string{outer, source}
			if sibling {
				dirs = append(dirs, plain)
			}
			for _, dir := range dirs {
				cmd := exec.Command("git", "init", "-q", "--template=", "--initial-branch="+filepath.Base(dir), dir)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git init %q: %v\n%s", dir, err, out)
				}
			}
			spaced := `\\?\` + plain + " "
			if err := os.Rename(source, spaced); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.RemoveAll(spaced); err != nil {
					t.Error(err)
				}
			})
			if err := os.Mkdir(spaced+`\sub`, 0o755); err != nil {
				t.Fatal(err)
			}
			want, err := Find(spaced)
			if err != nil || want.Branch != "spaced-source" || want.WorktreeID == "" {
				t.Fatalf("verbatim start = %+v, %v", want, err)
			}

			for _, start := range []string{plain + ` \sub`, plain + ` \`} {
				got, err := Find(start)
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Errorf("Find(%q) = %+v, want %+v", start, got, want)
				}
				path, err := ResolvePath(got.Worktree, plain+` \sub`, "x")
				if err != nil {
					t.Fatal(err)
				}
				if rel, err := path.RelativeTo(got.Worktree); err != nil || rel != "sub/x" {
					t.Errorf("path in the checkout from %q = %q, %v; want sub/x", start, rel, err)
				}
			}
		})
	}
}

// A trailing space below or above the checkout does not change how its root is spelled, because the
// hub may already know it under the plain name.
func TestFindKeepsThePlainSpellingOfARootThatWorks(t *testing.T) {
	outer := t.TempDir()
	spaced := `\\?\` + outer + `\my `
	t.Cleanup(func() {
		if err := os.RemoveAll(spaced); err != nil {
			t.Error(err)
		}
	})
	inner := outer + `\my \inner`
	if err := os.MkdirAll(spaced+`\inner\notes \sub`, 0o755); err != nil {
		t.Fatal(err)
	}
	// Git refuses to make a repository below such a directory, so .git is made by hand.
	for _, root := range []string{spaced + `\inner`, outer} {
		if err := os.Mkdir(root+`\.git`, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(root+`\.git\HEAD`, []byte("ref: refs/heads/main\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for start, want := range map[string]string{
		inner + `\notes \sub`: inner,
		outer + `\my \`:       outer,
	} {
		repo, err := Find(start)
		if err != nil || repo.Worktree != want || repo.CommonDir != want+`\.git` || repo.WorktreeID == "" {
			t.Errorf("Find(%q) = %+v, %v; want the root %q", start, repo, err, want)
		}
	}
}
