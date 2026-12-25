package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpWakeFunction func(context.Context)

func (f mcpWakeFunction) Run(ctx context.Context) { f(ctx) }

func synchronousMCPObserver(t *testing.T) {
	t.Helper()
	original := mcpObserver
	t.Cleanup(func() { mcpObserver = original })
	mcpObserver = func(getenv func(string) string, client string) func(string) {
		observe := original(getenv, client)
		return func(text string) {
			synctest.Test(t, func(*testing.T) { observe(text) })
		}
	}
}

func connectMCPCommand(t *testing.T, args []string, version string) (*mcp.ClientSession, <-chan error) {
	t.Helper()
	serverSide, clientSide := mcp.NewInMemoryTransports()
	original := mcpStdioTransport
	t.Cleanup(func() { mcpStdioTransport = original })
	mcpStdioTransport = func() mcp.Transport { return serverSide }
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- runMCP(args)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), hangLimit)
	t.Cleanup(cancel)
	// Codex's captured handshake uses initialize. The SDK's newer default discovery flow does
	// not send that handshake or its initialized notification.
	session, err := mcp.NewClient(&mcp.Implementation{Name: "codex", Version: version}, nil).Connect(ctx, clientSide, &mcp.ClientSessionOptions{ProtocolVersion: "2025-06-18"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		waitMCPCommand(t, done)
	})
	return session, done
}

func waitMCPCommand(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("MCP stopped with error: %v", err)
		}
	case <-time.After(hangLimit):
		t.Fatal("MCP did not join its background workers")
	}
}

func mcpWakeTrap(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "an unbound MCP must not contact the hub", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "missing.token")
	t.Setenv("IRIS_HUB_URL", server.URL)
	t.Setenv("IRIS_TOKEN_FILE", token)
	t.Setenv("IRIS_EXECUTION", "")
	return token, &requests
}

func TestMCPWakeRejectsOtherClientsBeforeStartingAnything(t *testing.T) {
	original := newMCPWakeWorker
	t.Cleanup(func() { newMCPWakeWorker = original })
	var workers atomic.Int32
	newMCPWakeWorker = func(*binding.Resolver, *hook.Sessions, func() string, func(string)) mcpWakeWorker {
		workers.Add(1)
		return mcpWakeFunction(func(context.Context) {})
	}
	for _, args := range [][]string{
		{"--client", "claude", "--wake"},
		{"--client", "copilot", "--wake"},
		{"--client", "codex", "--wake", "extra"},
		{"--client", "codex", "--wake=invalid"},
	} {
		if err := runMCP(args); err == nil {
			t.Fatalf("invalid wake arguments were accepted: %v", args)
		}
	}
	if workers.Load() != 0 {
		t.Fatal("invalid wake arguments created a worker")
	}
}

func TestMCPWakeOptOutCreatesNoWorkerAndKeepsInitializationLazy(t *testing.T) {
	for _, args := range [][]string{
		{"--client", "codex", "--wake=false"},
		{"--client", "claude"},
		{"--client", "copilot"},
		{"--client", "cursor"},
		{"--client", "antigravity"},
		{"--client", "grok"},
		{"--client", "kimi"},
		{"--client", "kimi", "--wake=false"},
		// Kimi's web worker is retired (ADR 030): an old opt-in is accepted and starts nothing.
		{"--client", "kimi", "--wake"},
		{"--client", "kimi", "--wake=true"},
		{"--client", "claude", "--wake=false"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			token, requests := mcpWakeTrap(t)
			original := newMCPWakeWorker
			t.Cleanup(func() { newMCPWakeWorker = original })
			var workers atomic.Int32
			newMCPWakeWorker = func(*binding.Resolver, *hook.Sessions, func() string, func(string)) mcpWakeWorker {
				workers.Add(1)
				return mcpWakeFunction(func(context.Context) {})
			}
			session, done := connectMCPCommand(t, args, "0.167.0")
			tools, err := session.ListTools(t.Context(), nil)
			if err != nil || len(tools.Tools) != irisMCPToolCount {
				t.Fatalf("disabled-wake tools: %+v, %v", tools, err)
			}
			_ = session.Close()
			waitMCPCommand(t, done)
			if workers.Load() != 0 || requests.Load() != 0 {
				t.Fatalf("opt-out started %d workers and %d requests", workers.Load(), requests.Load())
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(token), "sessions")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("opt-out created session files: %v", err)
			}
		})
	}
}

