package hook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The captures in testdata/grok/unified-2.0 come from unified Grok Build 2.0.13 on macOS, and
// those in its linux directory from the same version on Linux (see each README). Files without
// a prefix were sent to the native --client grok hook, and claude-plugin-* files to a
// Claude-compatible hook that Grok loads from Claude settings.
const unifiedGrokDir = "testdata/grok/unified-2.0"

// unifiedGrokNativeDirs holds every directory of native captures; the shapes must agree on each OS.
var unifiedGrokNativeDirs = []string{unifiedGrokDir, unifiedGrokDir + "/linux"}

func unifiedGrokCapturesIn(t *testing.T, dir, prefix string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]byte{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, "claude-plugin-") != (prefix != "") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		got[strings.TrimPrefix(strings.TrimSuffix(name, ".json"), prefix)] = raw
	}
	if len(got) == 0 {
		t.Fatalf("no captures with prefix %q in %s", prefix, dir)
	}
	return got
}

// captureEvent is the --event argument a capture was recorded under: its file name up to the
// first dash, such as PreToolUse for PreToolUse-read_file.
func captureEvent(name string) string {
	event, _, _ := strings.Cut(name, "-")
	return event
}

func TestUnifiedGrokCapturesDecode(t *testing.T) {
	classes := map[string]ToolClass{
		"run_terminal_command": ClassShell,
		"read_file":            ClassRead,
		"write":                ClassEdit,
		"iris__whoami":         ClassMCP,
		"GetDynamicTools":      ClassOther,
	}
	// Iris does not yet know Grok 2.0's GetDynamicTools, so it logs it as an unknown tool.
	unknown := map[string]bool{"GetDynamicTools": true}
	for _, dir := range unifiedGrokNativeDirs {
		for name, raw := range unifiedGrokCapturesIn(t, dir, "") {
			t.Run(filepath.Base(dir)+"/"+name, func(t *testing.T) {
				ev, err := Decode(ClientGrok, captureEvent(name), raw)
				if err != nil {
					t.Fatal(err)
				}
				var common struct {
					SessionID string `json:"session_id"`
					CWD       string `json:"cwd"`
				}
				if err := json.Unmarshal(raw, &common); err != nil {
					t.Fatal(err)
				}
				if ev.SessionID == "" || ev.SessionID != common.SessionID || ev.CWD != common.CWD {
					t.Fatalf("session %q cwd %q, want %q %q", ev.SessionID, ev.CWD, common.SessionID, common.CWD)
				}
				_, tool, isTool := strings.Cut(name, "-")
				if !isTool || strings.HasPrefix(name, "Stop") {
					tool = ""
				}
				if ev.UnknownTool != unknown[tool] {
					t.Fatalf("tool %q unknown = %v", ev.ToolName, ev.UnknownTool)
				}
				if tool == "" {
					return
				}
				if ev.ToolName != tool || ev.ToolClass != classes[tool] {
					t.Fatalf("tool %q class %q, want %q %q", ev.ToolName, ev.ToolClass, tool, classes[tool])
				}
			})
		}
	}
}
