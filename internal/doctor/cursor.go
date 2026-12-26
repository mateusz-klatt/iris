package doctor

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

func unifiedGrokVersion(line string) bool {
	return integrate.UnifiedGrokVersion(line)
}

func cursorReplacementDetail(binary, version string) string {
	return "Cursor CLI replaced by Grok Build (unified): " + binary + " reports " + hubclient.Sanitize(version)
}

func cursorLiveRefusal(detail, goos string) string {
	if goos == "windows" {
		return detail + "; not run as Cursor. No automatic fallback to a versioned Cursor installation"
	}
	return detail + "; not run as Cursor. Versioned Cursor binaries may remain under ~/.local/share/cursor-agent/versions/ (no automatic fallback)"
}

// cursorConfigMax is the most doctor will read from the user's cli-config.json.
// A larger file is left unread and the run does not start: the defaults cursor
// would write into an empty scratch config drop the user's restrictions.
const cursorConfigMax = 1 << 20

// cursorApprovalMax is the most doctor will read from one approval file.
const cursorApprovalMax = 64 << 10

var (
	errNotRegular = errors.New("not a regular file")
	errTooLarge   = errors.New("file exceeds the read limit")
)

// cursorUserConfigPath is the cli-config.json cursor-agent would read before
// doctor points CURSOR_CONFIG_DIR at the scratch directory. Tests replace it.
var cursorUserConfigPath = defaultCursorUserConfigPath

// openDirRoot opens a directory for a rooted read or write. Tests replace it.
var openDirRoot = os.OpenRoot

// openRegular opens one file inside a root. Tests replace it.
var openRegular = func(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, cursorReadFlags, 0)
}

// statOpenFile checks the opened file. Tests replace it to report a stat failure.
var statOpenFile = (*os.File).Stat

// cursorDataDir is where this run's MCP approval is stored. cursor-agent
// writes it under CURSOR_DATA_DIR, which doctor sets to this directory inside
// the scratch repository.
const cursorDataDir = ".cursor-data"

// cursorOwnerOnly applies the token directory's owner-only DACL on Windows
// before anything is created inside it, so a new file inherits that DACL.
// Mode 0700 does not mean owner-only there. On Unix this is a no-op and the
// mode bits are the protection. Tests replace it.
var cursorOwnerOnly = config.OwnerOnly

// cursorMkdir creates one directory inside the root. Tests replace it to
// refuse a name the filesystem would otherwise accept.
var cursorMkdir = func(root *os.Root, name string) error {
	return root.Mkdir(name, 0o700)
}

// cursorIrisPath is the iris binary the scratch MCP server runs. Its project
// entry supplies the scratch hub environment because Cursor filters the
// parent environment of stdio servers. Tests replace it.
var cursorIrisPath = os.Executable

// cursorWriteBody writes one exclusive file. Tests replace it to fail a write
// after the file has been created.
var cursorWriteBody = func(f *os.File, body []byte) error {
	_, err := f.Write(body)
	return err
}

// cursorLiveFiles writes the permission file and a project MCP server that
// points to the scratch hub. Cursor still loads global servers and plugins.
// A unique project name lets the prompt distinguish the scratch server from
// the user's global iris entry and any Iris Cursor plugin. The env object
// supplies IRIS_HUB_URL and IRIS_TOKEN_FILE to the scratch server. The server
// requires a separate mcp enable command. Existing paths are left untouched.
//
// The allow list contains only the scratch server's whoami tool. Cursor
// replaces global permission arrays with the project's arrays, so copy the
// user's deny list to preserve their denials.
func cursorLiveFiles(repo, serverName, command, hubURL, tokenFile string, deny []string) error {
	return writeCursorTree(repo, []string{".cursor", cursorDataDir}, []cursorScratchFile{
		{name: filepath.Join(".cursor", "cli.json"), body: cursorPermissionBody(serverName, deny)},
		{name: filepath.Join(".cursor", "mcp.json"), body: cursorMCPBody(serverName, command, hubURL, tokenFile)},
	})
}

// cursorPermissionBody is the project permission file. Strings always encode.
func cursorPermissionBody(serverName string, deny []string) []byte {
	if deny == nil {
		deny = []string{}
	}
	doc := struct {
		Permissions struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}{}
	doc.Permissions.Allow = []string{"Mcp(" + serverName + ":whoami)"}
	doc.Permissions.Deny = deny
	body, _ := json.Marshal(doc)
	return append(body, '\n')
}

