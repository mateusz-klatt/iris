package hook

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestCursorRebasedWorkspaceSeparator(t *testing.T) {
	for _, tc := range []struct{ workspace, path, want string }{
		{"/worktree", `/worktree\probe.txt`, "/worktree/probe.txt"},
		{"/worktree/", `/worktree/\probe.txt`, "/worktree/probe.txt"},
		{"/", `/\probe.txt`, "/probe.txt"},
		{"/worktree", `/worktree/a\b.go`, `/worktree/a\b.go`},
		{"/worktree", `/worktree-other\probe.txt`, `/worktree-other\probe.txt`},
		{`C:\worktree`, `C:\worktree\probe.txt`, `C:\worktree\probe.txt`},
		{"//server/share", `//server/share\probe.txt`, `//server/share\probe.txt`},
	} {
		payload, err := json.Marshal(map[string]any{
			"session_id":      "s1",
			"workspace_roots": []string{tc.workspace},
			"tool_name":       "Write",
			"tool_input":      map[string]string{"file_path": tc.path},
		})
		if err != nil {
			t.Fatal(err)
		}
		ev, err := (cursorAdapter{}).Decode("preToolUse", payload)
		if err != nil || ev.CWD != tc.workspace || !slices.Equal(ev.Paths, []string{tc.want}) {
			t.Errorf("workspace %q, path %q: cwd %q, paths %q, err %v; want %q", tc.workspace, tc.path, ev.CWD, ev.Paths, err, tc.want)
		}
	}
}
