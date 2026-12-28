package integrate

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

func TestWindowsCmdQuotingTable(t *testing.T) {
	cases := []struct {
		name, folder string
		quoted       bool
	}{
		{"ampersand", "R&D", true},
		{"parens", "a(b)", true},
		{"semicolon", "a;b", true},
		{"comma", "a,b", true},
		{"caret", "a^b", true},
		{"equals", "a=b", true},
		{"space", "my dir", true},
		// These work without quotes, and a changed command would need a new review in Codex.
		{"percent", "100%", false},
		{"dollar", "$HOME", false},
		{"apostrophe", "O'Brien", false},
		{"typographic apostrophe", "O\u2019Brien", false},
		{"short name", "RUNNER~1", false},
		{"plain", "plain", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := `C:\Users\` + tc.folder + `\iris.exe`
			wantQuoted := `"` + bin + `"`
			wantHook := bin
			if tc.quoted {
				wantHook = wantQuoted
			}
			wantCodex := wantHook + " hook --client codex --event SessionStart"
			if got := hookCmd(bin, Codex, "SessionStart"); got != wantCodex {
				t.Fatalf("hookCmd(codex) = %q, want %q", got, wantCodex)
			}
			wantKimi := wantHook + " hook --client kimi --event SessionStart"
			if got := hookCmd(bin, Kimi, "SessionStart"); got != wantKimi {
				t.Fatalf("hookCmd(kimi) = %q, want %q", got, wantKimi)
			}
			wantGuard := "if exist " + wantQuoted + " (" + wantQuoted + ` hook --client antigravity --event PreToolUse || echo {"decision":"allow"}) else (where iris >NUL 2>&1 && iris hook --client antigravity --event PreToolUse || echo {"decision":"allow"})`
			if got := Guard("windows", Antigravity, bin, "PreToolUse"); got != wantGuard {
				t.Fatalf("Guard(antigravity) = %q, want %q", got, wantGuard)
			}

			l := windowsPathLayout(t, bin)

			// Codex writes hooks.json and Canary reads commandWindows back through JSON.
			codex, _ := ByName(Codex)
			if err := codex.Install(l, nil); err != nil {
				t.Fatalf("codex install: %v", err)
			}
			in, err := codex.Canary(l)
			if err != nil {
				t.Fatalf("codex canary: %v", err)
			}
			if in.Kind != ShellCmd || in.Shell != wantCodex {
				t.Fatalf("codex canary = %+v, want %q", in, wantCodex)
			}

			// Kimi writes config.toml; verify both go-toml/v2 and Kimi's Canary parser.
			kimi, _ := ByName(Kimi)
			if err := kimi.Install(l, nil); err != nil {
				t.Fatalf("kimi install: %v", err)
			}
			kfiles, err := kimi.Files(l)
			if err != nil {
				t.Fatal(err)
			}
			var parsed struct {
				Hooks []struct {
					Event   string `toml:"event"`
					Command string `toml:"command"`
				} `toml:"hooks"`
			}
			if err := toml.Unmarshal(mustRead(t, kfiles[0]), &parsed); err != nil {
				t.Fatalf("kimi toml parse: %v", err)
			}
			if len(parsed.Hooks) == 0 || parsed.Hooks[0].Command != wantKimi {
				t.Fatalf("kimi parsed hooks = %+v, want %q", parsed.Hooks, wantKimi)
			}
			kin, err := kimi.Canary(l)
			if err != nil {
				t.Fatalf("kimi canary: %v", err)
			}
			if kin.Kind != ShellCmd || kin.Shell != wantKimi {
				t.Fatalf("kimi canary = %+v, want %q", kin, wantKimi)
			}
		})
	}
}

func TestPowerShellQuotingTable(t *testing.T) {
	cases := []struct {
		name, folder, wantInner string
	}{
		{"ampersand", "R&D", "R&D"},
		{"parens", "a(b)", "a(b)"},
		{"semicolon", "a;b", "a;b"},
		{"comma", "a,b", "a,b"},
		{"caret", "a^b", "a^b"},
		{"percent", "100%", "100%"},
		{"dollar", "$HOME", "$HOME"},
		{"apostrophe", "O'Brien", "O''Brien"},
		{"left single quote", "O\u2018Brien", "O\u2018\u2018Brien"},
		{"right single quote", "O\u2019Brien", "O\u2019\u2019Brien"},
		{"low-9 single quote", "O\u201aBrien", "O\u201a\u201aBrien"},
		{"high-reversed-9 single quote", "O\u201bBrien", "O\u201b\u201bBrien"},
		{"plain", "plain", "plain"},
		{"space", "my dir", "my dir"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := `C:\Users\` + tc.folder + `\iris.exe`
			wantQuoted := `'C:\Users\` + tc.wantInner + `\iris.exe'`
			if got := PowerShellQuote(bin); got != wantQuoted {
				t.Fatalf("PowerShellQuote(%q) = %q, want %q", bin, got, wantQuoted)
			}
			wantCursor := "& " + wantQuoted + " hook --client cursor --event sessionStart"
			if got := cursorCommand("windows", bin, "sessionStart"); got != wantCursor {
				t.Fatalf("cursorCommand = %q, want %q", got, wantCursor)
			}
			wantCopilotPrefix := "$i = " + wantQuoted + "; if (-not (Test-Path -LiteralPath $i -PathType Leaf))"
			gotCopilot := Guard("windows", Copilot, bin, "preToolUse")
			if !strings.HasPrefix(gotCopilot, wantCopilotPrefix) {
				t.Fatalf("Guard(copilot) = %q, want prefix %q", gotCopilot, wantCopilotPrefix)
			}

			l := windowsPathLayout(t, bin)

			cursor, _ := ByName(Cursor)
			if err := cursor.Install(l, nil); err != nil {
				t.Fatalf("cursor install: %v", err)
			}
			in, err := cursor.Canary(l)
			if err != nil {
				t.Fatalf("cursor canary: %v", err)
			}
			if in.Kind != ShellPowerShell || in.Shell != wantCursor {
				t.Fatalf("cursor canary = %+v, want %q", in, wantCursor)
			}

			copilot, _ := ByName(Copilot)
			if err := copilot.Install(l, nil); err != nil {
				t.Fatalf("copilot install: %v", err)
			}
			cin, err := copilot.Canary(l)
			if err != nil {
				t.Fatalf("copilot canary: %v", err)
			}
			if cin.Kind != ShellPowerShell || cin.Shell != gotCopilot {
				t.Fatalf("copilot canary = %+v, want %q", cin, gotCopilot)
			}
		})
	}
}

func TestShellQuotingTable(t *testing.T) {
	cases := []struct {
		name, folder, wantQuoted string
	}{
		{"ampersand", "R&D", `'/opt/R&D/iris'`},
		{"parens", "a(b)", `'/opt/a(b)/iris'`},
		{"semicolon", "a;b", `'/opt/a;b/iris'`},
		{"comma", "a,b", `/opt/a,b/iris`},
		{"caret", "a^b", `/opt/a^b/iris`},
		{"percent", "100%", `/opt/100%/iris`},
		{"dollar", "$HOME", `'/opt/$HOME/iris'`},
		{"apostrophe", "O'Brien", `'/opt/O'\''Brien/iris'`},
		{"typographic apostrophe", "O\u2019Brien", "/opt/O\u2019Brien/iris"},
		{"plain", "plain", `/opt/plain/iris`},
		{"space", "my dir", `'/opt/my dir/iris'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := "/opt/" + tc.folder + "/iris"
			if got := shellQuote(bin); got != tc.wantQuoted {
				t.Fatalf("shellQuote(%q) = %q, want %q", bin, got, tc.wantQuoted)
			}
			wantHook := tc.wantQuoted + " hook --client codex --event SessionStart"
			if got := hookShell(bin, Codex, "SessionStart"); got != wantHook {
				t.Fatalf("hookShell = %q, want %q", got, wantHook)
			}

			// Direct-exec clients (Claude, Grok) keep the raw path in argv[0] via JSON.
			l := testLayout(t)
			l.LookPath = func(name string) (string, error) {
				if name == "iris" {
					return bin, nil
				}
				return "", errors.New("not found")
			}
			for _, name := range []string{Claude, Grok} {
				c, _ := ByName(name)
				if err := c.Install(l, &fakePlugins{}); err != nil {
					t.Fatalf("%s install: %v", name, err)
				}
				in, err := c.Canary(l)
				if err != nil {
					t.Fatalf("%s canary: %v", name, err)
				}
				if len(in.Argv) == 0 || in.Argv[0] != bin {
					t.Fatalf("%s canary argv = %v, want argv[0] %q", name, in.Argv, bin)
				}
			}
			// Claude's monitor command is shell-quoted inside monitors.json.
			claude, _ := ByName(Claude)
			cfiles, err := claude.Files(l)
			if err != nil {
				t.Fatal(err)
			}
			var monitors []struct {
				Name    string `json:"name"`
				Command string `json:"command"`
			}
			if err := json.Unmarshal(mustRead(t, cfiles[4]), &monitors); err != nil {
				t.Fatalf("claude monitors json: %v", err)
			}
			wantMon := tc.wantQuoted + " watch --client claude"
			if len(monitors) != 1 || monitors[0].Command != wantMon {
				t.Fatalf("claude monitors = %+v, want %q", monitors, wantMon)
			}
		})
	}
}

func TestOldSpellingCompatibilityOnWindows(t *testing.T) {
	t.Run("codex", func(t *testing.T) {
		bin := `C:\Users\R&D\iris.exe`
		l := windowsPathLayout(t, bin)
		c, _ := ByName(Codex)
		if err := c.Install(l, nil); err != nil {
			t.Fatal(err)
		}
		files, _ := c.Files(l)
		events := []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop", "SessionEnd"}

		writeOld := func() {
			hooks := map[string]any{}
			for _, ev := range events {
				entry := map[string]any{
					"type":           "command",
					"command":        hookShell(bin, Codex, ev),
					"commandWindows": bin + " hook --client codex --event " + ev,
					"timeout":        eventTimeout(Codex, ev),
				}
				if ev == "Stop" {
					hooks[ev] = []any{
						map[string]any{"hooks": []any{entry}},
						map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "user-stop"}}},
					}
					continue
				}
				hooks[ev] = []any{map[string]any{"hooks": []any{entry}}}
			}
			raw, _ := marshalJSON(map[string]any{"hooks": hooks})
			if err := os.WriteFile(files[0], raw, 0o644); err != nil {
				t.Fatal(err)
			}
		}

		writeOld()
		// Canary recognises the old unquoted spelling.
		in, err := c.Canary(l)
		if err != nil || in.Kind != ShellCmd || in.Shell != bin+" hook --client codex --event SessionStart" {
			t.Fatalf("canary on old spelling = %+v, %v", in, err)
		}
		// Drift flags hooks.json for update without modifying it.
		drift, err := l.Drift(c)
		if err != nil || len(drift) != 1 || drift[0] != files[0] {
			t.Fatalf("drift on old spelling = %v, %v", drift, err)
		}
		// Re-install upgrades in place without adding a second hook and keeps user's hook.
		if err := c.Install(l, nil); err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(mustRead(t, files[0]), &doc); err != nil {
			t.Fatal(err)
		}
		hmap := doc["hooks"].(map[string]any)
		for _, ev := range events {
			groups := hmap[ev].([]any)
			wantGroups := 1
			if ev == "Stop" {
				wantGroups = 2
			}
			if len(groups) != wantGroups {
				t.Fatalf("%s: got %d groups, want %d", ev, len(groups), wantGroups)
			}
			h := groups[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
			wantCmd := `"` + bin + `" hook --client codex --event ` + ev
			if h["commandWindows"] != wantCmd {
				t.Fatalf("%s: commandWindows = %q, want %q", ev, h["commandWindows"], wantCmd)
			}
		}
		if after, err := l.Drift(c); err != nil || len(after) != 0 {
			t.Fatalf("drift after upgrade = %v, %v", after, err)
		}

		// Remove directly on an old-spelling file drops Iris's hooks and keeps user's hook.
		writeOld()
		if err := c.Remove(l, nil); err != nil {
			t.Fatal(err)
		}
		after := string(mustRead(t, files[0]))
		if strings.Contains(after, "--client codex") || !strings.Contains(after, "user-stop") {
			t.Fatalf("after remove on old spelling:\n%s", after)
		}
	})

	t.Run("kimi", func(t *testing.T) {
		bin := `C:\Users\R&D\iris.exe`
		l := windowsPathLayout(t, bin)
		c, _ := ByName(Kimi)
		if err := c.Install(l, nil); err != nil {
			t.Fatal(err)
		}
		files, _ := c.Files(l)
		events := []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure", "Stop", "SessionEnd"}

		writeOld := func() {
			var body strings.Builder
			for _, ev := range events {
				oldCmd := bin + " hook --client kimi --event " + ev
				body.WriteString("[[hooks]]\nevent = " + tomlString(ev) + "\ncommand = " + tomlString(oldCmd) + "\ntimeout = 3\n\n")
			}
			content := "model = \"user-keep\"\n\n" + wrapBlock(strings.TrimRight(body.String(), "\n"))
			if err := os.WriteFile(files[0], []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		writeOld()
		in, err := c.Canary(l)
		if err != nil || in.Kind != ShellCmd || in.Shell != bin+" hook --client kimi --event SessionStart" {
			t.Fatalf("canary on old spelling = %+v, %v", in, err)
		}
		drift, err := l.Drift(c)
		if err != nil || len(drift) != 1 || drift[0] != files[0] {
			t.Fatalf("drift on old spelling = %v, %v", drift, err)
		}
		if err := c.Install(l, nil); err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			Model string `toml:"model"`
			Hooks []struct {
				Event   string `toml:"event"`
				Command string `toml:"command"`
			} `toml:"hooks"`
		}
		if err := toml.Unmarshal(mustRead(t, files[0]), &parsed); err != nil {
			t.Fatal(err)
		}
		if parsed.Model != "user-keep" || len(parsed.Hooks) != len(events) {
			t.Fatalf("parsed after upgrade = %+v", parsed)
		}
		for i, ev := range events {
			want := `"` + bin + `" hook --client kimi --event ` + ev
			if parsed.Hooks[i].Command != want {
				t.Fatalf("%s: got %q, want %q", ev, parsed.Hooks[i].Command, want)
			}
		}
		if after, err := l.Drift(c); err != nil || len(after) != 0 {
			t.Fatalf("drift after upgrade = %v, %v", after, err)
		}

		writeOld()
		if err := c.Remove(l, nil); err != nil {
			t.Fatal(err)
		}
		after := string(mustRead(t, files[0]))
		if strings.Contains(after, "--client kimi") || strings.Contains(after, markerStart) || !strings.Contains(after, `model = "user-keep"`) {
			t.Fatalf("after remove on old spelling:\n%s", after)
		}
	})

	t.Run("cursor", func(t *testing.T) {
		bin := `C:\Users\O` + "\u2019" + `Brien\iris.exe`
		l := windowsPathLayout(t, bin)
		c, _ := ByName(Cursor)
		if err := c.Install(l, nil); err != nil {
			t.Fatal(err)
		}
		files, _ := c.Files(l)
		events := []string{"sessionStart", "sessionEnd", "stop", "preToolUse", "postToolUse", "postToolUseFailure", "beforeShellExecution", "afterShellExecution", "afterFileEdit", "beforeMCPExecution"}

		writeOld := func() {
			hooks := map[string]any{}
			for _, ev := range events {
				// Old psQuote left U+2019 undoubled.
				oldCmd := "& '" + bin + "' hook --client cursor --event " + ev
				list := []any{map[string]any{"command": oldCmd, "timeout": eventTimeout(Cursor, ev)}}
				if ev == "preToolUse" {
					list = append(list, map[string]any{"command": "user-cursor-hook"})
				}
				hooks[ev] = list
			}
			raw, _ := marshalJSON(map[string]any{"version": 1, "hooks": hooks})
			if err := os.WriteFile(files[0], raw, 0o644); err != nil {
				t.Fatal(err)
			}
		}

		writeOld()
		in, err := c.Canary(l)
		if err != nil || in.Kind != ShellPowerShell || in.Shell != "& '"+bin+"' hook --client cursor --event sessionStart" {
			t.Fatalf("canary on old spelling = %+v, %v", in, err)
		}
		drift, err := l.Drift(c)
		if err != nil || len(drift) != 1 || drift[0] != files[0] {
			t.Fatalf("drift on old spelling = %v, %v", drift, err)
		}
		if err := c.Install(l, nil); err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(mustRead(t, files[0]), &doc); err != nil {
			t.Fatal(err)
		}
		hmap := doc["hooks"].(map[string]any)
		for _, ev := range events {
			list := hmap[ev].([]any)
			wantLen := 1
			if ev == "preToolUse" {
				wantLen = 2
			}
			if len(list) != wantLen {
				t.Fatalf("%s: got %d hooks, want %d", ev, len(list), wantLen)
			}
			got := list[0].(map[string]any)["command"]
			want := cursorCommand("windows", bin, ev)
			if got != want {
				t.Fatalf("%s: got %q, want %q", ev, got, want)
			}
		}
		if after, err := l.Drift(c); err != nil || len(after) != 0 {
			t.Fatalf("drift after upgrade = %v, %v", after, err)
		}

		writeOld()
		if err := c.Remove(l, nil); err != nil {
			t.Fatal(err)
		}
		after := string(mustRead(t, files[0]))
		if strings.Contains(after, "--client cursor") || !strings.Contains(after, "user-cursor-hook") {
			t.Fatalf("after remove on old spelling:\n%s", after)
		}
	})

	t.Run("copilot", func(t *testing.T) {
		bin := `C:\Users\O` + "\u2019" + `Brien\iris.exe`
		l := windowsPathLayout(t, bin)
		c, _ := ByName(Copilot)
		if err := c.Install(l, nil); err != nil {
			t.Fatal(err)
		}
		files, _ := c.Files(l)
		events := []string{"sessionStart", "userPromptSubmitted", "preToolUse", "postToolUse", "postToolUseFailure", "agentStop", "sessionEnd"}

		oldPS := func(ev string) string {
			// Old psQuote doubled only ASCII ' and left U+2019 undoubled.
			return "$i = '" + bin + "'; if (-not (Test-Path -LiteralPath $i -PathType Leaf)) { $i = (Get-Command iris -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source }; if ($i) { & $i hook --client copilot --event " + ev + "; if ($LASTEXITCODE -ne 0) { Write-Output '{}' } } else { Write-Output '{}' }; exit 0"
		}
		writeOld := func() {
			hooks := map[string]any{}
			for _, ev := range events {
				entry := map[string]any{
					"type":       "command",
					"bash":       Guard("linux", Copilot, bin, ev),
					"powershell": oldPS(ev),
					"timeoutSec": eventTimeout(Copilot, ev),
				}
				list := []any{entry}
				if ev == "preToolUse" {
					list = append(list, map[string]any{"type": "command", "powershell": "user-copilot-hook"})
				}
				hooks[ev] = list
			}
			raw, _ := marshalJSON(map[string]any{"version": 1, "hooks": hooks})
			if err := os.WriteFile(files[0], raw, 0o644); err != nil {
				t.Fatal(err)
			}
		}

		writeOld()
		in, err := c.Canary(l)
		if err != nil || in.Kind != ShellPowerShell || in.Shell != oldPS("preToolUse") {
			t.Fatalf("canary on old spelling = %+v, %v", in, err)
		}
		drift, err := l.Drift(c)
		if err != nil || len(drift) != 1 || drift[0] != files[0] {
			t.Fatalf("drift on old spelling = %v, %v", drift, err)
		}
		if err := c.Install(l, nil); err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(mustRead(t, files[0]), &doc); err != nil {
			t.Fatal(err)
		}
		hmap := doc["hooks"].(map[string]any)
		for _, ev := range events {
			list := hmap[ev].([]any)
			wantLen := 1
			if ev == "preToolUse" {
				wantLen = 2
			}
			if len(list) != wantLen {
				t.Fatalf("%s: got %d hooks, want %d", ev, len(list), wantLen)
			}
			got := list[0].(map[string]any)["powershell"]
			want := Guard("windows", Copilot, bin, ev)
			if got != want {
				t.Fatalf("%s: got %q, want %q", ev, got, want)
			}
		}
		if after, err := l.Drift(c); err != nil || len(after) != 0 {
			t.Fatalf("drift after upgrade = %v, %v", after, err)
		}

		writeOld()
		if err := c.Remove(l, nil); err != nil {
			t.Fatal(err)
		}
		after := string(mustRead(t, files[0]))
		if strings.Contains(after, "--client copilot") || !strings.Contains(after, "user-copilot-hook") {
			t.Fatalf("after remove on old spelling:\n%s", after)
		}
	})
}

func windowsPathLayout(t *testing.T, bin string) Layout {
	t.Helper()
	home := t.TempDir()
	return Layout{
		Home:     home,
		StateDir: filepath.Join(home, "state"),
		Getenv:   func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "iris" {
				return bin, nil
			}
			return "", errors.New("not found")
		},
		PinnedConfigDir: func() (string, error) {
			return filepath.Join(home, "AppData", "Roaming", "iris"), nil
		},
		GOOS: "windows",
	}
}
