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
	samples := make([]time.Duration, 0, 100)
	starts := make([]time.Time, 0, 100)
	for i := range 100 {
		payload, err := json.Marshal(map[string]any{"session_id": "latency", "cwd": repo, "tool_name": "Edit", "tool_use_id": fmt.Sprintf("latency-%d", i), "tool_input": map[string]string{"file_path": filepath.Join(repo, "src", fmt.Sprintf("file%d.go", i))}})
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
		samples = append(samples, elapsed)
		starts = append(starts, start)
	}
	sorted := slices.Sorted(slices.Values(samples))
	t.Logf("hook latency os=%s arch=%s n=100 p50=%s p95=%s max=%s", runtime.GOOS, runtime.GOARCH, sorted[49], sorted[94], sorted[99])
	// Fail-open output alone would give misleading numbers: prove every edit reached SQLite.
	claimed := claimedPaths(t, s)
	// The hook's own log tells a passed deadline from an error. The hooks run one after another, so
	// an entry belongs to the last one that started before it. On a busy computer a few run out of
	// time, which is a result of this measurement. More of them, or a missing claim without such an
	// entry, is a fault.
	failures, err := hook.ReadRecentFailures(token, 100)
	missing, late := 0, 0
	for i := range samples {
		path := fmt.Sprintf("src/file%d.go", i)
		if claimed[path] {
			continue
		}
		missing++
		if slices.ContainsFunc(failures, func(f hook.Failure) bool {
			return (f.Error == "hook deadline exceeded" || f.Error == "sessions directory lock held past its budget") &&
				!f.Time.Before(starts[i]) && (i == len(starts)-1 || !f.Time.After(starts[i+1]))
		}) {
			late++
		}
		t.Logf("hook %d, started %s, took %s: no claim on %s", i, starts[i].UTC().Format(time.RFC3339Nano), samples[i], path)
	}
	for _, f := range failures {
		t.Logf("logged %s at stage %q: %s", f.Time.Format(time.RFC3339Nano), f.Stage, f.Error)
	}
	if missing > late || late > 5 {
		t.Errorf("measured fallback instead of real grants: %d of 100 hooks have no claim, %d of them ran out of time; %d logged failures (read error: %v)", missing, late, len(failures), err)
	}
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
