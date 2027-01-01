// Package integrate writes user-level client configuration for Iris.
// It never writes project files and never grants trust.
package integrate

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"

	"github.com/pelletier/go-toml/v2"
)

const (
	Claude      = "claude"
	Codex       = "codex"
	Copilot     = "copilot"
	Cursor      = "cursor"
	Antigravity = "antigravity"
	Grok        = "grok"
	Kimi        = "kimi"
)

// Names is the stable client order.
var Names = []string{Claude, Codex, Copilot, Cursor, Antigravity, Grok, Kimi}

// ErrBroken means an existing file cannot be edited safely.
var ErrBroken = errors.New("refusing to overwrite a broken file")

// ErrNotConfigured means Iris has not written this client's files.
var ErrNotConfigured = errors.New("configuration is absent")

// Plugins installs the Claude plugin. Tests supply a fake.
type Plugins interface {
	MarketplaceAdd(dir string) error
	Install(id string) error
	Uninstall(id string) error
	MarketplaceRemove(name string) error
}

// Client is one agent integration.
type Client interface {
	Name() string
	Files(Layout) ([]string, error)
	Install(Layout, Plugins) error
	Remove(Layout, Plugins) error
	Canary(Layout) (Invocation, error)
	Human() string
}

// Layout is the home, state directory and command lookup for one run.
// A nil Getenv or LookPath uses the process environment. Tests set both
// so a run cannot touch the real home.
type Layout struct {
	Home            string
	StateDir        string
	Getenv          func(string) string
	LookPath        func(string) (string, error)
	CommandVersion  func(ctx context.Context, bin string, limit time.Duration) (string, error)
	PinnedConfigDir func() (string, error)
	GOOS            string
	// drift, when set, makes update record what it would change instead of writing.
	drift *[]string
}

// ShellKind identifies the shell used by the client for its command text.
type ShellKind string

const (
	ShellSh         ShellKind = "sh"
	ShellCmd        ShellKind = "cmd"
	ShellPowerShell ShellKind = "powershell"
)

// Invocation is the hook command read back from a client file. Argv executes
// directly; Shell is interpreted by Kind without re-quoting the command text.
type Invocation struct {
	Argv  []string
	Shell string
	Kind  ShellKind
}

func clientShell(goos, client string) ShellKind {
	if goos != "windows" {
		return ShellSh
	}
	if client == Copilot || client == Cursor {
		return ShellPowerShell
	}
	return ShellCmd
}

var registry []Client

func register(c Client) { registry = append(registry, c) }

// All returns clients in Names order.
func All() []Client {
	by := map[string]Client{}
	for _, c := range registry {
		by[c.Name()] = c
	}
	out := make([]Client, 0, len(Names))
	for _, name := range Names {
		if c, ok := by[name]; ok {
			out = append(out, c)
		}
	}
	return out
}

// ByName accepts the canonical name and the aliases the hook already accepts.
func ByName(name string) (Client, bool) {
	want := Canonical(name)
	for _, c := range All() {
		if c.Name() == want {
			return c, true
		}
	}
	return nil, false
}

// Canonical maps aliases onto the seven client names.
func Canonical(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude", "claude-code":
		return Claude
	case "codex":
		return Codex
	case "copilot":
		return Copilot
	case "cursor", "cursor-agent":
		return Cursor
	case "antigravity", "agy":
		return Antigravity
	case "grok":
		return Grok
	case "kimi", "kimi-code":
		return Kimi
	default:
		return ""
	}
}

// Binaries is the executable tried for each client, first match wins.
var Binaries = map[string][]string{
	Claude:      {"claude"},
	Codex:       {"codex"},
	Copilot:     {"copilot"},
	Cursor:      {"cursor-agent", "agent"},
	Antigravity: {"agy"},
	Grok:        {"grok"},
	Kimi:        {"kimi"},
}

// grokOwnAgent reports Grok's own agent launcher, .grok/bin/agent, which unified Grok Build
// installs beside grok. Cursor's probe also tries the bare name agent, and finding Grok's launcher
// there says nothing about Cursor: on a host without the Cursor CLI that launcher belongs to the
// grok row. A cursor-agent or agent elsewhere that runs Grok is still reported as Cursor replaced.
// A backslash separates folders only on Windows; elsewhere it is part of a name. Names compare
// exactly, as Grok installs them: case sensitivity belongs to each volume, not to the OS, so
// folding case could hide a genuine launcher on a case-sensitive one.
func grokOwnAgent(goos, client, bin, p string) bool {
	if client != Cursor || bin != "agent" {
		return false
	}
	if goos == "windows" {
		p = strings.ReplaceAll(p, "\\", "/")
	}
	dir, file := path.Split(path.Clean(p))
	dir = path.Clean(dir)
	if goos == "windows" {
		// Windows finds agent through PATHEXT, so the launcher is agent.exe or another extension.
		file = strings.TrimSuffix(file, path.Ext(file))
	}
	return path.Base(path.Dir(dir)) == ".grok" && path.Base(dir) == "bin" && file == "agent"
}

