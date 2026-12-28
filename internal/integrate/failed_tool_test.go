package integrate

import (
	"os"
	"strings"
	"testing"
)

// Claude Code and Kimi fire an event of their own after a tool that failed, and not the ordinary
// one. Before #1011 Iris registered no hook for it, so it never claimed what a failed command had
// changed. Such an integration is drift in the file with the hooks, and integrating again adds the
// event and leaves the rest as it was.
func TestIntegratingAgainAddsTheHookForAFailedTool(t *testing.T) {
	const event = "PostToolUseFailure"
	for name, older := range map[string]func(t *testing.T, complete string) string{
		Claude: func(t *testing.T, complete string) string {
			doc, err := readObject([]byte(complete))
			if err != nil {
				t.Fatal(err)
			}
			hooks := doc["hooks"].(map[string]any)
			if in, ok := findArgv(hooks[event], event); !ok || strings.Join(in.Argv[1:], " ") != "hook --client claude --event "+event {
				t.Fatalf("no hook for %s: %+v", event, hooks[event])
			}
			delete(hooks, event)
			raw, err := marshalJSON(doc)
			if err != nil {
				t.Fatal(err)
			}
			return string(raw)
		},
		Kimi: func(t *testing.T, complete string) string {
			if command := tomlCommand(complete, event); !strings.HasSuffix(command, " hook --client kimi --event "+event) {
				t.Fatalf("the hook for %s runs %q", event, command)
			}
			before, rest, _ := strings.Cut(complete, "[[hooks]]\nevent = \""+event+"\"\n")
			_, after, _ := strings.Cut(rest, "[[hooks]]\n")
			return before + "[[hooks]]\n" + after
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := testLayout(t)
			c, _ := ByName(name)
			if err := c.Install(l, &fakePlugins{}); err != nil {
				t.Fatal(err)
			}
			target := hookFile(t, c, l)
			complete := string(mustRead(t, target))
			if err := os.WriteFile(target, []byte(older(t, complete)), 0o600); err != nil {
				t.Fatal(err)
			}
			if drift, err := l.Drift(c); err != nil || len(drift) != 1 || drift[0] != target {
				t.Fatalf("drift %v %v, want only %s", drift, err, target)
			}
			if err := c.Install(l, &fakePlugins{}); err != nil {
				t.Fatal(err)
			}
			if again := string(mustRead(t, target)); again != complete {
				t.Fatalf("integrating again gave\n%s\nwant\n%s", again, complete)
			}
		})
	}
}
