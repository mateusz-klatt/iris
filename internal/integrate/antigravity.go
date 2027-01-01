package integrate

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

func init() { register(antigravityClient{}) }

type antigravityClient struct{}

func (antigravityClient) Name() string  { return Antigravity }
func (antigravityClient) Human() string { return "" }

// Files uses the documented user-level locations. The measured plugin layout
// is project-scoped, which Iris does not write by default. Global hooks and
// MCP are the user paths in the precedence and config lists.
func (c antigravityClient) Files(l Layout) ([]string, error) {
	gemini, err := l.underHome(".gemini")
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(gemini, "config")
	settings := filepath.Join(gemini, "antigravity-cli", "settings.json")
	return []string{filepath.Join(dir, "hooks.json"), filepath.Join(dir, "mcp_config.json"), settings}, nil
}

// AgySettings is agy's user settings file, the only one it reads allow rules from.
func AgySettings(l Layout) (string, error) {
	files, err := antigravityClient{}.Files(l)
	if err != nil {
		return "", err
	}
	return files[2], nil
}

// AgyAllowRule lets a headless agy call the Iris tools. Without it agy 1.5.3 denies every Iris
// call in print mode ("a tool required the "mcp" permission that headless mode cannot prompt for,
// so it was auto-denied") and stops. agy reads the rule only from the user's
// antigravity-cli/settings.json, not from a workspace file (measured). The rule covers the Iris
// server alone, and Iris tools act only on the hub, never on local files or a shell.
const AgyAllowRule = "mcp(iris/*)"

func (c antigravityClient) Install(l Layout, _ Plugins) error {
	configDir, _ := l.IrisConfigDir()
	pinnedDir, err := l.pinnedConfigDir()
	inDefault := err == nil && sameConfigDir(l.goos(), configDir, pinnedDir)
	if !inDefault {
		return c.installFiles(l, false)
	}
	// Read the marker once, so that mcp_config.json and the marker always name the same mode.
	marker := filepath.Join(configDir, antigravityWakeFile)
	raw, _, err := readExisting(marker)
	if err != nil {
		return err
	}
	next, markerErr := defaultAntigravityWake(raw, func() (supported, known bool) {
		_, supported, known = AntigravityMCPWakeSupport(l)
		return supported, known
	})
	if err := c.installFiles(l, wakeTextMCP(next)); err != nil {
		return err
	}
	if markerErr != nil {
		return markerErr
	}
	return l.update(Antigravity, marker, func([]byte) ([]byte, error) { return next, nil })
}

func (c antigravityClient) installFiles(l Layout, mcpWake bool) error {
	files, err := c.Files(l)
	if err != nil {
		return err
	}
	if _, err := l.readMCPFile(files[1], Antigravity); err != nil {
		return err
	}
	iris := l.Iris()
	if err := l.update(Antigravity, files[0], func(existing []byte) ([]byte, error) {
		return writeObject(existing, func(doc map[string]any) error {
			group := map[string]any{}
			group["SessionStart"] = []any{agyCommand(l, iris, "SessionStart", false)}
			group["PreToolUse"] = []any{agyMatched(l, iris, "PreToolUse")}
			group["PostToolUse"] = []any{agyMatched(l, iris, "PostToolUse")}
			group["PreInvocation"] = []any{agyCommand(l, iris, "PreInvocation", false)}
			group["PostInvocation"] = []any{agyCommand(l, iris, "PostInvocation", false)}
			group["Stop"] = []any{agyCommand(l, iris, "Stop", false)}
			doc["iris"] = group
			return nil
		})
	}); err != nil {
		return err
	}
	if err := l.update(Antigravity, files[1], func(existing []byte) ([]byte, error) {
		return writeMCP(existing, Antigravity, iris, func(doc map[string]any) {
			server := mcpServers(doc, iris, Antigravity)
			if mcpWake {
				server["args"] = []any{"mcp", "--client", Antigravity, "--mcp-wake"}
				server["timeoutSeconds"] = -1
				server["tools"] = map[string]any{
					antigravityWaitTool: map[string]any{
						"eager":      true,
						"background": "always",
					},
				}
			}
		})
	}); err != nil {
		return err
	}
	return l.update(Antigravity, files[2], func(existing []byte) ([]byte, error) {
		// A rule the user already has stays theirs: the file is returned untouched, whatever its
		// formatting, so it never enters the manifest and remove never strips it.
		if doc, err := readObject(existing); err == nil && hasAllowRule(doc, AgyAllowRule) {
			return existing, nil
		}
		return writeObject(existing, func(doc map[string]any) error {
			return AddAllowRule(doc, AgyAllowRule)
		})
	})
}

