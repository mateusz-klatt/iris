package integrate

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hook"
)

// Every integration runs Iris after a shell command. Without that event nothing a command changed
// would be claimed, and a worktree in reduced scope would never try the full status again (ADR 018
// decision 4). Each payload was captured from the client, so it does send the event.
func TestEveryIntegrationRunsIrisAfterACommand(t *testing.T) {
	captures := map[string]struct{ event, file string }{
		Claude:      {"PostToolUse", "PostToolUse-bash.json"},
		Codex:       {"PostToolUse", "PostToolUse-bash.json"},
		Copilot:     {"postToolUse", "postToolUse-bash.json"},
		Cursor:      {"afterShellExecution", "afterShellExecution.json"},
		Antigravity: {"PostToolUse", "post_tool_use_wake.json"},
		Grok:        {"PostToolUse", "PostToolUse-shell.json"},
		Kimi:        {"PostToolUse", "posttooluse.json"},
	}
	registered := regexp.MustCompile(`--event["',\s]+([A-Za-z]+)`)
	for _, c := range All() {
		t.Run(c.Name(), func(t *testing.T) {
			capture := captures[c.Name()]
			ev, err := hook.Decode(hook.Client(c.Name()), capture.event, mustRead(t, filepath.Join("..", "hook", "testdata", c.Name(), capture.file)))
			if err != nil || ev.Kind != hook.KindPostTool || ev.ToolClass != hook.ClassShell {
				t.Fatalf("%s is read as kind %q, class %q: %v", capture.event, ev.Kind, ev.ToolClass, err)
			}
			l := testLayout(t)
			if err := c.Install(l, &fakePlugins{}); err != nil {
				t.Fatal(err)
			}
			var events []string
			for _, m := range registered.FindAllStringSubmatch(string(mustRead(t, hookFile(t, c, l))), -1) {
				events = append(events, m[1])
			}
			if !slices.Contains(events, capture.event) {
				t.Fatalf("no hook for %s, only for %s", capture.event, strings.Join(events, " "))
			}
		})
	}
}
