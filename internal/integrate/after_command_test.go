package integrate

import (
	"encoding/json"
	"path/filepath"
	"regexp"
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
			installed := string(mustRead(t, hookFile(t, c, l)))
			var registered string
			if c.Name() == Kimi {
				for _, entry := range strings.Split(installed, "[[hooks]]") {
					if strings.Contains(entry, `event = "`+capture.event+`"`) {
						registered += entry
					}
				}
			} else {
				var file any
				if err := json.Unmarshal([]byte(installed), &file); err != nil {
					t.Fatal(err)
				}
				hooks, err := json.Marshal(hooksFor(file, capture.event, ev.ToolName))
				if err != nil {
					t.Fatal(err)
				}
				registered = string(hooks)
			}
			if !regexp.MustCompile(`--event["', ]+` + capture.event + `\b`).MatchString(registered) {
				t.Fatalf("no hook of Iris for %s after %s: %s", capture.event, ev.ToolName, registered)
			}
		})
	}
}

// hooksFor is what a hook file holds under the event for the tool: the entries without a matcher and
// those whose matcher takes the tool's name.
func hooksFor(file any, event, tool string) []any {
	var found []any
	object, _ := file.(map[string]any)
	for key, value := range object {
		if key != event {
			found = append(found, hooksFor(value, event, tool)...)
			continue
		}
		entries, _ := value.([]any)
		for _, entry := range entries {
			group, _ := entry.(map[string]any)
			matcher, _ := group["matcher"].(string)
			if regexp.MustCompile("^(?:"+matcher+")$").MatchString(tool) || matcher == "" {
				found = append(found, entry)
			}
		}
	}
	return found
}
