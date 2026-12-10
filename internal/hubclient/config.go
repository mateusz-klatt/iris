// Package hubclient is the HTTP client for iris serve.
package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mateusz-klatt/iris/internal/config"
)

const (
	DefaultHubURL          = "http://127.0.0.1:7878"
	maxConfigBytes         = 64 << 10
	configSuccessionBudget = 25 * time.Millisecond
	configCASAttempts      = 3
)

// ErrConfigChanged reports that client.json changed concurrently on every CAS attempt.
var ErrConfigChanged = errors.New("client config changed concurrently")

// ErrInvalidHostID reports a malformed explicit host_id without exposing its value.
var ErrInvalidHostID = errors.New("invalid host_id in client configuration")

// HostIDChangedError carries the current saved ID when an interactive update previews a stale ID.
type HostIDChangedError struct{ Current string }

func (*HostIDChangedError) Error() string {
	return "saved host_id changed while setup was waiting for confirmation"
}

// ErrConnectionChanged reports that the token path or the inherited hub URL that an interactive
// update previewed no longer resolves from client.json.
var ErrConnectionChanged = errors.New("client.json changed while setup was waiting for confirmation")

// ConfigPreview is what an interactive update showed before confirmation. Env must resolve
// client.json to the path being updated. HostID, when set, is the saved ID that was shown, with
// "" meaning none. TokenFile is the effective token path that was shown. InheritedHub, when not
// empty, is a hub URL that came from client.json, the environment or the default rather than
// from the caller, and must still resolve to the same value.
type ConfigPreview struct {
	Env          EnvConfig
	HostID       *string
	TokenFile    string
	InheritedHub string
}

// check resolves the locked snapshot as Load would and compares it with the preview.
func (p ConfigPreview) check(before configSnapshot) error {
	r := p.Env.load(func(string) ([]byte, bool, error) {
		if before.absent {
			return nil, false, os.ErrNotExist
		}
		return before.raw, true, nil
	})
	if r.TokenFile != p.TokenFile || (p.InheritedHub != "" && r.HubURL() != p.InheritedHub) {
		return ErrConnectionChanged
	}
	if p.HostID != nil && *p.HostID != before.hostID {
		return &HostIDChangedError{Current: before.hostID}
	}
	return nil
}

var errConfigUnreadable = errors.New("client config could not be read safely")
var errConfigTooLarge = errors.New("client config exceeds 64 KiB")

type Config interface {
	HubURL() string
	Token() (string, error)
}

// FileConfig is stored in client.json beside the discovery token location.
// Relative token paths are resolved relative to client.json.
type FileConfig struct {
	Hub               string `json:"hub_url"`
	TokenFile         string `json:"token_file"`
	HostID            string `json:"host_id,omitempty"`
	SessionSuccession *bool  `json:"session_succession,omitempty"`
}

type fileStrings struct {
	Hub       string          `json:"hub_url"`
	TokenFile string          `json:"token_file"`
	HostID    json.RawMessage `json:"host_id"`
}

type EnvConfig struct {
	Getenv           func(string) string
	ReadFile         func(string) ([]byte, error)
	DefaultTokenFile string // optional platform/layout override
	FlagHubURL       string // optional --hub-url flag override; beats IRIS_HUB_URL
	FlagTokenFile    string // optional --token-file flag override; beats IRIS_TOKEN_FILE
}

func (e EnvConfig) tokenOverride() string {
	if v := strings.TrimSpace(e.FlagTokenFile); v != "" {
		return v
	}
	return strings.TrimSpace(e.getenv("IRIS_TOKEN_FILE"))
}

func (e EnvConfig) getenv(key string) string {
	if e.Getenv != nil {
		return e.Getenv(key)
	}
	return os.Getenv(key)
}
func (e EnvConfig) readFile(path string) ([]byte, error) {
	if e.ReadFile != nil {
		return e.ReadFile(path)
	}
	return os.ReadFile(path)
}

// readClientConfig reads client.json once. regular reports whether the default reader found a
// bounded regular file that is not a link, as session_succession requires. Custom readers
// supply their own bytes.
//
// Only session_succession depends on the strict read. When it fails for any reason other than
// a missing or oversized file (a link, a Windows reparse point that is not a link, or a file
// replaced between the check and the open), a plain bounded read still resolves hub_url and
// token_file, and session_succession fails off, as deploy.md describes.
func (e EnvConfig) readClientConfig(path string) ([]byte, bool, error) {
	if e.ReadFile != nil {
		raw, err := e.ReadFile(path)
		return raw, true, err
	}
	raw, err := readBoundedRegularConfig(path)
	if err == nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, errConfigTooLarge) {
		return raw, err == nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	raw, err = readConfigBytes(f)
	return raw, false, err
}

