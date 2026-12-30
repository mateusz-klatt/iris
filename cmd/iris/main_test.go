package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/integrate"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// hangLimit ends a test of a command that hangs. It doesn't say how fast Iris is, so it leaves
// room for a busy computer, where such a test can take several times as long (#788).
const hangLimit = time.Minute

// TestMain points every user directory at a temporary one. These tests inject hook
// failures on purpose, and those must never reach the real hook-failures.log, where
// iris doctor would report them as genuine.
func TestMain(m *testing.M) {
	// Command tests do not inherit whichever agent happens to be running the test suite.
	mcpAncestor = func(string) func() (proc.Ancestor, error) {
		return func() (proc.Ancestor, error) { return proc.Ancestor{}, proc.ErrNotFound }
	}
	// An exported credential must not point hook failures at the real home.
	for _, key := range []string{"IRIS_HUB_URL", "IRIS_TOKEN_FILE"} {
		if err := os.Unsetenv(key); err != nil {
			panic(err)
		}
	}
	// These children inherit the parent's temporary home and can exit or be
	// killed inside a test, before m.Run returns. Only the parent owns cleanup.
	if os.Getenv("IRIS_TEST_MCP_CHILD") == "1" || os.Getenv("IRIS_TEST_HOOK_CHILD") == "1" || os.Getenv("IRIS_CMD_INTEGRATE_AGY_HELPER") == "1" {
		restore := config.SetPinnedForTest(filepath.Join(os.Getenv("HOME"), "pinned-iris"))
		code := m.Run()
		restore()
		os.Exit(code)
	}
	// Client-specific paths bypass the temporary home. Subprocess fixtures
	// above still inherit any explicit overrides set by the parent test.
	for _, key := range []string{"CODEX_HOME", "COPILOT_HOME", "GROK_HOME", "KIMI_CODE_HOME", "IRIS_STATE_DIR"} {
		if err := os.Unsetenv(key); err != nil {
			panic(err)
		}
	}
	dir, err := os.MkdirTemp("", "iris-test-home")
	if err != nil {
		panic(err)
	}
	hostBuildEnv = captureHostEnv(os.LookupEnv)
	for _, key := range []string{"HOME", "USERPROFILE", "AppData", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		if err = os.Setenv(key, dir); err != nil {
			panic(err)
		}
	}
	restore := config.SetPinnedForTest(filepath.Join(dir, "pinned-iris"))
	code := m.Run()
	restore()
	integrate.CleanupFake()
	integrate.CleanupTestDir(dir, "iris-test-home")
	os.Exit(code)
}
