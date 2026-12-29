package hook

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// With ephemeral mode off, ordinary hook requests retain their wire shapes. A post-shell
// hook run in isolation sends only a baseline. Use a fixed checkout identity and process
// so the request bytes are independent of the host running the test.
func TestEphemeralOffHubRequests(t *testing.T) {
	const root = "/work/review.V9MS1f"
	const claude = `{"session_id":"s","cwd":"` + root + `"}`
	const shell = `{"session_id":"s","cwd":"` + root + `","tool_name":"Bash","tool_input":{"command":"touch a.go"}}`
	const edit = `{"session_id":"s","cwd":"` + root + `","tool_name":"Write","tool_use_id":"t1","tool_input":{"file_path":"` + root + `/a.go"}}`
	const editRequest = `POST /v1/claims/touch/files {"execution_id":"ex_wire","generation":1,"tool_call_id":"c5a22f2468d30152fbba6c2f2c297e15dcfde9d551477743a2e8080cc132e766","groups":[{"worktree":"` + root + `","worktree_id":"worktree-42","common_dir":"` + root + `/.git","remote_url":"https://example.invalid/team/review.git","root_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","branch":"main","paths":["a.go"]}]}`
	const endRequest = `POST /v1/sessions/end {"client":"claude","host":"wire-host","session_id":"s","generation":0}`
	const sessionBody = `{"common_dir":"` + root + `/.git","generation":0,"client":%q,"session_id":%q,"host":"wire-host","cwd":"` + root + `","worktree":"` + root + `","worktree_id":"worktree-42","remote_url":"https://example.invalid/team/review.git","root_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","branch":"main","parent_session_id":%q,"client_pid":%d,"client_pid_start_ms":%d,"single_session":%t,"source":"hook"}`
	const sessionRoute = "POST /v1/sessions "
	claudeBody := fmt.Sprintf(sessionBody, "claude", "s", "", 42, 99, false)
	claudeSession := sessionRoute + claudeBody
	shellRequest := func(phase string) string {
		return `POST /v1/shell/reconcile ` + strings.TrimSuffix(claudeBody, "}") + `,"kind":"` + phase + `","status":{"a.go":"working"}}`
	}

	interactiveCursor(t)
	for _, tc := range []struct {
		client               Client
		name, event, payload string
		want                 []string
	}{
		{ClientClaude, "start", "SessionStart", claude, []string{claudeSession}},
		{ClientClaude, "subagent start", "SubagentStart", `{"session_id":"s","subagent_id":"child","cwd":"` + root + `"}`, []string{sessionRoute + fmt.Sprintf(sessionBody, "claude", "child", "s", 42, 99, false)}},
		{ClientClaude, "prompt", "UserPromptSubmit", claude, []string{claudeSession}},
		{ClientAntigravity, "pre-invocation", "PreInvocation", `{"conversationId":"s","workspacePaths":["` + root + `"]}`, []string{sessionRoute + fmt.Sprintf(sessionBody, "antigravity", "s", "", 42, 99, false)}},
		{ClientCursor, "stop", "stop", cursorStopPayload(root, 0), []string{sessionRoute + fmt.Sprintf(sessionBody, "cursor", "s", "", 295482, 1, true)}},
		{ClientClaude, "end", "SessionEnd", claude, []string{endRequest}},
		{ClientClaude, "edit", "PreToolUse", edit, []string{claudeSession, editRequest}},
		{ClientClaude, "before shell", "PreToolUse", shell, []string{shellRequest("before")}},
		{ClientClaude, "after shell without receipt", "PostToolUse", shell, []string{shellRequest("before")}},
		{ClientClaude, "after failed shell without receipt", "PostToolUseFailure", shell, []string{shellRequest("before")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := []string{""}
			if tc.event == "SessionStart" {
				values = append(values, "0", "true", "01", " 1", "1 ", "2")
			}
			for _, value := range values {
				t.Run(fmt.Sprintf("value=%q", value), func(t *testing.T) {
					const reply = `{"execution_id":"ex_wire","generation":1,"capabilities":["file_claims"]}`
					var requests []string
					transport := restoreTransport(func(req *http.Request) (*http.Response, error) {
						raw, err := io.ReadAll(req.Body)
						if err != nil {
							return nil, err
						}
						requests = append(requests, req.Method+" "+req.URL.Path+" "+string(raw))
						body := reply
						switch req.URL.Path {
						case "/v1/sessions/end":
							body = `{"ended":true,"execution_id":"ex_wire","generation":1}`
						case "/v1/shell/reconcile":
							body = `{"session":` + reply + `}`
						case "/v1/claims/touch/files":
							body = `{"action":"allow"}`
						}
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
					})
					env := failureEnv(t)
					r := Runner{
						ClientName: string(tc.client), EventName: tc.event, Stdin: strings.NewReader(tc.payload),
						Getenv: func(key string) string {
							if key == "IRIS_EPHEMERAL" {
								return value
							}
							return env(key)
						},
						Hub:  &hubclient.Client{Config: hubURL("http://127.0.0.1:1"), HTTP: &http.Client{Transport: transport}},
						Host: func() string { return "wire-host" },
						Ancestor: func() (proc.Ancestor, error) {
							return proc.Ancestor{PID: 42, StartMS: 99}, nil
						},
						Find: func(dir string) (gitinfo.Repo, error) {
							return gitinfo.Repo{Worktree: dir, WorktreeID: "worktree-42", GitDir: dir + "/.git", CommonDir: dir + "/.git", RemoteURL: "https://example.invalid/team/review.git", RootCommit: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Branch: "main"}, nil
						},
						Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
							return map[string]string{"a.go": "working"}, nil
						},
						after: never, logAfter: never, lockClock: stands, ShellDeadline: time.Hour,
					}
					if tc.client == ClientCursor {
						r.Ancestor = cursorAncestor
					}
					if out := r.Run(); out.Exit != 0 || len(out.Stderr) != 0 {
						t.Fatalf("hook exit %d, stderr %q", out.Exit, out.Stderr)
					}
					if !slices.Equal(requests, tc.want) {
						t.Fatalf("requests differ\n got: %q\nwant: %q", requests, tc.want)
					}
					if failures, err := ReadRecentFailures(env("IRIS_TOKEN_FILE"), 10); err != nil || len(failures) != 0 {
						t.Fatalf("hook failures: %v, %v", failures, err)
					}
				})
			}
		})
	}
}