func (e EnvConfig) defaultTokenPath() (string, error) {
	if e.DefaultTokenFile != "" {
		return e.DefaultTokenFile, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "iris", "hub.token"), nil
}

// Resolved captures configuration once per process; hooks read one small config file.
type Resolved struct {
	URL, TokenFile, Source, ConfigFile string
	err                                error
	hostID                             string
	hostErr                            error
	succession                         bool
	readFile                           func(string) ([]byte, error)
	configReadFile                     func(string) ([]byte, error)
	explicitToken                      bool
}

func NewConfig() Resolved          { return (EnvConfig{}).Load() }
func (e EnvConfig) Load() Resolved { return e.load(e.readClientConfig) }

// load resolves the profile from the client.json bytes that read returns.
func (e EnvConfig) load(read func(string) ([]byte, bool, error)) Resolved {
	r := Resolved{URL: DefaultHubURL, Source: "default", readFile: e.readFile, configReadFile: e.ReadFile}
	envToken := e.tokenOverride()
	if envToken != "" {
		r.TokenFile = envToken
	} else {
		r.TokenFile, r.err = e.defaultTokenPath()
		if r.err != nil {
			return r
		}
	}
	r.ConfigFile = filepath.Join(filepath.Dir(r.TokenFile), "client.json")
	raw, regular, err := read(r.ConfigFile)
	if err == nil {
		var fs fileStrings
		if len(raw) > maxConfigBytes {
			err = errConfigTooLarge
		} else {
			err = json.Unmarshal(raw, &fs)
		}
		if err != nil {
			r.err = fmt.Errorf("read %s: %w", r.ConfigFile, err)
			return r
		}
		r.hostID, r.hostErr = parseHostID(fs.HostID)
		succession, ok := parseSessionSuccession(raw)
		r.succession = regular && ok && succession != nil && *succession
		if v := strings.TrimSpace(fs.Hub); v != "" {
			r.URL = v
			r.Source = "file (" + r.ConfigFile + ")"
		}
		if v := strings.TrimSpace(fs.TokenFile); v != "" {
			if !filepath.IsAbs(v) {
				v = filepath.Join(filepath.Dir(r.ConfigFile), v)
			}
			r.TokenFile = v
			r.explicitToken = true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		r.err = err
		return r
	}
	if v := strings.TrimSpace(e.FlagHubURL); v != "" {
		r.URL = v
		r.Source = "flag (--hub-url)"
	} else if v := strings.TrimSpace(e.getenv("IRIS_HUB_URL")); v != "" {
		r.URL = v
		r.Source = "environment (IRIS_HUB_URL)"
	}
	if envToken != "" {
		r.TokenFile = envToken
		r.explicitToken = true
	}
	return r
}
func (r Resolved) HubURL() string {
	if r.err != nil {
		return ""
	}
	return r.URL
}
func (r Resolved) TokenPath() (string, error) {
	// A malformed client.json must not hide the credential path. Failure logs
	// are written beside it, and a failing hook still has to leave a trace.
	// HubURL and Token keep the parse error, so the hub itself stays fail-closed.
	if r.TokenFile != "" {
		return r.TokenFile, nil
	}
	return "", r.err
}

// ConfigErr reports the first unreadable or malformed client setting. URL and
// token resolution are independent of host identity, so diagnostics and owner
// operations can still locate the hub when an explicit host ID is invalid.
func (r Resolved) ConfigErr() error {
	if r.err != nil {
		return r.err
	}
	return r.hostErr
}

// EffectiveHost returns the configured logical identity or the existing OS
// hostname. Only an explicit override is validated here so an installation
// with a legacy hostname keeps its identity during compatibility mode.
func (r Resolved) EffectiveHost(hostname func() (string, error)) (string, error) {
	if err := r.ConfigErr(); err != nil {
		return "", err
	}
	if r.hostID != "" {
		return r.hostID, nil
	}
	if hostname == nil {
		hostname = os.Hostname
	}
	return hostname()
}

func parseHostID(raw json.RawMessage) (string, error) {
	if raw == nil {
		return "", nil
	}
	var host string
	if !utf8.Valid(raw) || json.Unmarshal(raw, &host) != nil || !config.ValidHostID(host) || !pairedHostSurrogates(raw) {
		return "", ErrInvalidHostID
	}
	return host, nil
}

// encoding/json accepts an unpaired surrogate and substitutes U+FFFD. After
// successful syntax checking of a string, distinguish that case from an
// intentional U+FFFD so the host selector is never silently rewritten.
func pairedHostSurrogates(raw []byte) bool {
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if raw[i] != 'u' {
			continue
		}
		unit, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		i += 4
		switch {
		case unit >= 0xd800 && unit <= 0xdbff:
			if i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return false
			}
			low, _ := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		case unit >= 0xdc00 && unit <= 0xdfff:
			return false
		}
	}
	return true
}