type cursorScratchFile struct {
	name string
	body []byte
}

type cursorServer struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

func cursorLiveServer(command, hubURL, tokenFile string) cursorServer {
	return cursorServer{
		Command: command,
		Args:    []string{"mcp", "--client", "cursor"},
		Env:     map[string]string{"IRIS_HUB_URL": hubURL, "IRIS_TOKEN_FILE": tokenFile},
	}
}

// cursorMCPBody is the project server. Strings and slices of strings always
// encode, so the marshal error is not a branch.
func cursorMCPBody(serverName, command, hubURL, tokenFile string) []byte {
	doc := struct {
		MCPServers map[string]cursorServer `json:"mcpServers"`
	}{MCPServers: map[string]cursorServer{serverName: cursorLiveServer(command, hubURL, tokenFile)}}
	body, _ := json.Marshal(doc)
	return append(body, '\n')
}

// writeCursorTree creates each directory with os.Root, so a symlink cannot
// redirect the write out of the scratch repository, then creates each file
// with O_EXCL. A separate existence check and a truncating write would let a
// file appear in between and be emptied. An existing file is not opened.
func writeCursorTree(repo string, dirs []string, files []cursorScratchFile) error {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return cursorWriteErr(filepath.Join(repo, ".cursor", "cli.json"), err)
	}
	defer func() { _ = root.Close() }()
	for _, name := range dirs {
		if err := ensureRealDir(root, repo, name); err != nil {
			return err
		}
	}
	for _, file := range files {
		if _, err := root.Lstat(file.name); err == nil {
			return cursorExistsErr(filepath.Join(repo, file.name))
		}
	}
	for _, name := range dirs {
		if err := cursorOwnerOnly(filepath.Join(repo, name)); err != nil {
			return cursorWriteErr(filepath.Join(repo, name), err)
		}
	}
	var created []string
	for _, file := range files {
		if err := writeExclusive(root, file.name, file.body); err != nil {
			for _, name := range created {
				_ = root.Remove(name)
			}
			return cursorWriteErr(filepath.Join(repo, file.name), err)
		}
		created = append(created, file.name)
	}
	return nil
}

// ensureRealDir creates name inside the root. A symlink is refused, including
// one whose target stays inside the root: os.Root follows those, and the
// scratch repository must not gain a directory by following a link.
func ensureRealDir(root *os.Root, repo, name string) error {
	info, err := root.Lstat(name)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New(filepath.Join(repo, name) + " is a symlink, so cursor-agent was not run and the link was left alone")
	}
	if err == nil && !info.IsDir() {
		target := filepath.Join(repo, name)
		if name == ".cursor" {
			target = filepath.Join(repo, ".cursor", "cli.json")
		}
		return cursorWriteErr(target, errors.New(name+" is not a directory"))
	}
	if err != nil {
		if mkErr := cursorMkdir(root, name); mkErr != nil {
			target := filepath.Join(repo, ".cursor", "cli.json")
			if name != ".cursor" {
				target = filepath.Join(repo, name)
			}
			return cursorWriteErr(target, mkErr)
		}
	}
	return nil
}

func writeExclusive(root *os.Root, name string, body []byte) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = cursorWriteBody(f, body)
	_ = f.Close()
	if err != nil {
		_ = root.Remove(name)
		return err
	}
	return nil
}

func cursorExistsErr(path string) error {
	return errors.New(path + " already exists, so cursor-agent was not run and the file was left alone")
}

func cursorWriteErr(path string, err error) error {
	return errors.New("could not write " + path + ", so cursor-agent was not run: " + err.Error())
}

// defaultCursorUserConfigPath is where cursor-agent 2026.11.22 reads
// cli-config.json before CURSOR_CONFIG_DIR is pointed at the scratch
// directory: that variable, else $XDG_CONFIG_HOME/cursor, else ~/.cursor.
func defaultCursorUserConfigPath() (string, error) {
	if dir := os.Getenv("CURSOR_CONFIG_DIR"); strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "cli-config.json"), nil
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); strings.TrimSpace(xdg) != "" {
		return filepath.Join(xdg, "cursor", "cli-config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cursor", "cli-config.json"), nil
}

// cursorLimits is what a scratch run keeps from the user's cli-config.json.
// auth, model, approvalMode and every other key are not copied. approvalMode
// is left unset so cursor's default is allowlist; doctor does not copy
// unrestricted or auto-review. A sandbox or network value this cursor-agent
// does not accept stops the run. A partial file that cursor replaced with
// its defaults would drop the setting.
type cursorLimits struct {
	found    bool
	deny     []string
	sandbox  json.RawMessage
	useHTTP1 *bool
}