// AddAllowRule puts rule into agy's permissions.allow once, keeping every other setting.
func AddAllowRule(doc map[string]any, rule string) error {
	perms, ok := doc["permissions"].(map[string]any)
	if !ok {
		if doc["permissions"] != nil {
			return fmt.Errorf("%w: permissions is not an object", ErrBroken)
		}
		perms = map[string]any{}
		doc["permissions"] = perms
	}
	allow, ok := perms["allow"].([]any)
	if !ok && perms["allow"] != nil {
		return fmt.Errorf("%w: permissions.allow is not a list", ErrBroken)
	}
	for _, r := range allow {
		if r == rule {
			return nil
		}
	}
	perms["allow"] = append(allow, rule)
	return nil
}

func hasAllowRule(doc map[string]any, rule string) bool {
	perms, _ := doc["permissions"].(map[string]any)
	allow, _ := perms["allow"].([]any)
	return slices.Contains(allow, any(rule))
}

// RemoveAllowRule takes rule out of agy's permissions.allow, and the containers it leaves empty.
func RemoveAllowRule(doc map[string]any, rule string) bool {
	perms, _ := doc["permissions"].(map[string]any)
	allow, _ := perms["allow"].([]any)
	kept := make([]any, 0, len(allow))
	for _, r := range allow {
		if r != rule {
			kept = append(kept, r)
		}
	}
	if len(kept) == len(allow) {
		return false
	}
	if len(kept) > 0 {
		perms["allow"] = kept
	} else {
		delete(perms, "allow")
	}
	if len(perms) == 0 {
		delete(doc, "permissions")
	}
	return true
}

func agyCommand(l Layout, iris, event string, matched bool) map[string]any {
	_ = matched
	return map[string]any{
		"type":    "command",
		"command": Guard(l.goos(), Antigravity, iris, event),
		"timeout": eventTimeout(Antigravity, event),
	}
}

func agyMatched(l Layout, iris, event string) map[string]any {
	return map[string]any{
		"matcher": ".*",
		"hooks":   []any{agyCommand(l, iris, event, true)},
	}
}

// antigravityWakeFile is the local wake marker beside hub.token:
// "default" (no explicit choice, detached helper active), "default-mcp" (no explicit choice,
// background MCP waiting tool active), "on" (explicit --wake, detached helper active), "off"
// (explicit --no-wake, wake disabled), or "mcp" (explicit --mcp-wake, background MCP waiting tool).
// A missing file is unconfigured (false).
const (
	antigravityWakeFile = "antigravity-wake"
	antigravityWaitTool = "wait_for_attention"
)

// defaultAntigravityWake returns the marker of a plain install. An explicit choice stays. Without
// one, agy's version decides between the waiting tool and the detached helper. When the version is
// unknown, a default that is already recorded stays, so that one failed probe changes nothing, and a
// first install gets the helper, which works with every agy.
func defaultAntigravityWake(existing []byte, probe func() (supported, known bool)) ([]byte, error) {
	recorded := strings.TrimSpace(string(existing))
	switch recorded {
	case "", "default", "default-mcp":
		supported, known := probe()
		if supported || !known && recorded == "default-mcp" {
			return []byte("default-mcp\n"), nil
		}
		return []byte("default\n"), nil
	case "on", "off", "mcp":
		return existing, nil
	default:
		return nil, fmt.Errorf("%w: unrecognized antigravity wake marker", ErrBroken)
	}
}

