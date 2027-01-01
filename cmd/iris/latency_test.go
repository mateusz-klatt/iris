package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/store"
)

// buildMeasuredBinary builds ./cmd/iris with -modcacherw because TestMain points HOME at a
// temporary directory and CleanupTestDir cannot remove a read-only module cache left there.
func buildMeasuredBinary(t *testing.T, output string) {
	t.Helper()
	if out, err := exec.Command("go", "build", "-trimpath", "-modcacherw", "-o", output, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
}

// TestHookLatency measures process startup, decoding, repository discovery and real
// hub transactions. Opt in because this builds a binary and launches 100 processes.
func TestHookLatency(t *testing.T) {
	if os.Getenv("IRIS_MEASURE_LATENCY") != "1" {
		t.Skip("set IRIS_MEASURE_LATENCY=1 to measure 100 real pre-edit hooks")
	}
	binary := filepath.Join(t.TempDir(), "iris")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	buildMeasuredBinary(t, binary)
	repo := t.TempDir()
	init := exec.Command("git", "init", repo)
	if out, err := init.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = hub.New(s, "latency-token", []string{server.Listener.Addr().String()})
	server.Start()
	defer server.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err = os.WriteFile(token, []byte("latency-token"), 0600); err != nil {
		t.Fatal(err)
	}
	var env []string
	for _, v := range os.Environ() {
		key, _, _ := strings.Cut(v, "=")
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "IRIS_") || upper == "COPILOT_AGENT_SESSION_ID" || upper == "GROK_SESSION_ID" || upper == "CURSOR_CONVERSATION_ID" || upper == "ANTIGRAVITY_CONVERSATION_ID" {
			continue
		}
		env = append(env, v)
	}
	env = append(env, "IRIS_HUB_URL="+server.URL, "IRIS_TOKEN_FILE="+token)
	// Fail-open output alone would give misleading numbers, so only a hook with a claim in SQLite counts.
	// On a busy computer a hook can run out of its own time. Its log then says so, and another hook with
	// a path of its own takes its place, five times at most.
	samples := make([]time.Duration, 0, 100)
	late := 0
	for i := 0; len(samples) < 100; i++ {
		file := fmt.Sprintf("src/file%d.go", i)
		payload, err := json.Marshal(map[string]any{"session_id": "latency", "cwd": repo, "tool_name": "Edit", "tool_use_id": fmt.Sprintf("latency-%d", i), "tool_input": map[string]string{"file_path": filepath.Join(repo, filepath.FromSlash(file))}})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, "hook", "--client", "claude", "--event", "PreToolUse")
		cmd.Env = env
		cmd.Dir = repo
		cmd.Stdin = bytes.NewReader(payload)
		start := time.Now()
		out, err := cmd.CombinedOutput()
		elapsed := time.Since(start)
		if err != nil || strings.TrimSpace(string(out)) != "{}" {
			t.Fatalf("hook %d: %v: %s", i, err, out)
		}
		if claimedPaths(t, s)[file] {
			samples = append(samples, elapsed)
			continue
		}
		// The next hook hasn't started, so what was logged since the start is from this one.
		failures, err := hook.ReadRecentFailures(token, 100)
		expired := false
		for _, f := range failures {
			if f.Time.Before(start) {
				continue
			}
			t.Logf("hook %d logged at stage %q: %s", i, f.Stage, f.Error)
			expired = expired || f.Error == "hook deadline exceeded" || f.Error == "sessions directory lock held past its budget"
		}
		if late++; !expired || late > 5 {
			t.Fatalf("hook %d, started %s, took %s: no claim on %s, %d hooks without one so far (read error: %v)", i, start.UTC().Format(time.RFC3339Nano), elapsed, file, late, err)
		}
		t.Logf("hook %d ran out of time after %s and isn't counted", i, elapsed)
	}
	sorted := slices.Sorted(slices.Values(samples))
	t.Logf("hook latency os=%s arch=%s n=100 p50=%s p95=%s max=%s, %d more ran out of time", runtime.GOOS, runtime.GOARCH, sorted[49], sorted[94], sorted[99], late)
}

// claimedPaths is every path with a live claim in the one repository that the hooks registered.
// It is empty if none did.
func claimedPaths(t *testing.T, s *store.Store) map[string]bool {
	t.Helper()
	agents, err := s.Call(t.Context(), "agents", store.Request{All: true})
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, agent := range agents["agents"].([]map[string]any) {
		claims, err := s.Call(t.Context(), "claims", store.Request{RepositoryID: agent["repository_id"].(string)})
		if err != nil {
			t.Fatal(err)
		}
		for _, claim := range claims["claims"].([]map[string]any) {
			paths[claim["path"].(string)] = true
		}
	}
	return paths
}
