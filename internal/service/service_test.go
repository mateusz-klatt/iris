package service

import (
	"encoding/xml"
	"slices"
	"strings"
	"testing"
)

func TestUnitText(t *testing.T) {
	argv := []string{"/opt/iris", "serve", "--listen", "127.0.0.1:7878", "--token-file", "/home/a/token"}
	rawUnit, err := SystemdUnit(argv)
	if err != nil {
		t.Fatal(err)
	}
	unit := string(rawUnit)
	if !strings.Contains(unit, Marker) || !strings.Contains(unit, "ExecStart=/opt/iris serve --listen 127.0.0.1:7878 --token-file /home/a/token") {
		t.Fatal(unit)
	}
	plist := string(LaunchdPlist(argv, "/logs/a&b.log"))
	if !strings.Contains(plist, "<string>/logs/a&amp;b.log</string>") {
		t.Fatal(plist)
	}
	if !strings.Contains(plist, Marker) || !strings.Contains(plist, "<string>/opt/iris</string>") || !strings.Contains(plist, "<string>serve</string>") {
		t.Fatal(plist)
	}
}

func TestSystemdQuotesSpaces(t *testing.T) {
	rawUnit, err := SystemdUnit([]string{"/opt/my iris", "serve", "--db", `/srv/a \b.db`})
	if err != nil {
		t.Fatal(err)
	}
	unit := string(rawUnit)
	if !strings.Contains(unit, `ExecStart="/opt/my iris" serve --db "/srv/a \\b.db"`) {
		t.Fatal(unit)
	}
}

func TestSystemdUnitQuotingTable(t *testing.T) {
	cases := []struct {
		name, folder, wantProgram, wantArg string
	}{
		{"ampersand", "R&D", `/opt/R&D/iris`, `/opt/R&D/hub.db`},
		{"parens", "a(b)", `/opt/a(b)/iris`, `/opt/a(b)/hub.db`},
		{"semicolon", "a;b", `/opt/a;b/iris`, `/opt/a;b/hub.db`},
		{"comma", "a,b", `/opt/a,b/iris`, `/opt/a,b/hub.db`},
		{"caret", "a^b", `/opt/a^b/iris`, `/opt/a^b/hub.db`},
		{"percent", "100%", `/opt/100%%/iris`, `/opt/100%%/hub.db`},
		// systemd takes $ literally in the program and expands it in the arguments.
		{"dollar", "$HOME", `/opt/$HOME/iris`, `/opt/$$HOME/hub.db`},
		{"typographic apostrophe", "O\u2019Brien", "/opt/O\u2019Brien/iris", "/opt/O\u2019Brien/hub.db"},
		{"plain", "plain", `/opt/plain/iris`, `/opt/plain/hub.db`},
		{"space", "my dir", `"/opt/my dir/iris"`, `"/opt/my dir/hub.db"`},
		{"percent and dollar with space", "100% $HOME", `"/opt/100%% $HOME/iris"`, `"/opt/100%% $$HOME/hub.db"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := "/opt/" + tc.folder
			raw, err := SystemdUnit([]string{dir + "/iris", "serve", "--db", dir + "/hub.db"})
			if err != nil {
				t.Fatalf("SystemdUnit(%q): %v", dir, err)
			}
			wantLine := "ExecStart=" + tc.wantProgram + " serve --db " + tc.wantArg + "\n"
			if !strings.Contains(string(raw), wantLine) {
				t.Fatalf("unit:\n%s\nwant line %q", raw, wantLine)
			}
		})
	}
	// An argument may hold what the program path may not.
	for arg, want := range map[string]string{"/srv/O'Brien/hub.db": `"/srv/O'Brien/hub.db"`, `/srv/a"b`: `"/srv/a\"b"`, `/srv/a\b`: `"/srv/a\\b"`} {
		if got, err := systemdQuote(arg); err != nil || got != want {
			t.Fatalf("systemdQuote(%q) = %q, %v, want %q", arg, got, err, want)
		}
		if _, err := SystemdUnit([]string{arg, "serve"}); err == nil || !strings.Contains(err.Error(), "quote or backslash") {
			t.Fatalf("a program systemd can't run was accepted: %q, %v", arg, err)
		}
	}
	empty, err := systemdQuote("")
	if err != nil || empty != `""` {
		t.Fatalf("systemdQuote(\"\") = %q, %v", empty, err)
	}
}

func TestSystemdUnitRefusesControlCharacters(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"newline in binary", []string{"/opt/a\nb/iris", "serve"}},
		{"carriage return", []string{"/opt/iris", "serve", "--db", "/tmp/a\rb.db"}},
		{"nul byte", []string{"/opt/a\x00b/iris", "serve"}},
		{"tab", []string{"/opt/a\tb/iris", "serve"}},
		{"del", []string{"/opt/a\x7fb/iris", "serve"}},
		{"c1 next line", []string{"/opt/a\u0085b/iris", "serve"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := SystemdUnit(tc.argv); err == nil {
				t.Fatalf("accepted control character in %q", tc.argv)
			}
		})
	}
}

func TestLaunchdPlistQuotingTable(t *testing.T) {
	folders := []string{
		"R&D",
		"a(b)",
		"a;b",
		"a,b",
		"a^b",
		"100%",
		"$HOME",
		"O'Brien",
		"O\u2019Brien",
		"plain",
		"my dir",
	}
	for _, folder := range folders {
		t.Run(folder, func(t *testing.T) {
			bin := "/Users/" + folder + "/iris"
			logPath := "/Users/" + folder + "/hub.log"
			argv := []string{bin, "serve", "--db", "/Users/" + folder + "/hub.db"}
			raw := LaunchdPlist(argv, logPath)
			gotArgs, gotOut, gotErr := parseLaunchdPlist(t, raw)
			if !slices.Equal(gotArgs, argv) {
				t.Fatalf("ProgramArguments = %q, want %q", gotArgs, argv)
			}
			if gotOut != logPath || gotErr != logPath {
				t.Fatalf("logs = (%q, %q), want %q", gotOut, gotErr, logPath)
			}
		})
	}
}

func parseLaunchdPlist(t *testing.T, data []byte) (argv []string, outPath, errPath string) {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(string(data)))
	var currentKey string
	inArray := false
	for {
		tok, err := dec.Token()
		if err != nil {
			if err.Error() == "EOF" {
				return argv, outPath, errPath
			}
			t.Fatalf("xml parse failed: %v\n%s", err, data)
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "key":
				if err := dec.DecodeElement(&currentKey, &el); err != nil {
					t.Fatal(err)
				}
			case "array":
				if currentKey == "ProgramArguments" {
					inArray = true
				}
			case "string":
				var val string
				if err := dec.DecodeElement(&val, &el); err != nil {
					t.Fatal(err)
				}
				switch {
				case inArray:
					argv = append(argv, val)
				case currentKey == "StandardOutPath":
					outPath = val
				case currentKey == "StandardErrorPath":
					errPath = val
				}
			}
		case xml.EndElement:
			if el.Name.Local == "array" {
				inArray = false
			}
		}
	}
}
