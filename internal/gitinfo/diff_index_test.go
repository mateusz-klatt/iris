package gitinfo

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestFindHeadOID(t *testing.T) {
	// 1. Unborn repository has empty HeadOID.
	unborn := t.TempDir()
	runGitTest(t, unborn, "init", "-q")
	repo, err := Find(unborn)
	if err != nil {
		t.Fatal(err)
	}
	if repo.HeadOID != "" {
		t.Fatalf("unborn HeadOID = %q, want empty", repo.HeadOID)
	}

	// 2. Loose branch ref.
	runGitTest(t, unborn, "config", "user.name", "Test")
	runGitTest(t, unborn, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(unborn, "a.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, unborn, "add", "a.txt")
	runGitTest(t, unborn, "commit", "-q", "-m", "c1")
	c1 := runGitTest(t, unborn, "rev-parse", "HEAD")

	repo, err = Find(unborn)
	if err != nil || repo.HeadOID != c1 {
		t.Fatalf("loose branch HeadOID = %q (%v), want %q", repo.HeadOID, err, c1)
	}

	// 3. Packed refs.
	runGitTest(t, unborn, "pack-refs", "--all")
	repo, err = Find(unborn)
	if err != nil || repo.HeadOID != c1 {
		t.Fatalf("packed-refs HeadOID = %q (%v), want %q", repo.HeadOID, err, c1)
	}

	// 4. Linked worktree.
	wt := filepath.Join(t.TempDir(), "wt")
	runGitTest(t, unborn, "worktree", "add", "-q", "-b", "side", wt, c1)
	wtRepo, err := Find(wt)
	if err != nil || wtRepo.HeadOID != c1 {
		t.Fatalf("linked worktree HeadOID = %q (%v), want %q", wtRepo.HeadOID, err, c1)
	}

	// 5. Detached HEAD.
	runGitTest(t, unborn, "checkout", "-q", "--detach", c1)
	repo, err = Find(unborn)
	if err != nil || repo.HeadOID != c1 || repo.Branch != "" {
		t.Fatalf("detached HEAD = (%q, %q, %v), want (%q, \"\", nil)", repo.HeadOID, repo.Branch, err, c1)
	}

	// 6. Reftable placeholder returns empty HeadOID and empty Branch.
	if err := os.WriteFile(filepath.Join(unborn, ".git", "HEAD"), []byte("ref: refs/heads/.invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err = Find(unborn)
	if err != nil || repo.HeadOID != "" || repo.Branch != "" {
		t.Fatalf("reftable HEAD = (%q, %q, %v), want empty", repo.HeadOID, repo.Branch, err)
	}
}

func TestParseDiffIndex(t *testing.T) {
	got, err := ParseDiffIndex(nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty = %v, %v", got, err)
	}
	raw := []byte(
		":100644 100644 1111111 2222222 M\x00a b.txt\x00" +
			":000000 100644 0000000 3333333 A\x00-weird.txt\x00" +
			":100644 000000 4444444 0000000 D\x00line1\nline2.txt\x00",
	)
	got, err = ParseDiffIndex(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a b.txt", "-weird.txt", "line1\nline2.txt"}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseDiffIndex = %q, want %q", got, want)
	}

	for name, bad := range map[string][]byte{
		"missing colon":  []byte("100644 100644 1 2 M\x00a.txt\x00"),
		"truncated":      []byte(":100644 100644 1 2 M"),
		"empty filename": []byte(":100644 100644 1 2 M\x00\x00"),
	} {
		if _, err := ParseDiffIndex(bad); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestDiffIndexCachedRealGitScenarios(t *testing.T) {
	dir := t.TempDir()
	runGitTest(t, dir, "init", "-q")
	runGitTest(t, dir, "config", "user.name", "Test")
	runGitTest(t, dir, "config", "user.email", "test@example.invalid")
	runGitTest(t, dir, "config", "core.autocrlf", "true")

	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("a.txt", "v1\n")
	write("del.txt", "to-delete\n")
	write("ren_old.txt", "ren\n")
	write("-weird.txt", "w1\n")
	write("a b.txt", "s1\n")
	runGitTest(t, dir, "add", "--", ".")
	runGitTest(t, dir, "commit", "-q", "-m", "c1")
	c1 := runGitTest(t, dir, "rev-parse", "HEAD")

	write("a.txt", "v2\n")
	write("added.txt", "added\n")
	write("-weird.txt", "w2\n")
	write("a b.txt", "s2\n")
	runGitTest(t, dir, "rm", "-q", "del.txt")
	runGitTest(t, dir, "mv", "ren_old.txt", "ren_new.txt")
	runGitTest(t, dir, "add", "--", ".")
	runGitTest(t, dir, "commit", "-q", "-m", "c2")
	c2 := runGitTest(t, dir, "rev-parse", "HEAD")

	// 1. Pure git reset --soft HEAD~1: index still matches c2 despite M/A/D/R in status.
	runGitTest(t, dir, "reset", "--soft", "HEAD~1")
	got, err := DiffIndexCached(t.Context(), dir, c2)
	if err != nil || len(got) != 0 {
		t.Fatalf("reset --soft diff-index = %v (%v), want empty", got, err)
	}

	// 2. Bumping mtime without changing content keeps diff-index --cached empty.
	future := time.Now().Add(10 * time.Second)
	if err := os.Chtimes(filepath.Join(dir, "a.txt"), future, future); err != nil {
		t.Fatal(err)
	}
	got, err = DiffIndexCached(t.Context(), dir, c2)
	if err != nil || len(got) != 0 {
		t.Fatalf("reset --soft + touch diff-index = %v (%v), want empty", got, err)
	}

	// 3. Real edit + stage after reset --soft reports only the edited path.
	write("a.txt", "v3\n")
	write("-weird.txt", "w3\n")
	runGitTest(t, dir, "add", "--", "a.txt", "-weird.txt")
	got, err = DiffIndexCached(t.Context(), dir, c2)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"-weird.txt", "a.txt"}) {
		t.Fatalf("reset --soft + edit = %v, want [-weird.txt a.txt]", got)
	}

	// 4. Compound edit + commit + reset --soft HEAD~2 still catches the edited file vs c2.
	runGitTest(t, dir, "reset", "--hard", "-q", c2)
	write("a.txt", "v4\n")
	runGitTest(t, dir, "add", "a.txt")
	runGitTest(t, dir, "commit", "-q", "-m", "c3")
	runGitTest(t, dir, "reset", "--soft", "HEAD~2")
	got, err = DiffIndexCached(t.Context(), dir, c2)
	if err != nil || !slices.Equal(got, []string{"a.txt"}) {
		t.Fatalf("compound edit+commit+reset = %v (%v), want [a.txt]", got, err)
	}

	// 5. git cherry-pick -n changes working tree & index against c2.
	runGitTest(t, dir, "reset", "--hard", "-q", c2)
	runGitTest(t, dir, "checkout", "-q", "-b", "cherry", c2)
	write("a.txt", "cherry-a\n")
	write("cherry.txt", "cherry\n")
	runGitTest(t, dir, "add", "a.txt", "cherry.txt")
	runGitTest(t, dir, "commit", "-q", "-m", "cherry")
	cherry := runGitTest(t, dir, "rev-parse", "HEAD")
	runGitTest(t, dir, "checkout", "-q", c2)
	runGitTest(t, dir, "cherry-pick", "-n", cherry)
	got, err = DiffIndexCached(t.Context(), dir, c2)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"a.txt", "cherry.txt"}) {
		t.Fatalf("cherry-pick -n = %v, want [a.txt cherry.txt]", got)
	}

	// 6. Error branches: bad treeish, missing dir (start error), and output cap overflow.
	runGitTest(t, dir, "reset", "--hard", "-q", c1)
	if _, err := DiffIndexCached(t.Context(), dir, "0000000000000000000000000000000000000000"); err == nil {
		t.Fatal("expected error for unknown treeish")
	}
	if _, err := DiffIndexCached(t.Context(), filepath.Join(dir, "does-not-exist"), c1); err == nil {
		t.Fatal("expected error for missing worktree")
	}

	// Exceed diffIndexLimit (48 KiB) with ~450 staged files whose records are >120 bytes each.
	longDir := strings.Repeat("d", 40)
	for i := range 450 {
		write(fmt.Sprintf("%s/file-%04d-%s.txt", longDir, i, strings.Repeat("x", 40)), "body\n")
	}
	runGitTest(t, dir, "add", longDir)
	ctx, stopper := WithStopper(t.Context())
	defer stopper.Stop()
	if _, err := DiffIndexCached(ctx, dir, c1); !errors.Is(err, ErrDiffIndexTooLarge) {
		t.Fatalf("cap overflow err = %v, want ErrDiffIndexTooLarge", err)
	}
}
