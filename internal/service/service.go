// Package service installs the per-user Iris hub process.
// Tests pass a Runner so nothing here talks to the real service manager
// unless Host is used.
package service

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"unicode"
)

const Marker = "iris-managed"

// Status is the installed hub service.
type Status struct {
	Installed bool
	Active    bool
	Detail    string
}

// Manager installs, removes and reports the user service.
type Manager interface {
	Install(ctx context.Context) error
	Uninstall(ctx context.Context) error
	Status(ctx context.Context) (Status, error)
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
}

// Runner executes a host command and returns its combined output.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// ExecRunner is the real process runner.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if text == "" {
			return "", err
		}
		return text, fmt.Errorf("%w: %s", err, text)
	}
	return text, nil
}

// SystemdUnit is the user unit. argv is the iris serve command.
func SystemdUnit(argv []string) ([]byte, error) {
	var execStart strings.Builder
	for i, arg := range argv {
		if i > 0 {
			execStart.WriteByte(' ')
		}
		quote := systemdQuote
		if i == 0 {
			quote = systemdProgram
		}
		quoted, err := quote(arg)
		if err != nil {
			return nil, err
		}
		execStart.WriteString(quoted)
	}
	return []byte(fmt.Sprintf(`# %s
[Unit]
Description=Iris hub
After=default.target

[Service]
Type=simple
ExecStart=%s
Restart=on-failure
RestartSec=2

[Install]
WantedBy=default.target
`, Marker, execStart.String())), nil
}

// systemdProgram writes the first word of ExecStart. systemd expands only % there: it takes $
// literally, so $$ would name another file. It refuses quotes and backslashes however they are
// written, and then the unit can't start.
func systemdProgram(s string) (string, error) {
	if strings.ContainsAny(s, "\"'\\") {
		return "", fmt.Errorf("systemd can't run a program with a quote or backslash in its path: %q", s)
	}
	return systemdWord(s)
}

// systemdQuote writes a later word, where systemd also expands $ inside quotes.
func systemdQuote(s string) (string, error) {
	return systemdWord(strings.ReplaceAll(s, "$", "$$"))
}

func systemdWord(s string) (string, error) {
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("a systemd unit can't hold a control character: %q", s)
	}
	escaped := strings.ReplaceAll(s, "%", "%%")
	if escaped == "" || strings.ContainsAny(escaped, " \"'\\") {
		return strconv.Quote(escaped), nil
	}
	return escaped, nil
}

// LaunchdPlist is the user LaunchAgent. launchd sends both output streams to logPath, because
// without a path it discards them and a hub that fails to start leaves only its exit code.
func LaunchdPlist(argv []string, logPath string) []byte {
	var args strings.Builder
	for _, arg := range argv {
		fmt.Fprintf(&args, "    <string>%s</string>\n", xmlEscape(arg))
	}
	return []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- %s -->
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>iris</string>
  <key>ProgramArguments</key>
  <array>
%s  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
</dict>
</plist>
`, Marker, args.String(), xmlEscape(logPath), xmlEscape(logPath)))
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}
