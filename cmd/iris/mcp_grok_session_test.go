package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Grok Build 2.0 starts the MCP server without GROK_SESSION_ID (#589). The server reads the id the
// SessionStart hook wrote beside the token for its grok process, so binding can use the session
// rung. Other clients' environments are left alone, an id already set wins, and without the
// hook's file the variable stays empty.
func TestMCPSessionEnvReadsTheGrokHookSessionFile(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.MkdirAll(filepath.Join(dir, "grok-pids"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "grok-pids", "4242-1700000000000"), []byte("3ed6c3e4-0000-4000-8000-000000000001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"IRIS_TOKEN_FILE": token}
	getenv := func(key string) string { return env[key] }
	grok := func() (proc.Ancestor, error) {
		return proc.Ancestor{PID: 4242, StartMS: 1700000000000, Name: "grok", Exe: `C:\Users\user\.grok\bin\agent-host.exe`}, nil
	}

	if got := mcpSessionEnv("grok", getenv, grok, "")("GROK_SESSION_ID"); got != "3ed6c3e4-0000-4000-8000-000000000001" {
		t.Fatalf("grok session %q", got)
	}
	if got := mcpSessionEnv("claude", getenv, grok, "")("GROK_SESSION_ID"); got != "" {
		t.Fatalf("claude read the grok file: %q", got)
	}
	env["GROK_SESSION_ID"] = "already-set"
	if got := mcpSessionEnv("grok", getenv, grok, "")("GROK_SESSION_ID"); got != "already-set" {
		t.Fatalf("set variable replaced: %q", got)
	}
	delete(env, "GROK_SESSION_ID")
	other := func() (proc.Ancestor, error) {
		return proc.Ancestor{PID: 4243, StartMS: 1700000000000, Name: "grok"}, nil
	}
	if got := mcpSessionEnv("grok", getenv, other, "")("GROK_SESSION_ID"); got != "" {
		t.Fatalf("another grok process read %q", got)
	}
}

// With --token-file, the server finds the session file beside that token, not beside the one the
// environment names, and the resolver's own environment is left as it was.
func TestMCPSessionEnvFollowsTheResolvedTokenFile(t *testing.T) {
	flagDir, envDir := t.TempDir(), t.TempDir()
	for dir, id := range map[string]string{flagDir: "flag-session", envDir: "env-session"} {
		if err := os.MkdirAll(filepath.Join(dir, "grok-pids"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "grok-pids", "4242-1700000000000"), []byte(id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	envToken := filepath.Join(envDir, "token")
	getenv := func(key string) string {
		if key == "IRIS_TOKEN_FILE" {
			return envToken
		}
		return ""
	}
	grok := func() (proc.Ancestor, error) {
		return proc.Ancestor{PID: 4242, StartMS: 1700000000000, Name: "grok"}, nil
	}
	env := mcpSessionEnv("grok", getenv, grok, filepath.Join(flagDir, "token"))
	if got := env("GROK_SESSION_ID"); got != "flag-session" {
		t.Fatalf("session %q, want the one beside the --token-file token", got)
	}
	if got := env("IRIS_TOKEN_FILE"); got != envToken {
		t.Fatalf("resolver environment changed: IRIS_TOKEN_FILE %q", got)
	}
}

// runMCP installs the lookup: a Grok server whose environment has neither GROK_SESSION_ID nor
// IRIS_TOKEN_FILE, as Grok Build 2.0 starts it, and whose token comes only from --token-file,
// binds through the session rung to the session the hook recorded beside that token.
func TestMCPGrokBindsThroughTheHookSessionFile(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = hub.New(s, "grok-secret", []string{srv.Listener.Addr().String()})
	srv.Start()
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	token := filepath.Join(dir, "hub.token")
	if err = os.WriteFile(token, []byte("grok-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	const session = "3ed6c3e4-0000-4000-8000-000000000002"
	if err = os.MkdirAll(filepath.Join(dir, "grok-pids"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "grok-pids", "4242-1700000000000"), []byte(session+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	cwd, _ := os.Getwd()
	if _, err = s.Call(context.Background(), "sessions", store.Request{
		Client: "grok", Host: host, SessionID: session, Cwd: cwd, Worktree: cwd, Source: "hook",
		ClientPID: 4242, ClientPIDStartMS: 1700000000000,
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRIS_EXECUTION", "")
	t.Setenv("GROK_SESSION_ID", "")
	original := mcpAncestor
	t.Cleanup(func() { mcpAncestor = original })
	mcpAncestor = func(string) func() (proc.Ancestor, error) {
		return func() (proc.Ancestor, error) {
			return proc.Ancestor{PID: 4242, StartMS: 1700000000000, Name: "grok"}, nil
		}
	}

	conn, _ := connectMCPCommand(t, []string{"--client", "grok", "--hub-url", srv.URL, "--token-file", token}, "1.0")
	res, err := conn.CallTool(t.Context(), &mcp.CallToolParams{Name: "whoami", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("whoami: %+v err=%v", res, err)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var got struct {
		Rung    int    `json:"binding_rung"`
		Session string `json:"session_id"`
	}
	if err = json.Unmarshal(raw, &got); err != nil || got.Rung != 2 || got.Session != session {
		t.Fatalf("whoami %s: %v", raw, err)
	}
}