// lookBin finds bin for client. When the first match is Grok's own agent launcher, the rest of
// PATH is searched for another agent, as a genuine Cursor launcher may sit later on PATH.
func lookBin(goos, client, bin string, look func(string) (string, error), getenv func(string) string) (string, error) {
	p, err := look(bin)
	if err != nil || p == "" || !grokOwnAgent(goos, client, bin, p) {
		return p, err
	}
	for _, dir := range filepath.SplitList(getenv("PATH")) {
		// A relative PATH entry names a folder under whatever the current directory is, which
		// exec.LookPath refuses for a bare name too.
		if !filepath.IsAbs(dir) {
			continue
		}
		if q, err := look(filepath.Join(dir, bin)); err == nil && q != "" && !grokOwnAgent(goos, client, bin, q) {
			return q, nil
		}
	}
	return "", errors.New("only Grok's own agent launcher")
}

// Detect returns clients whose binary LookPath can see.
func Detect(look func(string) (string, error)) []string {
	if look == nil {
		look = exec.LookPath
	}
	var found []string
	for _, name := range Names {
		for _, bin := range Binaries[name] {
			if p, err := lookBin(runtime.GOOS, name, bin, look, os.Getenv); err == nil && p != "" {
				found = append(found, name)
				break
			}
		}
	}
	return found
}

// Binary resolves one client executable.
func (l Layout) Binary(client string) (string, error) {
	look := l.LookPath
	if look == nil {
		look = exec.LookPath
	}
	var last error
	for _, bin := range Binaries[client] {
		p, err := lookBin(l.goos(), client, bin, look, l.getenv)
		if err == nil && p != "" {
			return p, nil
		}
		last = err
	}
	if last == nil {
		last = errors.New("not found")
	}
	return "", last
}

func (l Layout) getenv(key string) string {
	if l.Getenv != nil {
		return l.Getenv(key)
	}
	return os.Getenv(key)
}

// GetenvOr reads one variable. An empty string means unset.
func (l Layout) GetenvOr(key string) string { return l.getenv(key) }

// OS is the target operating system, defaulting to the process.
func (l Layout) OS() string { return l.goos() }

// HomeDir is the home directory used for user-level files.
func (l Layout) HomeDir() (string, error) { return l.home() }

func (l Layout) goos() string {
	if l.GOOS != "" {
		return l.GOOS
	}
	return runtime.GOOS
}

func (l Layout) home() (string, error) {
	if l.Home != "" {
		return l.Home, nil
	}
	if h := l.getenv("HOME"); h != "" {
		return h, nil
	}
	if h := l.getenv("USERPROFILE"); h != "" {
		return h, nil
	}
	return os.UserHomeDir()
}

func (l Layout) state() (string, error) {
	if l.StateDir != "" {
		return l.StateDir, nil
	}
	if v := l.getenv("IRIS_STATE_DIR"); v != "" {
		return v, nil
	}
	if v := l.getenv("XDG_STATE_HOME"); v != "" && l.goos() != "windows" {
		return filepath.Join(v, "iris"), nil
	}
	home, err := l.home()
	if err != nil {
		return "", err
	}
	if l.goos() == "windows" {
		if v := l.getenv("LOCALAPPDATA"); v != "" {
			return filepath.Join(v, "iris"), nil
		}
		return filepath.Join(home, "AppData", "Local", "iris"), nil
	}
	return filepath.Join(home, ".local", "state", "iris"), nil
}

func (l Layout) underHome(elem ...string) (string, error) {
	home, err := l.home()
	if err != nil {
		return "", err
	}
	return filepath.Join(append([]string{home}, elem...)...), nil
}

func (l Layout) envDir(key, fallback string) (string, error) {
	if v := l.getenv(key); v != "" {
		return v, nil
	}
	return l.underHome(fallback)
}

