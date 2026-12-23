package hook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestEphemeralHooksUseHostContextAndLeaveEditsUnclaimed(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	for _, dir := range []string{root, nested} {
		if out, err := exec.Command("git", "init", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v: %s", dir, err, out)
		}
	}
	database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	var mu sync.Mutex
	var routes []string
	var handler http.Handler
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		routes = append(routes, req.URL.Path)
		mu.Unlock()
		handler.ServeHTTP(w, req)
	}))
	handler = hub.New(database, "secret", []string{server.Listener.Addr().String()})
	server.Start()
	defer server.Close()

	const host, session = "ephemeral-host", "scratch-session"
	token := tokenFile(t)
	env := map[string]string{"IRIS_EPHEMERAL": "1", "IRIS_TOKEN_FILE": token, "IRIS_HUB_URL": server.URL}
	getenv := func(key string) string { return env[key] }
	client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: getenv}}
	runner := Runner{
		ClientName: "claude", Getenv: getenv, Hub: client,
		Host:     func() string { return host },
		Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
		Find: func(dir string) (gitinfo.Repo, error) {
			t.Errorf("ephemeral hook attempted repository discovery in %q", dir)
			return gitinfo.Find(dir)
		},
		Status: func(ctx context.Context, dir string, scope gitinfo.Scope, attempt *gitinfo.Attempt) (map[string]string, error) {
			t.Errorf("ephemeral hook attempted to read git status in %q", dir)
			return gitinfo.StatusScope(ctx, dir, scope, attempt)
		},
		ShellDeadline: time.Hour, after: never, logAfter: never, lockClock: stands,
	}
	run := func(r Runner, event, payload string) Output {
		t.Helper()
		r.EventName, r.Stdin = event, strings.NewReader(payload)
		out := r.Run()
		if out.Exit != 0 || len(out.Stderr) != 0 {
			t.Fatalf("%s %s: stdout %q, stderr %q, exit %d", r.ClientName, event, out.Stdout, out.Stderr, out.Exit)
		}
		return out
	}
	base := `{"session_id":` + quote(session) + `,"cwd":` + quote(root)
	start := run(runner, "SessionStart", base+`}`)
	run(runner, "SubagentStart", base+`,"agent_id":"scratch-subagent"}`)
	assertAllow(t, ClientClaude, run(runner, "UserPromptSubmit", base+`,"prompt":"review"}`))
	assertAllow(t, ClientClaude, run(runner, "SubagentStop", base+`,"agent_id":"scratch-subagent"}`))
	assertAllow(t, ClientClaude, run(runner, "PreToolUse", base+`,"tool_name":"Read","tool_input":{"file_path":"edit.txt"}}`))

	agy := runner
	agy.ClientName = "antigravity"
	if out := run(agy, "PreInvocation", `{"conversationId":"scratch-ants","workspacePaths":[`+quote(t.TempDir())+`,`+quote(root)+`]}`); string(out.Stdout) != "{}\n" {
		t.Fatalf("Antigravity pre-invocation output %q", out.Stdout)
	}
	interactiveCursor(t)
	cursor := runner
	cursor.ClientName, cursor.Ancestor = "cursor", cursorAncestor
	if out := run(cursor, "stop", cursorStopPayload(root, 0)); string(out.Stdout) != "{}\n" {
		t.Fatalf("Cursor stop output %q", out.Stdout)
	}

	for _, file := range []string{"edit.txt", "nested/edit.txt"} {
		payload := writePayload(root, session, file)
		assertAllow(t, ClientClaude, run(runner, "PreToolUse", payload))
		if err := os.WriteFile(filepath.Join(root, file), []byte("changed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		assertAllow(t, ClientClaude, run(runner, "PostToolUse", payload))
	}
	shell := base + `,"tool_name":"Bash","tool_use_id":"shell","tool_input":{"command":"echo changed > shell.txt"}}`
	assertAllow(t, ClientClaude, run(runner, "PreToolUse", shell))
	if err := os.WriteFile(filepath.Join(root, "shell.txt"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"PostToolUse", "PostToolUseFailure"} {
		assertAllow(t, ClientClaude, run(runner, event, shell))
	}

	ctx := context.Background()
	bound, err := client.Bind(ctx, hubclient.BindRequest{Client: "claude", Host: host, SessionID: session})
	if err != nil || !bound.OutsideGit || !bound.HookSeen.Value || bound.RepositoryID == "" ||
		bound.ExecutionID == "" || !strings.Contains(string(start.Stdout), "Iris handle: "+bound.ExecutionID) {
		t.Fatalf("scratch session did not register outside git: %+v, %v, output %q", bound, err, start.Stdout)
	}
	view, err := database.Call(ctx, "ui_overview", store.Request{})
	if err != nil {
		t.Fatal(err)
	}
	repos := view["repositories"].([]map[string]any)
	if len(repos) != 1 || repos[0]["id"] != bound.RepositoryID || repos[0]["kind"] != "outside" ||
		repos[0]["host"] != host || repos[0]["name"] != "outside git on "+host ||
		!slices.Equal(repos[0]["aliases"].([]string), []string{"outside:" + host}) {
		t.Fatalf("ephemeral hook created checkout identity: %+v", repos)
	}
	if claims := view["claims"].([]map[string]any); len(claims) != 0 {
		t.Fatalf("ephemeral hook created claims: %+v", claims)
	}
	assertAllow(t, ClientClaude, run(runner, "SessionEnd", base+`}`))

	const outside = "/v1/sessions/outside"
	wantRoutes := []string{outside, outside, outside, outside, outside, "/v1/bind", outside, "/v1/executions/" + bound.ExecutionID + "/end"}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(routes, wantRoutes) {
		t.Fatalf("hub routes %v, want %v", routes, wantRoutes)
	}
	if failures, err := ReadRecentFailures(token, 20); err != nil || len(failures) != 0 {
		t.Fatalf("opt-in was logged as a hook failure: %+v, %v", failures, err)
	}
}