func (r Resolved) Token() (string, error) {
	if r.err != nil {
		return "", r.err
	}
	raw, err := r.readFile(r.TokenFile)
	if errors.Is(err, os.ErrNotExist) && !r.explicitToken {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}
func (e EnvConfig) HubURL() string { return e.Load().HubURL() }

// BaseTokenPath returns the token path from FlagTokenFile, IRIS_TOKEN_FILE, or the platform
// configuration directory without reading client.json. When fromEnv is true, an explicit
// token override set the path and client.json cannot override it.
func (e EnvConfig) BaseTokenPath() (path string, fromEnv bool, err error) {
	if v := e.tokenOverride(); v != "" {
		return v, true, nil
	}
	path, err = e.defaultTokenPath()
	return path, false, err
}

func (e EnvConfig) TokenPath() (string, error) {
	if path, fromEnv, _ := e.BaseTokenPath(); fromEnv {
		return path, nil
	}
	return e.Load().TokenPath()
}

// BoundedTokenPath resolves the token path without blocking indefinitely on client.json.
// When IRIS_TOKEN_FILE is set, client.json is not read. Otherwise client.json is read
// within budget; if that stalls, the default token path is returned.
func (e EnvConfig) BoundedTokenPath(budget time.Duration, after func(time.Duration) <-chan time.Time) (string, error) {
	fallback, fromEnv, err := e.BaseTokenPath()
	if err != nil || fromEnv {
		return fallback, err
	}
	ch := make(chan string, 1)
	go func() {
		ch <- (EnvConfig{
			Getenv:           func(string) string { return "" },
			ReadFile:         e.ReadFile,
			DefaultTokenFile: fallback,
		}).Load().TokenFile
	}()
	if after == nil {
		after = time.After
	}
	select {
	case path := <-ch:
		return path, nil
	case <-after(budget):
		return fallback, nil
	}
}

func (e EnvConfig) Token() (string, error) { return e.Load().Token() }

// SnapshotSuccession reports session_succession from the client.json read Load already made,
// so one run never reads the file twice. It fails off as SuccessionEnabledContext does: on a
// missing, unreadable, oversized, malformed or non-regular file, or a value that is not a JSON
// boolean. A bad value never changes the hub URL or token. A caller bounds a stalled read.
func (r Resolved) SnapshotSuccession() bool { return r.succession }

// SuccessionEnabled reloads client.json within a bounded deadline and returns whether
// session_succession is explicitly enabled, failing OFF on missing, bad, or stalled configs.
func (r Resolved) SuccessionEnabled() bool {
	return r.SuccessionEnabledContext(context.Background())
}

// SuccessionEnabledContext reloads client.json bounded by ctx (or default budget if ctx has
// no deadline), failing OFF without altering HubURL or Token settings.
func (r Resolved) SuccessionEnabledContext(ctx context.Context) bool {
	return readSessionSuccession(ctx, r.ConfigFile, r.configReadFile)
}

// SuccessionEnabled reloads client.json relative to BaseTokenPath without parsing HubURL/Token,
// defaulting and failing OFF on missing, malformed, non-regular, or stalled configs.
func (e EnvConfig) SuccessionEnabled() bool {
	return e.SuccessionEnabledContext(context.Background())
}

// SuccessionEnabledContext reloads client.json relative to BaseTokenPath within ctx.
func (e EnvConfig) SuccessionEnabledContext(ctx context.Context) bool {
	base, _, err := e.BaseTokenPath()
	if err != nil {
		return false
	}
	return readSessionSuccession(ctx, filepath.Join(filepath.Dir(base), "client.json"), e.ReadFile)
}

// Hooks tests use to force temp-file errors or simulate concurrent config writes cleanly.
var (
	prepareConfigWrite = func(*os.File) {}
	prepareConfigClose = func(*os.File) {}
	createConfigTemp   = os.CreateTemp
	beforeConfigRename = func(string) {}
	afterConfigCompare = func(string) {}
	configStat         = statRegularConfig
	configOpen         = openRegularConfig
	configFileLock     = lockConfigFile
	afterConfigStat    = func() {}
	afterConfigRead    = func(string) {}
)

func boolPtr(v bool) *bool { return &v }

func readBoundedRegularConfig(path string) ([]byte, error) {
	raw, _, err := readBoundedRegularConfigWithID(path)
	return raw, err
}

func readBoundedRegularConfigWithID(path string) ([]byte, configFileID, error) {
	info, expected, err := configStat(path)
	if err != nil {
		return nil, configFileID{}, err
	}
	if !info.Mode().IsRegular() {
		return nil, configFileID{}, errors.New("client config is not a bounded regular file")
	}
	return readRegularConfig(path, info, expected)
}

func readRegularConfig(path string, info os.FileInfo, expected configFileID) ([]byte, configFileID, error) {
	if info.Size() > maxConfigBytes {
		return nil, configFileID{}, errConfigTooLarge
	}
	f, actual, err := configOpen(path, expected)
	if err != nil {
		return nil, configFileID{}, err
	}
	defer func() { _ = f.Close() }()
	finfo, err := f.Stat()
	if err != nil {
		return nil, configFileID{}, err
	}
	if !finfo.Mode().IsRegular() || finfo.Size() > maxConfigBytes {
		return nil, configFileID{}, errors.New("client config is not a bounded regular file")
	}
	afterConfigStat()
	raw, err := readConfigBytes(f)
	return raw, actual, err
}

func readConfigBytes(f *os.File) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxConfigBytes {
		return nil, errConfigTooLarge
	}
	return raw, nil
}

