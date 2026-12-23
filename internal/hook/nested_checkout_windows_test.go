package hook

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// Beside a checkout named "child", Windows can hold another one named "child ". A session in the
// checkout around them that edits a file in the second one touches it there, not in its sibling.
func TestAnEditReachesACheckoutWhoseNameEndsInASpace(t *testing.T) {
	outer := t.TempDir()
	outer = strings.ToUpper(outer[:1]) + outer[1:]
	plain := filepath.Join(outer, "child")
	spaced := `\\?\` + plain + " "
	t.Cleanup(func() {
		if err := os.RemoveAll(spaced); err != nil {
			t.Error(err)
		}
	})
	for dir, name := range map[string]string{outer: "outer", plain: "plain", spaced: "spaced"} {
		git := dir + `\.git`
		if err := os.MkdirAll(git, 0o755); err != nil {
			t.Fatal(err)
		}
		for file, text := range map[string]string{
			"HEAD":   "ref: refs/heads/main\n",
			"config": "[remote \"origin\"]\n\turl = https://example.com/" + name + ".git\n",
		} {
			if err := os.WriteFile(git+`\`+file, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, path := range []string{"child /x.txt", plain + ` \x.txt`} {
		body, err := json.Marshal(map[string]any{
			"session_id": "s1", "cwd": outer, "tool_name": "Write", "tool_use_id": "t1", "tool_input": map[string]string{"file_path": path},
		})
		if err != nil {
			t.Fatal(err)
		}
		var touches []hubclient.TouchFilesRequest
		out := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      bytes.NewReader(body),
			Getenv:     failureEnv(t),
			Hub:        allowFileHub{files: &touches},
			Host:       func() string { return "host" },
			Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:      never,
			logAfter:   never,
		}.Run()
		assertAllow(t, ClientClaude, out)
		if len(touches) != 1 || len(touches[0].Groups) != 1 {
			t.Fatalf("an edit of %q touched %+v, want one checkout", path, touches)
		}
		if g := touches[0].Groups[0]; g.Worktree != spaced || g.RemoteURL != "https://example.com/spaced.git" || !slices.Equal(g.Paths, []string{"x.txt"}) {
			t.Errorf("an edit of %q touched %v in %q of %s, want x.txt in %q", path, g.Paths, g.Worktree, g.RemoteURL, spaced)
		}
	}
}
