package hook

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// Where git can't work, a shell command is allowed and its changes are not claimed. The failure log
// says why, in a fixed text without the path.
func TestAShellCommandWhereGitCannotWorkIsLogged(t *testing.T) {
	getenv := failureEnv(t)
	const root = `\\?\C:\private-owner\repo `
	input, err := json.Marshal(map[string]any{
		"session_id": "s1", "cwd": root, "tool_name": "Bash", "tool_use_id": "t1", "tool_input": map[string]string{"command": "echo ok"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reconciled := ""
	out := (Runner{
		ClientName: "claude",
		EventName:  "PostToolUse",
		Stdin:      strings.NewReader(string(input)),
		Getenv:     getenv,
		Hub:        scriptHub{phase: &reconciled},
		Find:       func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
		Host:       func() string { return "host" },
		Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
		after:      never,
		logAfter:   never,
		lockClock:  stands,
		// The budget of a shell reconcile is real time too, and a slow computer can spend it first.
		shellTimeout: noShellWallTimeout,
	}).Run()
	assertAllow(t, ClientClaude, out)
	if reconciled != "" {
		t.Errorf("the hub was asked to reconcile %q", reconciled)
	}
	want := gitinfo.ErrGitRoot.Error()
	if got := waitForFailure(t, getenv("IRIS_TOKEN_FILE")).Error; got != want || FailureCategory(got) != want {
		t.Errorf("logged %q in category %q, want %q", got, FailureCategory(got), want)
	}
}