func parseSessionSuccession(raw []byte) (*bool, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false
	}
	return sessionSuccessionValue(fields["session_succession"])
}

func sessionSuccessionValue(raw json.RawMessage) (*bool, bool) {
	if raw == nil {
		return nil, true
	}
	trimmed := bytes.TrimSpace(raw)
	switch {
	case bytes.Equal(trimmed, []byte("true")):
		return boolPtr(true), true
	case bytes.Equal(trimmed, []byte("false")):
		return boolPtr(false), true
	default:
		return nil, false
	}
}

type configSnapshot struct {
	absent bool
	id     configFileID
	raw    []byte
	fields map[string]json.RawMessage
	cur    *bool
	hostID string
	err    error
}

func readConfigSnapshot(path string) configSnapshot {
	raw, id, err := readBoundedRegularConfigWithID(path)
	if errors.Is(err, os.ErrNotExist) {
		return configSnapshot{absent: true}
	}
	if err != nil {
		return configSnapshot{err: errConfigUnreadable}
	}
	before := configSnapshot{id: id, raw: raw}
	var fields struct {
		HostID json.RawMessage `json:"host_id"`
	}
	if err := json.Unmarshal(raw, &before.fields); err != nil {
		before.err = errConfigUnreadable
	} else {
		// The map established that this is an object or null. Use the same
		// case-insensitive field matching as Load for the saved host ID.
		_ = json.Unmarshal(raw, &fields)
		before.hostID, before.err = parseHostID(fields.HostID)
		before.cur, _ = sessionSuccessionValue(before.fields["session_succession"])
	}
	return before
}

func sameConfigSnapshot(a, b configSnapshot) bool {
	if b.err != nil || a.absent != b.absent {
		return false
	}
	if a.absent {
		return true
	}
	return bytes.Equal(a.raw, b.raw) && sameConfigFileID(a.id, b.id)
}

func lockConfig(path string) (func(), error) {
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := configFileLock(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		unlockConfigFile(f)
		_ = f.Close()
	}, nil
}

