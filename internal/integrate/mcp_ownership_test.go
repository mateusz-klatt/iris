package integrate

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestJSONClientsKeepAnotherServerNamedIris(t *testing.T) {
	for _, name := range []string{Cursor, Copilot, Antigravity, Kimi, Claude} {
		t.Run(name, func(t *testing.T) {
			l := testLayout(t)
			c, _ := ByName(name)
			files, err := c.Files(l)
			if err != nil {
				t.Fatal(err)
			}
			file := files[1]
			if name == Claude {
				file = files[3]
			}
			plugins := &fakePlugins{}
			mine := `{"mcpServers":{"iris":{"command":"other","args":["mcp","--client","` + name + `"]},"keep":{}}}` + "\n"
			seedFile(t, file, mine)
			check := func() {
				t.Helper()
				if got := string(mustRead(t, file)); got != mine {
					t.Fatalf("changed another server: %s", got)
				}
			}
			if _, err := l.Drift(c); !errors.Is(err, ErrBroken) {
				t.Fatalf("drift: %v", err)
			}
			if err := c.Install(l, plugins); !errors.Is(err, ErrBroken) || !strings.Contains(err.Error(), "mcpServers.iris") {
				t.Fatalf("install: %v", err)
			}
			check()
			if _, err := os.Stat(manifestPath(l.StateDir)); !errors.Is(err, os.ErrNotExist) || len(plugins.calls) != 0 {
				t.Fatalf("partial install: %v, %v", err, plugins.calls)
			}
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if err := c.Install(l, plugins); err != nil {
				t.Fatal(err)
			}
			seedFile(t, file, mine)
			if err := c.Install(l, plugins); !errors.Is(err, ErrBroken) {
				t.Fatalf("reinstall: %v", err)
			}
			check()
			if err := c.Remove(l, plugins); err != nil {
				t.Fatal(err)
			}
			check()
			if _, err := os.Stat(hookFile(t, c, l)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("hook left after removal: %v", err)
			}
		})
	}
}

func TestCursorRefusesAnUnrecognizedServerBeforeInstallingHooks(t *testing.T) {
	for _, raw := range []string{
		`{"mcpServers":null}`, `{"mcpServers":[]}`, `{"mcpServers":{"iris":null}}`,
		`{"mcpServers":{"iris":{"command":"iris"}}}`,
		`{"mcpServers":{"iris":{"command":"iris","args":["mcp","--client","copilot"]}}}`,
		`{"mcpServers":{"iris":{"command":"iris","args":["mcp","--client","cursor","--custom"]}}}`,
		`{"mcpServers":{"iris":{"command":"iris","args":["mcp","--client","cursor"],"url":"https://example.invalid"}}}`,
	} {
		l := testLayout(t)
		c := cursorClient{}
		files, _ := c.Files(l)
		seedFile(t, files[1], raw)
		if err := c.Install(l, nil); !errors.Is(err, ErrBroken) {
			t.Fatalf("accepted %q: %v", raw, err)
		}
		if string(mustRead(t, files[1])) != raw {
			t.Fatalf("overwrote %s", raw)
		}
		if _, err := os.Stat(files[0]); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("partial hooks: %v", err)
		}
	}
}

// Simulate a settings save while Iris looks up its executable. The install
// has already read the MCP file once and must recheck the file it edits.
func TestMCPNameTakenAfterPreflight(t *testing.T) {
	for _, name := range []string{Copilot, Antigravity} {
		t.Run(name, func(t *testing.T) {
			l := testLayout(t)
			c, _ := ByName(name)
			files, _ := c.Files(l)
			const mine = `{"mcpServers":{"iris":{"command":"theirs"}}}`
			lookup := l.LookPath
			saved := false
			l.LookPath = func(bin string) (string, error) {
				if bin == "iris" && !saved {
					seedFile(t, files[1], mine)
					saved = true
				}
				return lookup(bin)
			}
			if err := c.Install(l, nil); !errors.Is(err, ErrBroken) {
				t.Fatalf("late collision: %v", err)
			}
			if got := string(mustRead(t, files[1])); got != mine {
				t.Fatalf("replaced settings: %q", got)
			}
			if _, err := os.Stat(files[2]); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("install continued: %v", err)
			}
		})
	}
}