func TestMCPWakeDefaultsOnForCodexSharesInitializeVersionAndJoinsItsWorker(t *testing.T) {
	token, requests := mcpWakeTrap(t)
	original := newMCPWakeWorker
	t.Cleanup(func() { newMCPWakeWorker = original })
	versionSeen := make(chan string, 1)
	canceled := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	newMCPWakeWorker = func(resolver *binding.Resolver, sessions *hook.Sessions, version func() string, observe func(string)) mcpWakeWorker {
		if version() != "" || resolver.Client != "codex" || resolver.Observe == nil || observe == nil || sessions.Dir() != filepath.Join(filepath.Dir(token), "sessions") {
			t.Error("the worker did not receive the uninitialized version and shared resolver/session paths")
		}
		return mcpWakeFunction(func(ctx context.Context) {
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-tick.C:
					if got := version(); got != "" {
						versionSeen <- got
						<-ctx.Done()
						close(canceled)
						<-release
						return
					}
				case <-ctx.Done():
					close(canceled)
					return
				}
			}
		})
	}
	session, done := connectMCPCommand(t, []string{"--client", "codex"}, "0.167.0")
	select {
	case got := <-versionSeen:
		if got != "0.167.0" {
			t.Fatalf("worker version = %q", got)
		}
	case <-time.After(hangLimit):
		t.Fatal("the initialize version did not reach the worker")
	}
	_ = session.Close()
	select {
	case <-canceled:
	case <-time.After(hangLimit):
		t.Fatal("MCP EOF did not cancel its worker")
	}
	select {
	case err := <-done:
		t.Fatalf("MCP returned before its worker stopped: %v", err)
	default:
	}
	// The cleanup closes release before joining the command. It remains blocked above until
	// that release, proving that the command joins rather than abandoning its worker.
	if requests.Load() != 0 {
		t.Fatal("initialize contacted the hub")
	}
}

func TestMCPWakeInvalidTokenPathIsObservedAndLeavesToolsAvailable(t *testing.T) {
	for _, key := range []string{"HOME", "USERPROFILE", "AppData", "XDG_CONFIG_HOME", "IRIS_TOKEN_FILE"} {
		t.Setenv(key, "")
	}
	originalObserver, originalWorker := mcpObserver, newMCPWakeWorker
	t.Cleanup(func() { mcpObserver, newMCPWakeWorker = originalObserver, originalWorker })
	observed := make(chan string, 1)
	mcpObserver = func(_ func(string) string, client string) func(string) {
		if client != "codex" {
			t.Errorf("observation client = %q", client)
		}
		return func(reason string) { observed <- reason }
	}
	var workers atomic.Int32
	newMCPWakeWorker = func(*binding.Resolver, *hook.Sessions, func() string, func(string)) mcpWakeWorker {
		workers.Add(1)
		return mcpWakeFunction(func(context.Context) {})
	}
	session, done := connectMCPCommand(t, []string{"--client", "codex", "--wake"}, "0.167.0")
	select {
	case got := <-observed:
		if got != "wake_invalid_state" {
			t.Fatalf("invalid-state observation = %q", got)
		}
	case <-time.After(hangLimit):
		t.Fatal("the unusable token path was not observed")
	}
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != irisMCPToolCount || workers.Load() != 0 {
		t.Fatalf("unusable wake state affected tools: %+v, %v; workers %d", tools, err, workers.Load())
	}
	_ = session.Close()
	waitMCPCommand(t, done)
}

func TestMCPWakeRealWorkerWaitsForBindingAfterInitialize(t *testing.T) {
	token, requests := mcpWakeTrap(t)
	session, done := connectMCPCommand(t, []string{"--client", "codex", "--wake"}, "0.167.0")
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != irisMCPToolCount {
		t.Fatalf("unbound initialized tools: %+v, %v", tools, err)
	}
	_ = session.Close()
	waitMCPCommand(t, done)
	if requests.Load() != 0 {
		t.Fatal("initialize armed an unbound wake worker")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(token), "sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an initialized unbound wake created session files: %v", err)
	}
}

func TestMCPWakeUnboundStdioEOFLeavesNoNetworkOrSessionFiles(t *testing.T) {
	token, requests := mcpWakeTrap(t)
	stdin, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	original := os.Stdin
	os.Stdin = stdin
	defer func() { os.Stdin = original }()
	if err := runMCP([]string{"--client", "codex"}); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 0 {
		t.Fatal("an unbound wake contacted the hub before stdin EOF")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(token), "sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an unbound wake created session files: %v", err)
	}
}

