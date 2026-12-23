package hook

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/proc"
)

// The captures in testdata/grok/unified-2.0 come from unified Grok Build 2.0.13 on macOS, and
// those in its linux and windows directories from the same version on Linux and Windows (see
// each README). Files without
// a prefix were sent to the native --client grok hook, and claude-plugin-* files to a
// Claude-compatible hook that Grok loads from Claude settings.
const unifiedGrokDir = "testdata/grok/unified-2.0"

// unifiedGrokNativeDirs holds every directory of native captures; the shapes must agree on each OS.
var unifiedGrokNativeDirs = []string{unifiedGrokDir, unifiedGrokDir + "/linux", unifiedGrokDir + "/windows"}

// unifiedGrokClaudeDirs holds every directory with Claude-compatible captures.
var unifiedGrokClaudeDirs = []string{unifiedGrokDir, unifiedGrokDir + "/windows"}

// unifiedGrokHost is where Grok 2.0.13 installs its executable on macOS, which every launch
// name runs.
const unifiedGrokHost = "/Users/user/.grok/downloads/agent-host-2.0.13-macos-x86_64"

// unifiedGrokWindowsHost is the image the Windows captures' grok.exe links to.
const unifiedGrokWindowsHost = `C:\Users\user\.grok\bin\agent-host.exe`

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
		"AwaitShell":           ClassOther,
	}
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
				if ev.UnknownTool {
					t.Fatalf("tool %q is unknown", ev.ToolName)
				}
				_, tool, isTool := strings.Cut(name, "-")
				if !isTool || strings.HasPrefix(name, "Stop") {
					return
				}
				if ev.ToolName != tool || ev.ToolClass != classes[tool] {
					t.Fatalf("tool %q class %q, want %q %q", ev.ToolName, ev.ToolClass, tool, classes[tool])
				}
			})
		}
	}
}

// TestUnifiedGrokClaudeHooksStayNeutral replays the Claude-compatible captures as the Iris Claude
// plugin's hook would receive them under unified Grok Build: GROK_SESSION_ID names the session
// (true of every capture) and the nearest client process runs Grok's agent-host. Grok's own
// hook registers the session, so the Claude hook makes no hub call and answers Claude's no-op.
// Each capture also runs without GROK_SESSION_ID, so the executable alone must identify Grok.
func TestUnifiedGrokClaudeHooksStayNeutral(t *testing.T) {
	for _, dir := range unifiedGrokClaudeDirs {
		host := unifiedGrokHost
		if filepath.Base(dir) == "windows" {
			host = unifiedGrokWindowsHost
		}
		for name, raw := range unifiedGrokCapturesIn(t, dir, "claude-plugin-") {
			t.Run(filepath.Base(dir)+"/"+name, func(t *testing.T) {
				var common struct {
					SessionID string `json:"session_id"`
				}
				if err := json.Unmarshal(raw, &common); err != nil || common.SessionID == "" {
					t.Fatalf("session %q: %v", common.SessionID, err)
				}
				for _, run := range []struct {
					launch      string
					withSession bool
				}{{"cursor-agent", true}, {"agent", true}, {"grok", true}, {"cursor-agent", false}, {"agent", false}} {
					launch := run.launch
					token := failureEnv(t)("IRIS_TOKEN_FILE")
					calls := 0
					out := Runner{
						ClientName: "claude",
						EventName:  captureEvent(name),
						Stdin:      bytes.NewReader(raw),
						Getenv: func(key string) string {
							switch key {
							case "IRIS_TOKEN_FILE":
								return token
							case "GROK_SESSION_ID":
								if run.withSession {
									return common.SessionID
								}
							}
							return ""
						},
						Ancestor: func() (proc.Ancestor, error) {
							name, _ := proc.ClientNameOf(proc.Snapshot{Name: launch, Exe: host}, nil)
							return proc.Ancestor{PID: 4242, StartMS: 1700000000000, Name: name, Exe: host}, nil
						},
						Hub:       &countingHub{fn: func() { calls++ }},
						after:     never,
						logAfter:  never,
						lockClock: stands,
					}.Run()
					if string(out.Stdout) != "{}\n" || out.Exit != 0 {
						t.Fatalf("%s: output %q exit %d", launch, out.Stdout, out.Exit)
					}
					if calls != 0 {
						t.Fatalf("%s: cross-loaded Claude hook made %d hub calls", launch, calls)
					}
					if got := observedOnly(t, token); got.Error != crossLoadText(ClientGrok) {
						t.Fatalf("%s: %+v", launch, got)
					}
				}
			})
		}
	}
}
