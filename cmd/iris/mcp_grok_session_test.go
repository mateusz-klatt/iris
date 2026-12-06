package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mateusz-klatt/iris/internal/proc"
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

	if got := mcpSessionEnv("grok", getenv, grok)("GROK_SESSION_ID"); got != "3ed6c3e4-0000-4000-8000-000000000001" {
		t.Fatalf("grok session %q", got)
	}
	if got := mcpSessionEnv("claude", getenv, grok)("GROK_SESSION_ID"); got != "" {
		t.Fatalf("claude read the grok file: %q", got)
	}
	env["GROK_SESSION_ID"] = "already-set"
	if got := mcpSessionEnv("grok", getenv, grok)("GROK_SESSION_ID"); got != "already-set" {
		t.Fatalf("set variable replaced: %q", got)
	}
	delete(env, "GROK_SESSION_ID")
	other := func() (proc.Ancestor, error) {
		return proc.Ancestor{PID: 4243, StartMS: 1700000000000, Name: "grok"}, nil
	}
	if got := mcpSessionEnv("grok", getenv, other)("GROK_SESSION_ID"); got != "" {
		t.Fatalf("another grok process read %q", got)
	}
}