func TestMCPObserverPinsResolvedTokenAndSkipsConfigRereads(t *testing.T) {
	synchronousMCPObserver(t)
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "AppData", "XDG_CONFIG_HOME"} {
		t.Setenv(key, home)
	}
	t.Setenv("IRIS_TOKEN_FILE", "")
	t.Setenv("IRIS_EXECUTION", "")

	defaultToken, _, err := (hubclient.EnvConfig{}).BaseTokenPath()
	if err != nil {
		t.Fatal(err)
	}
	relocatedDir := filepath.Join(home, "relocated")
	if err := os.MkdirAll(relocatedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	relocatedToken := filepath.Join(relocatedDir, "hub.token")
	cfgPath := filepath.Join(filepath.Dir(defaultToken), "client.json")
	if err := hubclient.UpdateConfig(cfgPath, hubclient.FileConfig{
		Hub:       "http://127.0.0.1:1",
		TokenFile: relocatedToken,
	}); err != nil {
		t.Fatal(err)
	}

	origObs, origWorker := mcpObserver, newMCPWakeWorker
	t.Cleanup(func() { mcpObserver, newMCPWakeWorker = origObs, origWorker })
	var capturedGetenv func(string) string
	mcpObserver = func(getenv func(string) string, client string) func(string) {
		capturedGetenv = getenv
		return origObs(getenv, client)
	}
	observeCh := make(chan func(string), 1)
	newMCPWakeWorker = func(_ *binding.Resolver, _ *hook.Sessions, _ func() string, observe func(string)) mcpWakeWorker {
		observeCh <- observe
		return mcpWakeFunction(func(ctx context.Context) { <-ctx.Done() })
	}

	session, done := connectMCPCommand(t, []string{"--client", "codex"}, "0.167.0")
	observe := <-observeCh
	if capturedGetenv == nil || capturedGetenv("IRIS_TOKEN_FILE") != relocatedToken || capturedGetenv("HOME") != "" {
		t.Fatalf("observer env was not pinned to resolved token: got IRIS_TOKEN_FILE=%q HOME=%q", capturedGetenv("IRIS_TOKEN_FILE"), capturedGetenv("HOME"))
	}

	// Overwrite client.json to point elsewhere after MCP started: repeated observations
	// must keep writing to the pinned relocated log without re-reading client.json.
	otherDir := filepath.Join(home, "other")
	if err := os.MkdirAll(otherDir, 0o700); err != nil {
		t.Fatal(err)
	}
	otherToken := filepath.Join(otherDir, "hub.token")
	if err := hubclient.UpdateConfig(cfgPath, hubclient.FileConfig{
		Hub:       "http://127.0.0.1:1",
		TokenFile: otherToken,
	}); err != nil {
		t.Fatal(err)
	}

	for range 5 {
		observe("wake_stream_following")
	}
	if entries, err := hook.ReadRecentObservations(relocatedToken, 10); err != nil || len(entries) != 5 {
		t.Fatalf("pinned observations = %d (%v), want 5", len(entries), err)
	}
	for name, path := range map[string]string{"other": otherToken, "default": defaultToken} {
		if entries, err := hook.ReadRecentObservations(path, 10); err != nil || len(entries) != 0 {
			t.Fatalf("%s log unexpectedly received entries after config rewrite: %+v, err=%v", name, entries, err)
		}
	}
	_ = session.Close()
	waitMCPCommand(t, done)
}

func TestMCPAntigravityWaitFlagExposesToolOnlyForAntigravity(t *testing.T) {
	for _, args := range [][]string{
		{"--client", "claude", "--mcp-wake"},
		{"--client", "codex", "--mcp-wake"},
	} {
		if err := runMCP(args); err == nil || !strings.Contains(err.Error(), "--mcp-wake requires --client antigravity") {
			t.Fatalf("runMCP(%v) = %v", args, err)
		}
	}

	_, _ = mcpWakeTrap(t)
	session, done := connectMCPCommand(t, []string{"--client", "antigravity", "--mcp-wake"}, "1.6.4")
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range tools.Tools {
		if tool.Name == hook.AntigravityWaitTool {
			found = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				t.Fatalf("%s is not marked read-only: %+v", tool.Name, tool.Annotations)
			}
		}
	}
	if !found || len(tools.Tools) != irisMCPToolCount+1 {
		t.Fatalf("tools count = %d (found=%v), want %d", len(tools.Tools), found, irisMCPToolCount+1)
	}
	_ = session.Close()
	waitMCPCommand(t, done)
}