func loadCursorLimits() (cursorLimits, error) {
	path, err := cursorUserConfigPath()
	if err != nil {
		return cursorLimits{}, errors.New("could not find Cursor's cli-config.json, so cursor-agent was not run: " + err.Error())
	}
	root, err := openDirRoot(filepath.Dir(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cursorLimits{}, nil
		}
		return cursorLimits{}, errors.New("could not read " + path + ", so cursor-agent was not run: " + err.Error())
	}
	defer func() { _ = root.Close() }()
	body, err := readRootRegular(root, filepath.Base(path), cursorConfigMax)
	if errors.Is(err, os.ErrNotExist) {
		return cursorLimits{}, nil
	}
	if err != nil {
		if errors.Is(err, errNotRegular) {
			return cursorLimits{}, errors.New(path + " is not a regular file, so cursor-agent was not run and it was left unread")
		}
		if errors.Is(err, errTooLarge) {
			return cursorLimits{}, errors.New(path + " exceeds 1 MiB, so cursor-agent was not run and it was left unread")
		}
		return cursorLimits{}, errors.New("could not read " + path + ", so cursor-agent was not run: " + err.Error())
	}
	return parseCursorLimits(body)
}

func parseCursorLimits(body []byte) (cursorLimits, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return cursorLimits{}, errors.New("cli-config.json is not a JSON object, so cursor-agent was not run")
	}
	limits := cursorLimits{found: true, deny: []string{}}
	if p, ok := raw["permissions"]; ok {
		deny, err := parseCursorDeny(p)
		if err != nil {
			return cursorLimits{}, err
		}
		limits.deny = deny
	}
	if s, ok := raw["sandbox"]; ok {
		canon, err := parseCursorSandbox(s)
		if err != nil {
			return cursorLimits{}, err
		}
		limits.sandbox = canon
	}
	if n, ok := raw["network"]; ok {
		flag, err := parseCursorNetwork(n)
		if err != nil {
			return cursorLimits{}, err
		}
		limits.useHTTP1 = flag
	}
	return limits, nil
}

func parseCursorDeny(raw json.RawMessage) ([]string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("permissions is not an object, so cursor-agent was not run")
	}
	for key := range fields {
		if key != "allow" && key != "deny" {
			return nil, errors.New("permissions setting " + key + " cannot be preserved, so cursor-agent was not run")
		}
	}
	deny, ok := fields["deny"]
	if !ok {
		return []string{}, nil
	}
	list, err := decodeStringList(deny)
	if err != nil {
		return nil, errors.New("permissions.deny cannot be preserved, so cursor-agent was not run")
	}
	return list, nil
}

func parseCursorSandbox(raw json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("sandbox is not an object, so cursor-agent was not run")
	}
	known := map[string]bool{"mode": true, "networkAccess": true, "networkAllowlist": true, "readBoundary": true}
	for key := range fields {
		if !known[key] {
			return nil, errors.New("sandbox setting " + key + " cannot be preserved, so cursor-agent was not run")
		}
	}
	if m, ok := fields["mode"]; ok {
		var mode string
		if json.Unmarshal(m, &mode) != nil || (mode != "enabled" && mode != "disabled") {
			return nil, errors.New("sandbox mode cannot be preserved, so cursor-agent was not run")
		}
	}
	if m, ok := fields["networkAccess"]; ok {
		var access string
		if json.Unmarshal(m, &access) != nil || !cursorNetworkAccess(access) {
			return nil, errors.New("sandbox network access cannot be preserved, so cursor-agent was not run")
		}
	}
	if m, ok := fields["networkAllowlist"]; ok {
		if _, err := decodeStringList(m); err != nil {
			return nil, errors.New("sandbox network allowlist cannot be preserved, so cursor-agent was not run")
		}
	}
	if m, ok := fields["readBoundary"]; ok {
		var boundary string
		if json.Unmarshal(m, &boundary) != nil || (boundary != "system" && boundary != "workspace") {
			return nil, errors.New("sandbox read boundary cannot be preserved, so cursor-agent was not run")
		}
	}
	body, _ := json.Marshal(fields)
	return body, nil
}