func sameConfigDir(goos, a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if goos == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func writePinnedWakeOff(pinnedDir string) error {
	path := filepath.Join(pinnedDir, antigravityWakeFile)
	if err := refuseSpecial(path); err != nil {
		return err
	}
	return atomicWrite(path, []byte("off\n"))
}

func wakeMarkerEnabled(raw []byte) bool {
	switch strings.TrimSpace(string(raw)) {
	case "on", "default":
		return true
	default:
		return false
	}
}

func wakeMarkerOn(dir string) bool {
	raw, absent, err := readExisting(filepath.Join(dir, antigravityWakeFile))
	return err == nil && !absent && wakeMarkerEnabled(raw)
}

func wakeMarkerMCP(dir string) bool {
	raw, absent, err := readExisting(filepath.Join(dir, antigravityWakeFile))
	return err == nil && !absent && wakeTextMCP(raw)
}

func wakeTextMCP(raw []byte) bool {
	switch strings.TrimSpace(string(raw)) {
	case "mcp", "default-mcp":
		return true
	default:
		return false
	}
}

// AntigravityMCPWake reports whether the marker in the OS account's default Iris directory selects
// the background waiting tool, by default or by choice.
func AntigravityMCPWake(l Layout) bool {
	dir, err := l.pinnedConfigDir()
	return err == nil && wakeMarkerMCP(dir)
}

// AntigravityConfigDirs returns the unique Iris configuration directories whose recorded
// Antigravity wake helpers must be stopped on --no-wake or --remove: the environment's
// IrisConfigDir (when resolvable) and the OS account's pinned default directory.
func AntigravityConfigDirs(l Layout) ([]string, error) {
	pinnedDir, pinnedErr := l.pinnedConfigDir()
	configDir, cfgErr := l.IrisConfigDir()
	var dirs []string
	if cfgErr == nil {
		dirs = append(dirs, configDir)
	}
	if pinnedErr == nil && (cfgErr != nil || !sameConfigDir(l.goos(), configDir, pinnedDir)) {
		dirs = append(dirs, pinnedDir)
	}
	return dirs, errors.Join(cfgErr, pinnedErr)
}

// InstallAntigravityWake installs Antigravity and writes an explicit wake preference ("on" or
// "off") beside hub.token. Enabling wake requires IrisConfigDir to match the OS account's pinned
// default directory so hooks, integrate and the detached helper agree on one location; disabling
// wake always also writes off in the pinned directory. Plain Install writes "default" or
// "default-mcp" when no explicit choice is recorded in the pinned directory, and settings.json
// never receives a command(...) rule.
func InstallAntigravityWake(l Layout, enabled bool) error {
	pinnedDir, pinnedErr := l.pinnedConfigDir()
	configDir, cfgErr := l.IrisConfigDir()
	if enabled {
		if cfgErr != nil {
			return cfgErr
		}
		if pinnedErr != nil {
			return pinnedErr
		}
		if !sameConfigDir(l.goos(), configDir, pinnedDir) {
			return fmt.Errorf("antigravity wake requires the default Iris configuration directory %s; current environment resolves %s", pinnedDir, configDir)
		}
		if err := (antigravityClient{}).installFiles(l, false); err != nil {
			return err
		}
		return l.update(Antigravity, filepath.Join(configDir, antigravityWakeFile), func([]byte) ([]byte, error) {
			return []byte("on\n"), nil
		})
	}
	var pinnedCleanupErr error
	if pinnedErr != nil {
		pinnedCleanupErr = pinnedErr
	} else if cfgErr != nil || !sameConfigDir(l.goos(), configDir, pinnedDir) {
		pinnedCleanupErr = writePinnedWakeOff(pinnedDir)
	}
	if cfgErr != nil {
		return errors.Join(cfgErr, pinnedCleanupErr)
	}
	if err := (antigravityClient{}).installFiles(l, false); err != nil {
		return errors.Join(err, pinnedCleanupErr)
	}
	err := l.update(Antigravity, filepath.Join(configDir, antigravityWakeFile), func([]byte) ([]byte, error) {
		return []byte("off\n"), nil
	})
	return errors.Join(err, pinnedCleanupErr)
}

// InstallAntigravityMCPWake installs Antigravity in the background MCP waiting-tool mode by explicit
// choice ("mcp") instead of the detached wake helper, configuring mcp_config.json with --mcp-wake,
// timeoutSeconds: -1 and background: "always" for wait_for_attention. Enabling it requires
// IrisConfigDir to match the OS account's pinned default directory.
func InstallAntigravityMCPWake(l Layout) error {
	pinnedDir, err := l.pinnedConfigDir()
	if err != nil {
		return err
	}
	configDir, err := l.IrisConfigDir()
	if err != nil {
		return err
	}
	if !sameConfigDir(l.goos(), configDir, pinnedDir) {
		return fmt.Errorf("antigravity wake requires the default Iris configuration directory %s; current environment resolves %s", pinnedDir, configDir)
	}
	if err := (antigravityClient{}).installFiles(l, true); err != nil {
		return err
	}
	return l.update(Antigravity, filepath.Join(configDir, antigravityWakeFile), func([]byte) ([]byte, error) {
		return []byte("mcp\n"), nil
	})
}

// AntigravityWakePreference returns the text of the wake marker in configDir, the directory of the
// token that the hooks use: "on", "default", "default-mcp", "mcp" or "off", "" when there is no marker, or any other text
// the marker holds. inDefaultDir is false, and the marker is not read, when configDir is not the OS
// account's default Iris directory: there the hooks never ask for the helper, whatever a marker says.
func AntigravityWakePreference(l Layout, configDir string) (preference string, inDefaultDir bool, err error) {
	pinnedDir, err := l.pinnedConfigDir()
	if err != nil {
		return "", false, err
	}
	if !sameConfigDir(l.goos(), configDir, pinnedDir) {
		return "", false, nil
	}
	raw, _, err := readExisting(filepath.Join(configDir, antigravityWakeFile))
	return strings.TrimSpace(string(raw)), true, err
}

// AntigravityWake reports whether Antigravity's local wake marker enables the detached helper
// ("on" or "default"). A missing marker, "off" and the waiting-tool modes report false.
func AntigravityWake(l Layout) (bool, error) {
	configDir, err := l.IrisConfigDir()
	if err != nil {
		return false, err
	}
	raw, absent, err := readExisting(filepath.Join(configDir, antigravityWakeFile))
	if err != nil {
		return false, err
	}
	if absent {
		return false, nil
	}
	return wakeMarkerEnabled(raw), nil
}

func (c antigravityClient) Remove(l Layout, _ Plugins) error {
	err := l.unwire(Antigravity, l.stripClient(Antigravity))
	configDir, cfgErr := l.IrisConfigDir()
	pinnedDir, pinnedErr := l.pinnedConfigDir()
	if pinnedErr != nil {
		return errors.Join(err, pinnedErr)
	}
	if cfgErr != nil || !sameConfigDir(l.goos(), configDir, pinnedDir) || wakeMarkerOn(pinnedDir) || wakeMarkerMCP(pinnedDir) {
		err = errors.Join(err, writePinnedWakeOff(pinnedDir))
	}
	return err
}

func (c antigravityClient) Canary(l Layout) (Invocation, error) {
	files, err := c.Files(l)
	if err != nil {
		return Invocation{}, err
	}
	doc, err := readJSON(files[0])
	if err != nil {
		return Invocation{}, err
	}
	root, _ := doc.(map[string]any)
	group, _ := root["iris"].(map[string]any)
	arr, _ := group["PreToolUse"].([]any)
	if len(arr) == 0 {
		return Invocation{}, ErrNotConfigured
	}
	item, _ := arr[0].(map[string]any)
	hooks, _ := item["hooks"].([]any)
	if len(hooks) == 0 {
		return Invocation{}, ErrNotConfigured
	}
	hook, _ := hooks[0].(map[string]any)
	shell, _ := hook["command"].(string)
	if !strings.Contains(shell, "--event PreToolUse") {
		return Invocation{}, ErrNotConfigured
	}
	return Invocation{Shell: shell, Kind: clientShell(l.goos(), Antigravity)}, nil
}
