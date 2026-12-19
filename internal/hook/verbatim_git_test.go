package hook

import (
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/proc"
)

func TestHookRecordsFixedReasonForVerbatimGitRootWithoutLeakingPath(t *testing.T) {
	if got := failureText(gitinfo.ErrVerbatimGitRoot); got != failVerbatimGitRoot {
		t.Fatalf("failureText(ErrVerbatimGitRoot) = %q, want %q", got, failVerbatimGitRoot)
	}
	if got := FailureCategory(failVerbatimGitRoot); got != failVerbatimGitRoot {
		t.Fatalf("FailureCategory(failVerbatimGitRoot) = %q, want %q", got, failVerbatimGitRoot)
	}

	getenv := failureEnv(t)
	token := getenv("IRIS_TOKEN_FILE")
	const secretRoot = `\\?\C:\secret-owner\repo `
	out := (Runner{
		ClientName: "claude",
		EventName:  "PostToolUse",
		Stdin:      strings.NewReader(`{"session_id":"s1","cwd":"` + strings.ReplaceAll(secretRoot, `\`, `\\`) + `","tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"echo ok"}}`),
		Getenv:     getenv,
		Hub:        scriptHub{},
		Find:       func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: secretRoot}, nil },
		Host:       func() string { return "host" },
		Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
		after:      never,
		logAfter:   never,
	}).Run()
	assertAllow(t, ClientClaude, out)

	entries, err := ReadRecentFailures(token, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Error != failVerbatimGitRoot {
		t.Fatalf("failures = %+v, want single %q", entries, failVerbatimGitRoot)
	}
	if strings.Contains(entries[0].Error, "secret-owner") {
		t.Fatalf("failure leaked raw path: %q", entries[0].Error)
	}
}
