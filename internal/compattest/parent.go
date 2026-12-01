//go:build compat

// Package compattest shares subprocess fixtures between compatibility tests.
package compattest

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/proc"
)

// ScrubEnv removes inherited Iris and client settings before the caller adds fixture values.
func ScrubEnv(env []string) []string {
	prefixes := []string{
		"IRIS_", "CLAUDE_", "CODEX_", "COPILOT_", "CURSOR_", "ANTIGRAVITY_", "AGY_", "GROK_", "KIMI_",
	}
	clean := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		key = strings.ToUpper(key)
		if key != "CLAUDECODE" && !slices.ContainsFunc(prefixes, func(prefix string) bool {
			return strings.HasPrefix(key, prefix)
		}) {
			clean = append(clean, entry)
		}
	}
	return clean
}

// RunUnderParent re-executes a top-level test under a recognized client name.
// The inner test is the immediate parent of both versions' children and
// returns its process tuple for seeding or checking live registrations.
// Pass the environment needed by the inner test, including any Go cache paths.
func RunUnderParent(t *testing.T, name string, env []string) (proc.Snapshot, bool) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSuffix(filepath.Base(self), ".exe") == name {
		parent, ok := proc.Lookup(os.Getpid())
		want, _ := proc.ClientName(name)
		client, recognized := proc.ClientNameOf(parent, nil)
		if !ok || !recognized || client != want || parent.StartMS <= 0 {
			t.Fatalf("expected a recognizable %s parent, got %+v", name, parent)
		}
		return parent, true
	}

	parent := filepath.Join(t.TempDir(), name)
	if runtime.GOOS == "windows" {
		parent += ".exe"
	}
	copyExecutable(t, self, parent)
	cmd := exec.CommandContext(t.Context(), parent, "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	cmd.Env = ScrubEnv(env)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: "+t.Name()+" (") {
		t.Fatalf("test under %s parent: %v\n%s", name, err, out)
	}
	if testing.Verbose() {
		t.Logf("test under %s parent:\n%s", name, out)
	}
	return proc.Snapshot{}, false
}

// NamedParentBinary copies the running test binary to a file named for a client,
// so a child process can be started under a recognizable client parent.
func NamedParentBinary(t *testing.T, name string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	copyExecutable(t, self, path)
	return path
}

func copyExecutable(t *testing.T, source, target string) {
	t.Helper()
	from, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = from.Close() }()
	to, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(to, from)
	closeErr := to.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatalf("copy parent executable to %s: %v, close: %v", target, copyErr, closeErr)
	}
}
