package mcpserver

import (
	"os"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/binding"
)

// A claim below "child " belongs to that checkout and not to "child" beside it. Its prefix keeps the
// space, as the hub does when it takes the prefix off.
func TestAnExplicitClaimBelowANameEndingInASpaceIsPlacedThere(t *testing.T) {
	root := t.TempDir()
	root = strings.ToUpper(root[:1]) + root[1:]
	spaced := `\\?\` + root + `\child `
	t.Cleanup(func() {
		if err := os.RemoveAll(spaced); err != nil {
			t.Error(err)
		}
	})
	for dir, branch := range map[string]string{root: "outer", root + `\child`: "plain", spaced: "spaced"} {
		if err := os.MkdirAll(dir+`\.git`, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+`\.git\HEAD`, []byte("ref: refs/heads/"+branch+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bound := binding.Bound{Worktree: root, Capabilities: binding.Capabilities("shell_scope\nfile_claims")}
	for path, want := range map[string]struct{ worktree, prefix, branch string }{
		"child /x.ts": {spaced, "child ", "spaced"},
		"child/x.ts":  {root + `\child`, "child", "plain"},
		"child./x.ts": {root + `\child`, "child", "plain"},
	} {
		checkout, ok, err := fileClaim(bound, path)
		if err != nil || !ok || checkout["worktree"] != want.worktree || checkout["prefix"] != want.prefix || checkout["branch"] != want.branch {
			t.Errorf("%q was placed in %v, %v, %v; want %+v", path, checkout, ok, err, want)
		}
	}
}

// A nested checkout whose directory name ends in a single dot (such as \\?\...\sub.) is found
// literally both below a plain superproject and below a verbatim superproject (\\?\...\outer ),
// without collapsing onto a sibling "sub" checkout. When only "sub" exists below a verbatim
// superproject, "sub./x.ts" still resolves to "sub" via Win32 normalization (#864, point 44).
func TestAnExplicitClaimBelowANameEndingInADotIsPlacedThere(t *testing.T) {
	base := t.TempDir()
	base = strings.ToUpper(base[:1]) + base[1:]
	dotted := `\\?\` + base + `\sub.`
	outerSpaced := `\\?\` + base + `\outer `
	nestedDotted := outerSpaced + `\sub.`
	nestedPlain := outerSpaced + `\plain`
	t.Cleanup(func() {
		for _, p := range []string{dotted, outerSpaced} {
			if err := os.RemoveAll(p); err != nil {
				t.Error(err)
			}
		}
	})
	for dir, branch := range map[string]string{
		base:          "root",
		base + `\sub`: "plain-sub",
		dotted:        "dotted-sub",
		outerSpaced:   "outer-spaced",
		nestedDotted:  "nested-dotted",
		nestedPlain:   "nested-plain",
	} {
		if err := os.MkdirAll(dir+`\.git`, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+`\.git\HEAD`, []byte("ref: refs/heads/"+branch+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	plainBound := binding.Bound{Worktree: base, Capabilities: binding.Capabilities("shell_scope\nfile_claims")}
	for path, want := range map[string]struct{ worktree, prefix, branch string }{
		"sub./x.ts":      {dotted, "sub.", "dotted-sub"},
		"sub./deep/x.ts": {dotted, "sub.", "dotted-sub"},
		"sub/x.ts":       {base + `\sub`, "sub", "plain-sub"},
	} {
		checkout, ok, err := fileClaim(plainBound, path)
		if err != nil || !ok || checkout["worktree"] != want.worktree || checkout["prefix"] != want.prefix || checkout["branch"] != want.branch {
			t.Errorf("plain root %q placed in %v, %v, %v; want %+v", path, checkout, ok, err, want)
		}
	}

	verbatimBound := binding.Bound{Worktree: outerSpaced, Capabilities: binding.Capabilities("shell_scope\nfile_claims")}
	for path, want := range map[string]struct{ worktree, prefix, branch string }{
		"sub./x.ts":   {nestedDotted, "sub.", "nested-dotted"},
		"plain/x.ts":  {nestedPlain, "plain", "nested-plain"},
		"plain./x.ts": {nestedPlain, "plain", "nested-plain"},
	} {
		checkout, ok, err := fileClaim(verbatimBound, path)
		if err != nil || !ok || checkout["worktree"] != want.worktree || checkout["prefix"] != want.prefix || checkout["branch"] != want.branch {
			t.Errorf("verbatim root %q placed in %v, %v, %v; want %+v", path, checkout, ok, err, want)
		}
	}
}
