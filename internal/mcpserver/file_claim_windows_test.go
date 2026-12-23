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