func readSessionSuccession(ctx context.Context, path string, customRead func(string) ([]byte, error)) bool {
	if path == "" || ctx == nil || ctx.Err() != nil {
		return false
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, configSuccessionBudget)
		defer cancel()
	}
	ch := make(chan bool, 1)
	go func() {
		var raw []byte
		var err error
		if customRead != nil {
			raw, err = customRead(path)
		} else {
			raw, err = readBoundedRegularConfig(path)
		}
		if err != nil || len(raw) > maxConfigBytes {
			ch <- false
			return
		}
		val, ok := parseSessionSuccession(raw)
		ch <- ok && val != nil && *val
	}()
	select {
	case enabled := <-ch:
		return enabled
	case <-ctx.Done():
		return false
	}
}

func stageConfigTemp(path string, raw []byte) (string, error) {
	temp, err := createConfigTemp(filepath.Dir(path), ".client-*")
	if err != nil {
		return "", err
	}
	name := temp.Name()
	prepareConfigWrite(temp)
	if _, err = temp.Write(append(raw, '\n')); err != nil {
		_ = temp.Close()
		_ = os.Remove(name)
		return "", err
	}
	prepareConfigClose(temp)
	if err = temp.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func renameConfigTemp(name, path string) error {
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// UpdateConfig performs a lock-serialized compare-and-swap update of Hub and TokenFile while
// preserving omitted host and succession settings and unknown fields. It retries against a
// concurrent replacement or aborts with ErrConfigChanged. It never fetches or creates a
// credential.
func UpdateConfig(path string, f FileConfig) error {
	return writeConfig(path, f, nil)
}

// UpdateConfigIfPreviewed compares the preview with client.json under the config lock before
// every CAS attempt, and writes nothing when they differ. A changed token path or inherited hub
// returns ErrConnectionChanged. Otherwise a changed saved ID returns HostIDChangedError.
func UpdateConfigIfPreviewed(path string, f FileConfig, preview ConfigPreview) error {
	return writeConfig(path, f, &preview)
}

func writeConfig(path string, f FileConfig, preview *ConfigPreview) error {
	if err := ValidateURL(f.Hub); err != nil {
		return err
	}
	if f.HostID != "" && !config.ValidHostID(f.HostID) {
		return ErrInvalidHostID
	}
	if err := privateDir(filepath.Dir(path)); err != nil {
		return err
	}
	unlock, err := lockConfig(path)
	if err != nil {
		return err
	}
	defer unlock()
	for range configCASAttempts {
		before := readConfigSnapshot(path)
		afterConfigRead(path)
		if before.err != nil {
			return before.err
		}
		if preview != nil {
			if err := preview.check(before); err != nil {
				return err
			}
		}
		out := f
		if out.HostID == "" {
			out.HostID = before.hostID
		}
		if out.SessionSuccession == nil {
			out.SessionSuccession = before.cur
		}
		raw := updatedConfigJSON(before.fields, out)
		if len(raw)+1 > maxConfigBytes {
			var compact bytes.Buffer
			_ = json.Compact(&compact, raw)
			raw = compact.Bytes()
			if len(raw)+1 > maxConfigBytes {
				return errConfigTooLarge
			}
		}
		name, err := stageConfigTemp(path, raw)
		if err != nil {
			return err
		}
		beforeConfigRename(path)
		after := readConfigSnapshot(path)
		if !sameConfigSnapshot(before, after) {
			_ = os.Remove(name)
			continue
		}
		afterConfigCompare(path)
		latest := readConfigSnapshot(path)
		if !sameConfigSnapshot(after, latest) {
			_ = os.Remove(name)
			continue
		}
		return renameConfigTemp(name, path)
	}
	return ErrConfigChanged
}

func updatedConfigJSON(previous map[string]json.RawMessage, f FileConfig) []byte {
	fields := map[string]any{"hub_url": f.Hub, "token_file": f.TokenFile}
	for key, value := range previous {
		// Load decodes hub_url, token_file and host_id with encoding/json, which matches keys
		// without regard to case, so their case variants could shadow the canonical keys.
		// session_succession is read by exact key, so a case variant is an unknown setting.
		switch {
		case strings.EqualFold(key, "hub_url"), strings.EqualFold(key, "token_file"),
			strings.EqualFold(key, "host_id"), key == "session_succession":
		default:
			fields[key] = value
		}
	}
	if f.HostID != "" {
		fields["host_id"] = f.HostID
	}
	if f.SessionSuccession != nil {
		fields["session_succession"] = *f.SessionSuccession
	}
	// All values are strings, booleans or previously decoded JSON.
	raw, _ := json.MarshalIndent(fields, "", "  ")
	return raw
}