// IrisConfigDir resolves the Iris configuration directory beside hub.token.
func (l Layout) IrisConfigDir() (string, error) {
	if v := strings.TrimSpace(l.getenv("IRIS_TOKEN_FILE")); v != "" {
		return filepath.Dir(v), nil
	}
	switch l.goos() {
	case "windows":
		if v := l.getenv("APPDATA"); v != "" {
			return filepath.Join(v, "iris"), nil
		}
		return l.underHome("AppData", "Roaming", "iris")
	case "darwin":
		return l.underHome("Library", "Application Support", "iris")
	default:
		if v := l.getenv("XDG_CONFIG_HOME"); v != "" {
			return filepath.Join(v, "iris"), nil
		}
		return l.underHome(".config", "iris")
	}
}

func (l Layout) pinnedConfigDir() (string, error) {
	if l.PinnedConfigDir != nil {
		return l.PinnedConfigDir()
	}
	return config.PinnedDir()
}

// A saved command can come from an older install or a different platform.
func irisCommand(command, current string) bool {
	name := strings.ToLower(path.Base(strings.ReplaceAll(command, `\`, "/")))
	return command != "" && (command == current || name == "iris" || name == "iris.exe")
}

// Iris is the stable path from LookPath. Symlinks are not resolved, so a
// versioned target behind a PATH entry is not what clients are told to run.
func (l Layout) Iris() string {
	look := l.LookPath
	if look == nil {
		look = exec.LookPath
	}
	p, err := look("iris")
	if err != nil || strings.TrimSpace(p) == "" {
		if l.goos() == "windows" {
			return "iris.exe"
		}
		return "iris"
	}
	return p
}

func hookShell(iris, client, event string) string {
	return shellQuote(iris) + " hook --client " + client + " --event " + event
}

// hookCmd is the Windows command line. cmd.exe does not treat single quotes as quotes.
func hookCmd(iris, client, event string) string {
	// Codex asks the user to review a hook again when its command changes, so a path that cmd.exe
	// reads correctly without quotes stays as it is.
	if strings.ContainsAny(iris, " \t\"=&^(),;") {
		iris = cmdQuote(iris)
	}
	return iris + " hook --client " + client + " --event " + event
}

// cmdQuote keeps s one word for cmd.exe. cmd.exe expands %VAR% inside quotes too when VAR is
// defined, and no quoting on a cmd /c line can stop that.
func cmdQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n\"'\\$`!;|&<>(){}[]*?#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// PowerShell treats ASCII and typographic single quotes (U+2018..U+201B) as single-quoted
// string delimiters and escapes each by doubling it.
var powerShellSingleQuotes = strings.NewReplacer(
	"'", "''",
	"\u2018", "\u2018\u2018",
	"\u2019", "\u2019\u2019",
	"\u201a", "\u201a\u201a",
	"\u201b", "\u201b\u201b",
)

// PowerShellQuote wraps s in a PowerShell single-quoted string so nothing inside it expands
// or ends the literal.
func PowerShellQuote(s string) string {
	return "'" + powerShellSingleQuotes.Replace(s) + "'"
}

type manifest struct {
	Files map[string]manifestFile `json:"files"`
}

type manifestFile struct {
	Client  string `json:"client"`
	Created bool   `json:"created"`
	Backup  string `json:"backup,omitempty"`
	// Dirs are the directories the write had to create, deepest first. Remove takes them out
	// again when they are empty. A directory that existed before, even empty, is never listed.
	Dirs []string `json:"dirs,omitempty"`
}

func manifestPath(stateDir string) string {
	return filepath.Join(stateDir, "integrate", "manifest.json")
}

func loadManifest(stateDir string) (manifest, error) {
	data, err := os.ReadFile(manifestPath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return manifest{Files: map[string]manifestFile{}}, nil
	}
	if err != nil {
		return manifest{}, err
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return manifest{}, fmt.Errorf("iris integrate manifest is unreadable: %w", err)
	}
	if m.Files == nil {
		m.Files = map[string]manifestFile{}
	}
	return m, nil
}

func saveManifest(stateDir string, m manifest) error {
	// A manifest is strings and booleans, which always encode.
	raw, _ := marshalJSON(m)
	return atomicWrite(manifestPath(stateDir), raw)
}

// update validates, backs up the original once, then writes next.
// render must refuse a broken existing file by returning ErrBroken.
func (l Layout) update(client, path string, render func(existing []byte) ([]byte, error)) error {
	existing, absent, err := readExisting(path)
	if err != nil {
		return err
	}
	next, err := render(existing)
	if err != nil {
		return err
	}
	if !absent && string(existing) == string(next) {
		return nil
	}
	if l.drift != nil {
		if absent || !sameContent(existing, next) {
			*l.drift = append(*l.drift, path)
		}
		return nil
	}
	if err := l.remember(client, path, existing, absent); err != nil {
		return err
	}
	return atomicWrite(path, next)
}

func (l Layout) remember(client, path string, existing []byte, absent bool) error {
	dir, err := l.state()
	if err != nil {
		return err
	}
	m, err := loadManifest(dir)
	if err != nil {
		return err
	}
	if _, ok := m.Files[path]; ok {
		return nil
	}
	rec := manifestFile{Client: client, Created: absent}
	if absent {
		rec.Dirs = missingDirs(filepath.Dir(path))
	} else {
		name := base64.RawURLEncoding.EncodeToString([]byte(path))
		rel := filepath.Join("integrate", "backup", name)
		if err := atomicWrite(filepath.Join(dir, rel), existing); err != nil {
			return err
		}
		rec.Backup = rel
	}
	m.Files[path] = rec
	return saveManifest(dir, m)
}

// missingDirs lists dir and each parent that does not exist yet, deepest first.
func missingDirs(dir string) []string {
	var out []string
	for ; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if _, err := os.Lstat(dir); err == nil {
			break
		}
		out = append(out, dir)
	}
	return out
}

func refuseSpecial(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrBroken, path)
	}
	return nil
}

func atomicWrite(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil && info.Mode().Perm() != 0 {
		mode = info.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".iris-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	err = errors.Join(err, tmp.Chmod(mode), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

func marshalJSON(v any) ([]byte, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func readObject(existing []byte) (map[string]any, error) {
	if len(bytesTrim(existing)) == 0 {
		return map[string]any{}, nil
	}
	var doc map[string]any
	if err := decodeJSON(existing, &doc); err != nil || doc == nil {
		return nil, ErrBroken
	}
	return doc, nil
}

// decodeJSON keeps numbers as written, because a value Iris does not own must
// come back unchanged and float64 cannot hold every integer.
func decodeJSON(data []byte, v any) error {
	if !json.Valid(data) {
		return ErrBroken
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return ErrBroken
	}
	return nil
}

func bytesTrim(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func timeoutFor(event string) int {
	switch strings.ToLower(event) {
	case "sessionend", "session_end", "session-end":
		return 1
	default:
		return 3
	}
}

// sessionEndCapped reports clients whose session-end budget is under 3s.
func sessionEndCapped(client, event string) bool {
	if timeoutFor(event) != 1 {
		return false
	}
	switch client {
	case Claude, Codex, Grok:
		return true
	default:
		return false
	}
}

func eventTimeout(client, event string) int {
	if sessionEndCapped(client, event) {
		return 1
	}
	if client == Antigravity {
		return antigravityTimeout
	}
	return 3
}

// antigravityTimeout is Antigravity's hook timeout in seconds. On Antigravity a timed-out hook is
// killed and the tool call fails, so the timeout denies every tool, MCP tools included (measured
// on 1.5.3). No guard can turn that into an allow. The timeout is therefore set well above
// Iris's own 1.5 s deadline, so a slow hook gives up and allows before Antigravity kills it.
// Measured: with 10, a hook that took 5 s was waited for, and one that slept 15 s was killed.
const antigravityTimeout = 10

// Drift lists the files whose content differs from what Install would write for c, without
// writing anything: no file, no manifest and no plugin command. An empty list means the
// configuration is complete as Iris installs it. It says nothing about whether the client
// loads that configuration, or whether a hook it runs reaches Iris.
func (l Layout) Drift(c Client) ([]string, error) {
	var paths []string
	l.drift = &paths
	if err := c.Install(l, dryPlugins{}); err != nil {
		return nil, err
	}
	return paths, nil
}

// dryPlugins stands in for the plugin CLI during Drift, which must change nothing. Install
// only adds; the removing calls are left to the nil Plugins, so one would panic, not run.
type dryPlugins struct{ Plugins }

func (dryPlugins) MarketplaceAdd(string) error { return nil }
func (dryPlugins) Install(string) error        { return nil }

// sameContent compares two renderings of a file. JSON and TOML are compared by value, so a
// client that rewrites its own file with other spacing, key order, array layout or without
// comments, as Grok does with Iris's markers in its config.toml, has not drifted.
func sameContent(existing, next []byte) bool {
	var a, b any
	if json.Unmarshal(existing, &a) == nil && json.Unmarshal(next, &b) == nil {
		return reflect.DeepEqual(a, b)
	}
	var x, y map[string]any
	if toml.Unmarshal(existing, &x) == nil && toml.Unmarshal(next, &y) == nil {
		return reflect.DeepEqual(x, y)
	}
	return false
}