// cursorNetworkAccess reports the values cursor-agent 2026.11.22 accepts.
// allowlist and enabled are the older names it rewrites while loading.
func cursorNetworkAccess(v string) bool {
	switch v {
	case "user_config_only", "user_config_with_defaults", "allow_all", "allowlist", "enabled":
		return true
	default:
		return false
	}
}

func parseCursorNetwork(raw json.RawMessage) (*bool, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("network is not an object, so cursor-agent was not run")
	}
	for key := range fields {
		if key != "useHttp1ForAgent" {
			return nil, errors.New("network setting " + key + " cannot be preserved, so cursor-agent was not run")
		}
	}
	m, ok := fields["useHttp1ForAgent"]
	if !ok {
		return nil, nil
	}
	var flag *bool
	if json.Unmarshal(m, &flag) != nil || flag == nil {
		return nil, errors.New("network.useHttp1ForAgent cannot be preserved, so cursor-agent was not run")
	}
	return flag, nil
}

func decodeStringList(raw json.RawMessage) ([]string, error) {
	var list []*string
	if err := json.Unmarshal(raw, &list); err != nil || list == nil {
		return nil, errors.New("not a string array")
	}
	// Unmarshalling into []string would silently turn a null element into
	// an empty string. Cursor's schema requires every element to be a string.
	result := make([]string, len(list))
	for i, entry := range list {
		if entry == nil {
			return nil, errors.New("null string")
		}
		result[i] = *entry
	}
	return result, nil
}

// writeCursorScratchConfig copies the preserved settings into the scratch
// config directory. cursor-agent 2026.11.22's project schema is only
// permissions; a sandbox key there is rejected and the process exits
// (measured). An empty scratch directory makes it write defaults: sandbox
// disabled, HTTP/2, and an empty deny. The file is created with os.Root and
// O_EXCL. When the user has no cli-config.json, the empty scratch config
// directory lets Cursor use its own defaults.
func writeCursorScratchConfig(scratch string, limits cursorLimits) error {
	configDir := filepath.Join(scratch, cursorConfigDirName)
	root, err := os.OpenRoot(scratch)
	if err != nil {
		return cursorWriteErr(configDir, err)
	}
	defer func() { _ = root.Close() }()
	if err := cursorMkdir(root, cursorConfigDirName); err != nil {
		return cursorWriteErr(configDir, err)
	}
	if err := cursorOwnerOnly(configDir); err != nil {
		return cursorWriteErr(configDir, err)
	}
	if !limits.found {
		return nil
	}
	name := filepath.Join(cursorConfigDirName, "cli-config.json")
	if err := writeExclusive(root, name, scratchConfigBody(limits)); err != nil {
		return cursorWriteErr(filepath.Join(scratch, name), err)
	}
	return nil
}

// scratchConfigBody is a cli-config.json that cursor-agent 2026.11.22 accepts
// without rewriting. version, editor.vimMode and permissions are required by
// its schema. The scratch global allow list is empty. The project file
// replaces both permission arrays and allows only the scratch server's whoami.
func scratchConfigBody(limits cursorLimits) []byte {
	doc := struct {
		Version int `json:"version"`
		Editor  struct {
			VimMode bool `json:"vimMode"`
		} `json:"editor"`
		Permissions struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
		Sandbox json.RawMessage `json:"sandbox,omitempty"`
		Network *struct {
			UseHTTP1 bool `json:"useHttp1ForAgent"`
		} `json:"network,omitempty"`
	}{}
	doc.Version = 1
	doc.Permissions.Allow = []string{}
	doc.Permissions.Deny = limits.deny
	doc.Sandbox = limits.sandbox
	if limits.useHTTP1 != nil {
		doc.Network = &struct {
			UseHTTP1 bool `json:"useHttp1ForAgent"`
		}{UseHTTP1: *limits.useHTTP1}
	}
	body, _ := json.Marshal(doc)
	return append(body, '\n')
}

// readRootRegular reads one regular file inside root, at most limit bytes.
// A symlink, directory or other node is left unread. Check the opened file
// for replacement between Lstat and OpenFile. On Unix the open is nonblocking
// so a FIFO swap cannot stall before that check. An extra byte detects growth
// past the limit.
func readRootRegular(root *os.Root, name string, limit int64) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errNotRegular
	}
	f, err := openRegular(root, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	actual, err := statOpenFile(f)
	if err != nil {
		return nil, err
	}
	if !actual.Mode().IsRegular() || !os.SameFile(info, actual) {
		return nil, errNotRegular
	}
	buf, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > limit {
		return nil, errTooLarge
	}
	return buf, nil
}
