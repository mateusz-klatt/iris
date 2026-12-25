package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestConfigPrecedence(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "hub.token")
	env := map[string]string{}
	reads := 0
	e := EnvConfig{DefaultTokenFile: token, Getenv: func(k string) string { return env[k] }, ReadFile: func(p string) ([]byte, error) { reads++; return os.ReadFile(p) }}
	r := e.Load()
	if r.HubURL() != DefaultHubURL || r.Source != "default" {
		t.Fatal(r)
	}
	if err := UpdateConfig(filepath.Join(dir, "client.json"), FileConfig{Hub: "https://file.example", TokenFile: "other.token"}); err != nil {
		t.Fatal(err)
	}
	reads = 0
	r = e.Load()
	if r.HubURL() != "https://file.example" || !strings.HasPrefix(r.Source, "file (") || r.TokenFile != filepath.Join(dir, "other.token") {
		t.Fatal(r)
	}
	r.HubURL()
	_, _ = r.TokenPath()
	r.HubURL()
	if reads != 1 {
		t.Fatal("configuration reread", reads)
	}
	env["IRIS_HUB_URL"] = "https://env.example"
	r = e.Load()
	if r.HubURL() != "https://env.example" || r.TokenFile != filepath.Join(dir, "other.token") {
		t.Fatal("URL override changed file token", r)
	}
	env["IRIS_TOKEN_FILE"] = token
	r = e.Load()
	if r.HubURL() != "https://env.example" || r.Source != "environment (IRIS_HUB_URL)" || r.TokenFile != token {
		t.Fatal(r)
	}
	if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	loaded := e.Load()
	path, err := loaded.TokenPath()
	if err != nil || path != token {
		t.Fatalf("failure log lost its token path: %q %v", path, err)
	}
	if _, err = loaded.Token(); err == nil || loaded.HubURL() != "" {
		t.Fatal("malformed config silently ignored")
	}
}

func TestConfigFlagOverridesBeatEnvironmentAndConfigFile(t *testing.T) {
	envDir := t.TempDir()
	envToken := filepath.Join(envDir, "env.token")
	flagDir := t.TempDir()
	flagToken := filepath.Join(flagDir, "flag.token")
	if err := os.WriteFile(flagToken, []byte("flag-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateConfig(filepath.Join(flagDir, "client.json"), FileConfig{
		Hub:       "https://file.example",
		TokenFile: "other.token",
	}); err != nil {
		t.Fatal(err)
	}
	// Clear user config env vars to confirm explicit token overrides never need UserConfigDir.
	for _, key := range []string{"HOME", "USERPROFILE", "AppData", "XDG_CONFIG_HOME"} {
		t.Setenv(key, "")
	}
	env := map[string]string{
		"IRIS_HUB_URL":    "https://env.example",
		"IRIS_TOKEN_FILE": envToken,
	}
	e := EnvConfig{
		Getenv:        func(k string) string { return env[k] },
		FlagHubURL:    "  https://flag.example  ",
		FlagTokenFile: "  " + flagToken + "  ",
	}
	r := e.Load()
	if r.ConfigErr() != nil {
		t.Fatalf("ConfigErr() = %v", r.ConfigErr())
	}
	if r.HubURL() != "https://flag.example" || r.Source != "flag (--hub-url)" {
		t.Fatalf("URL=%q Source=%q", r.HubURL(), r.Source)
	}
	if r.TokenFile != flagToken || r.ConfigFile != filepath.Join(flagDir, "client.json") {
		t.Fatalf("TokenFile=%q ConfigFile=%q", r.TokenFile, r.ConfigFile)
	}
	if tok, err := r.Token(); err != nil || tok != "flag-secret" {
		t.Fatalf("Token() = (%q, %v)", tok, err)
	}
	if got, fromEnv, err := e.BaseTokenPath(); err != nil || !fromEnv || got != flagToken {
		t.Fatalf("BaseTokenPath() = (%q, %v, %v)", got, fromEnv, err)
	}
	if got, err := e.TokenPath(); err != nil || got != flagToken {
		t.Fatalf("TokenPath() = (%q, %v)", got, err)
	}
	if got, err := e.BoundedTokenPath(15*time.Millisecond, nil); err != nil || got != flagToken {
		t.Fatalf("BoundedTokenPath() = (%q, %v)", got, err)
	}
	// Without flags, the environment overrides still win over client.json.
	envOnly := EnvConfig{Getenv: func(k string) string { return env[k] }}
	er := envOnly.Load()
	if er.HubURL() != "https://env.example" || er.Source != "environment (IRIS_HUB_URL)" || er.TokenFile != envToken {
		t.Fatalf("env-only Load() = %+v", er)
	}
}

func TestConfigErrReportsWhatTokenPathTolerates(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "hub.token")
	if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := (EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: token}).Load()
	if got, err := r.TokenPath(); err != nil || got != token {
		t.Fatal(got, err)
	}
	if r.ConfigErr() == nil {
		t.Fatal("a malformed client.json was not reported")
	}
}

func TestBaseAndEnvTokenPathSkipClientConfig(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "hub.token")
	explicit := filepath.Join(dir, "explicit.token")
	noRead := func(path string) ([]byte, error) {
		t.Fatalf("unexpected read of %s", path)
		return nil, nil
	}
	withEnv := EnvConfig{
		DefaultTokenFile: token,
		Getenv: func(k string) string {
			if k == "IRIS_TOKEN_FILE" {
				return explicit
			}
			return ""
		},
		ReadFile: noRead,
	}
	if got, fromEnv, err := withEnv.BaseTokenPath(); err != nil || !fromEnv || got != explicit {
		t.Fatalf("BaseTokenPath() = (%q, %v, %v), want (%q, true, nil)", got, fromEnv, err, explicit)
	}
	if got, err := withEnv.TokenPath(); err != nil || got != explicit {
		t.Fatalf("TokenPath() = (%q, %v), want (%q, nil)", got, err, explicit)
	}
	withoutEnv := EnvConfig{
		DefaultTokenFile: token,
		Getenv:           func(string) string { return "" },
		ReadFile:         noRead,
	}
	if got, fromEnv, err := withoutEnv.BaseTokenPath(); err != nil || fromEnv || got != token {
		t.Fatalf("BaseTokenPath() = (%q, %v, %v), want (%q, false, nil)", got, fromEnv, err, token)
	}
	if err := UpdateConfig(filepath.Join(dir, "client.json"), FileConfig{Hub: "https://file.example", TokenFile: "other.token"}); err != nil {
		t.Fatal(err)
	}
	withFile := EnvConfig{
		DefaultTokenFile: token,
		Getenv:           func(string) string { return "" },
		ReadFile:         os.ReadFile,
	}
	if got, err := withFile.TokenPath(); err != nil || got != filepath.Join(dir, "other.token") {
		t.Fatalf("TokenPath() with client.json = (%q, %v)", got, err)
	}
	if got, err := withEnv.BoundedTokenPath(15*time.Millisecond, nil); err != nil || got != explicit {
		t.Fatalf("BoundedTokenPath(env) = (%q, %v), want (%q, nil)", got, err, explicit)
	}
	if got, err := withFile.BoundedTokenPath(time.Second, nil); err != nil || got != filepath.Join(dir, "other.token") {
		t.Fatalf("BoundedTokenPath(file) = (%q, %v)", got, err)
	}
	entered := make(chan struct{})
	unblock := make(chan struct{})
	done := make(chan struct{})
	defer func() {
		close(unblock)
		<-done
	}()
	stalled := EnvConfig{
		DefaultTokenFile: token,
		Getenv:           func(string) string { return "" },
		ReadFile: func(string) ([]byte, error) {
			defer close(done)
			close(entered)
			<-unblock
			return nil, os.ErrNotExist
		},
	}
	got, err := stalled.BoundedTokenPath(15*time.Millisecond, func(time.Duration) <-chan time.Time {
		c := make(chan time.Time)
		go func() {
			<-entered
			close(c)
		}()
		return c
	})
	if err != nil || got != token {
		t.Fatalf("BoundedTokenPath(stalled) = (%q, %v), want (%q, nil)", got, err, token)
	}
}

func TestSessionSuccessionDefaultsOffAndParsesIndependently(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "hub.token")
	if err := os.WriteFile(token, []byte("tok-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "client.json")
	e := EnvConfig{DefaultTokenFile: token, Getenv: func(string) string { return "" }}

	// Missing client.json defaults OFF.
	r := e.Load()
	if r.SuccessionEnabledContext(context.Background()) || reloadSuccession(e) {
		t.Fatal("missing client.json enabled session_succession")
	}

	// Omitted session_succession preserves byte-identical JSON without the key.
	if err := UpdateConfig(cfgPath, FileConfig{Hub: "https://hub.example", TokenFile: "hub.token"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("session_succession")) {
		t.Fatalf("omitted session_succession wrote key: %s", raw)
	}

	// Invalid session_succession values fail OFF without invalidating HubURL or Token.
	for _, bad := range []string{`"true"`, `1`, `null`, `{}`, `[]`} {
		body := `{"hub_url":"https://hub.example","token_file":"hub.token","session_succession":` + bad + `}`
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		loaded := e.Load()
		if loaded.ConfigErr() != nil {
			t.Fatalf("bad session_succession (%s) poisoned ConfigErr: %v", bad, loaded.ConfigErr())
		}
		if loaded.HubURL() != "https://hub.example" {
			t.Fatalf("bad session_succession (%s) broke HubURL: %q", bad, loaded.HubURL())
		}
		if gotTok, terr := loaded.Token(); terr != nil || gotTok != "tok-secret" {
			t.Fatalf("bad session_succession (%s) broke Token: (%q, %v)", bad, gotTok, terr)
		}
		if loaded.SuccessionEnabledContext(context.Background()) || reloadSuccession(e) {
			t.Fatalf("bad session_succession (%s) enabled succession", bad)
		}
	}

	// Non-object JSON fails parseSessionSuccession OFF cleanly.
	if err := os.WriteFile(cfgPath, []byte(`["not-an-object"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if reloadSuccession(e) {
		t.Fatal("array JSON enabled succession")
	}

	// Dynamic reload on the same Resolved reflects true <-> false <-> omitted without process restart.
	// The no-deadline wrappers add configSuccessionBudget (25ms) and fail OFF when it elapses.
	// That stall is what TestSessionSuccessionBoundedReloadRejectsStallsAndSpecialFiles asserts.
	// synctest keeps the timer virtual, so a finished read of a file that is already written
	// cannot fail OFF, and the wrappers themselves are what this block calls.
	succession := func(resolved Resolved) bool {
		t.Helper()
		var enabled bool
		synctest.Test(t, func(*testing.T) {
			enabled = resolved.SuccessionEnabledContext(context.Background())
		})
		return enabled
	}
	envSuccession := func() bool {
		t.Helper()
		var enabled bool
		synctest.Test(t, func(*testing.T) {
			enabled = reloadSuccession(e)
		})
		return enabled
	}
	if err := os.WriteFile(cfgPath, []byte(`{"hub_url":"https://hub.example","session_succession":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r = e.Load()
	if succession(r) {
		t.Fatal("explicit false enabled succession")
	}
	if err := os.WriteFile(cfgPath, []byte(`{"hub_url":"https://hub.example","session_succession":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !succession(r) {
		t.Fatal("dynamic reload missed session_succession: true")
	}
	if !envSuccession() {
		t.Fatal("EnvConfig.SuccessionEnabled missed session_succession: true")
	}
	if err := os.WriteFile(cfgPath, []byte(`{"hub_url":"https://hub.example"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if succession(r) {
		t.Fatal("dynamic reload stayed ON after key removal")
	}

	// The disk checks above call the wrappers, and so does an in-memory reader. A wrapper
	// that returned false without reading would miss this true, and one that ignored the
	// reader would see a missing client.json and also return false. The 25ms timer is virtual.
	synctest.Test(t, func(t *testing.T) {
		mem := EnvConfig{
			DefaultTokenFile: filepath.Join(dir, "memory.token"),
			Getenv:           func(string) string { return "" },
			ReadFile: func(string) ([]byte, error) {
				return []byte(`{"session_succession":true}`), nil
			},
		}
		loaded := mem.Load()
		if !loaded.SuccessionEnabledContext(context.Background()) || !reloadSuccession(mem) {
			t.Fatal("in-memory session_succession: true disabled a SuccessionEnabled wrapper")
		}
		mem.ReadFile = func(string) ([]byte, error) {
			return []byte(`{"session_succession":false}`), nil
		}
		loaded = mem.Load()
		if loaded.SuccessionEnabledContext(context.Background()) || reloadSuccession(mem) {
			t.Fatal("in-memory explicit false enabled a SuccessionEnabled wrapper")
		}
	})
}

func TestSessionSuccessionBoundedReloadRejectsStallsAndSpecialFiles(t *testing.T) {
	// Empty ConfigFile, nil context, cancelled context, and failed BaseTokenPath all fail OFF.
	if (Resolved{}).SuccessionEnabledContext(context.Background()) {
		t.Fatal("empty Resolved enabled succession")
	}
	//nolint:staticcheck // Deliberately testing nil context defensive fail-OFF handling.
	if (Resolved{ConfigFile: "/nonexistent"}).SuccessionEnabledContext(nil) {
		t.Fatal("nil context enabled succession")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if (Resolved{ConfigFile: "/nonexistent"}).SuccessionEnabledContext(cancelled) {
		t.Fatal("cancelled context enabled succession")
	}
	emptyHomeEnv := EnvConfig{Getenv: func(string) string { return "" }}
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("AppData", "")
	if reloadSuccession(emptyHomeEnv) {
		t.Fatal("empty BaseTokenPath enabled succession")
	}

	dir := t.TempDir()
	token := filepath.Join(dir, "hub.token")
	cfgPath := filepath.Join(dir, "client.json")

	// Stalled ReadFile fails OFF within bounded deadline.
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		<-done
	})
	stalledEnv := EnvConfig{
		DefaultTokenFile: token,
		Getenv:           func(string) string { return "" },
		ReadFile: func(string) ([]byte, error) {
			defer close(done)
			close(entered)
			<-release
			return []byte(`{"session_succession":true}`), nil
		},
	}
	ctx, cancelTimeout := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancelTimeout()
	go func() {
		<-entered
	}()
	if (Resolved{ConfigFile: cfgPath, configReadFile: stalledEnv.ReadFile}).SuccessionEnabledContext(ctx) {
		t.Fatal("stalled config enabled succession")
	}

	// Oversized custom ReadFile response is rejected OFF.
	oversizedEnv := EnvConfig{
		DefaultTokenFile: token,
		Getenv:           func(string) string { return "" },
		ReadFile: func(string) ([]byte, error) {
			return append([]byte(`{"session_succession":true,"pad":"`), bytes.Repeat([]byte("a"), maxConfigBytes)...), nil
		},
	}
	if reloadSuccession(oversizedEnv) {
		t.Fatal("oversized config enabled succession")
	}

	// Oversized regular file on disk and non-regular files (FIFO / symlink) fail OFF.
	big := append([]byte(`{"session_succession":true,"pad":"`), bytes.Repeat([]byte("a"), maxConfigBytes)...)
	if err := os.WriteFile(cfgPath, append(big, `"}`...), 0o600); err != nil {
		t.Fatal(err)
	}
	e := EnvConfig{DefaultTokenFile: token, Getenv: func(string) string { return "" }}
	if reloadSuccession(e) || e.Load().SnapshotSuccession() {
		t.Fatal("oversized disk file enabled succession")
	}

	if runtime.GOOS != "windows" {
		realCfg := filepath.Join(dir, "real.json")
		if err := os.WriteFile(realCfg, []byte(`{"hub_url":"https://linked.example","session_succession":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(cfgPath)
		if err := os.Symlink(realCfg, cfgPath); err != nil {
			t.Fatal(err)
		}
		linked := e.Load()
		if reloadSuccession(e) || linked.SnapshotSuccession() {
			t.Fatal("symlink client.json enabled succession")
		}
		if linked.HubURL() != "https://linked.example" {
			t.Fatalf("symlink lost its hub URL: %q", linked.HubURL())
		}
		if err := os.Remove(realCfg); err != nil {
			t.Fatal(err)
		}
		if dangling := e.Load(); dangling.SnapshotSuccession() || dangling.HubURL() != DefaultHubURL {
			t.Fatalf("dangling client.json link did not fall back: %q", dangling.HubURL())
		}
		_ = os.Remove(cfgPath)
	}

	// Internal regular-file boundary failures in readBoundedRegularConfig.
	if err := os.WriteFile(cfgPath, []byte(`{"session_succession":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	origOpen := configOpen
	origAfter := afterConfigStat
	t.Cleanup(func() {
		configOpen = origOpen
		afterConfigStat = origAfter
	})
	configOpen = func(string, configFileID) (*os.File, configFileID, error) {
		return nil, configFileID{}, os.ErrPermission
	}
	if reloadSuccession(e) {
		t.Fatal("configOpen error enabled succession")
	}
	configOpen = func(p string, expected configFileID) (*os.File, configFileID, error) {
		f, err := os.Open(p)
		if err == nil {
			_ = f.Close()
		}
		return f, expected, err
	}
	if reloadSuccession(e) {
		t.Fatal("Stat error on closed fd enabled succession")
	}
	configOpen = func(_ string, expected configFileID) (*os.File, configFileID, error) {
		f, err := os.Open(dir)
		return f, expected, err
	}
	if reloadSuccession(e) {
		t.Fatal("directory handle from configOpen enabled succession")
	}
	configOpen = func(p string, expected configFileID) (*os.File, configFileID, error) {
		f, err := os.OpenFile(p, os.O_WRONLY, 0)
		return f, expected, err
	}
	if reloadSuccession(e) {
		t.Fatal("write-only fd enabled succession")
	}
	configOpen = origOpen
	afterConfigStat = func() {
		_ = os.WriteFile(cfgPath, append([]byte(`{"session_succession":true,"pad":"`), append(bytes.Repeat([]byte("a"), maxConfigBytes), `"}`...)...), 0o600)
	}
	if reloadSuccession(e) {
		t.Fatal("grown >64KiB file after Stat enabled succession")
	}
}

// A strict read that fails, here because the file ID no longer matches the one the check saw,
// turns only session_succession off. The hub URL and token file still come from client.json.
func TestLoadKeepsHubAndTokenWhenStrictReadFails(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "client.json")
	raw := `{"hub_url":"https://file.example","token_file":"file.token","session_succession":true}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	e := EnvConfig{DefaultTokenFile: filepath.Join(dir, "hub.token"), Getenv: func(string) string { return "" }}
	if strict := e.Load(); !strict.SnapshotSuccession() {
		t.Fatal("regular client.json did not enable succession")
	}
	origOpen := configOpen
	t.Cleanup(func() { configOpen = origOpen })
	var strictErr error
	configOpen = func(p string, _ configFileID) (*os.File, configFileID, error) {
		f, id, err := origOpen(p, configFileID{})
		strictErr = err
		return f, id, err
	}
	r := e.Load()
	if strictErr == nil || !strings.Contains(strictErr.Error(), "replaced concurrently") {
		t.Fatalf("strict open did not see an ID mismatch: %v", strictErr)
	}
	if err := r.ConfigErr(); err != nil {
		t.Fatalf("strict read failure failed Load: %v", err)
	}
	if r.HubURL() != "https://file.example" || r.TokenFile != filepath.Join(dir, "file.token") {
		t.Fatalf("hub or token lost: %q, %q", r.HubURL(), r.TokenFile)
	}
	if r.SnapshotSuccession() {
		t.Fatal("strict read failure left succession on")
	}

	// A file removed after the strict check reads as absent, so the defaults apply.
	configOpen = func(p string, _ configFileID) (*os.File, configFileID, error) {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		return nil, configFileID{}, errors.New("client config replaced concurrently")
	}
	r = e.Load()
	if err := r.ConfigErr(); err != nil || r.HubURL() != DefaultHubURL || r.TokenFile != e.DefaultTokenFile || r.SnapshotSuccession() {
		t.Fatalf("removed client.json: %v, hub %q, token %q", err, r.HubURL(), r.TokenFile)
	}
}

func atomicSwapFile(t *testing.T, target, body string) {
	t.Helper()
	tmp := target + ".owner.tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, target); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateConfigPreservesDisableOverStaleTrue(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "client.json")

	// Validation, privateDir, and lock errors on UpdateConfig.
	if err := UpdateConfig(cfgPath, FileConfig{Hub: "http://example.com"}); err == nil {
		t.Fatal("expected ValidateURL error")
	}
	fileParent := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(fileParent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateConfig(filepath.Join(fileParent, "client.json"), FileConfig{Hub: "https://hub.example"}); err == nil {
		t.Fatal("expected privateDir error")
	}
	lockBlockDir := filepath.Join(dir, "lock-block")
	if err := os.MkdirAll(filepath.Join(lockBlockDir, "client.json.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := UpdateConfig(filepath.Join(lockBlockDir, "client.json"), FileConfig{Hub: "https://hub.example"}); err == nil {
		t.Fatal("expected UpdateConfig lock OpenFile error")
	}
	origLock := configFileLock
	t.Cleanup(func() { configFileLock = origLock })
	configFileLock = func(*os.File) error { return errors.New("flock failed") }
	if err := UpdateConfig(cfgPath, FileConfig{Hub: "https://hub.example"}); err == nil {
		t.Fatal("expected UpdateConfig lockConfigFile error")
	}
	configFileLock = origLock

	// Preserve true when untouched on disk.
	if err := UpdateConfig(cfgPath, FileConfig{Hub: "https://old.example", SessionSuccession: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	if err := UpdateConfig(cfgPath, FileConfig{Hub: "https://new.example", TokenFile: "hub.token"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var got FileConfig
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Hub != "https://new.example" || got.SessionSuccession == nil || !*got.SessionSuccession {
		t.Fatalf("UpdateConfig failed to preserve true: %+v (%s)", got, raw)
	}

	// Invalid on-disk value is dropped cleanly.
	if err := os.WriteFile(cfgPath, []byte(`{"hub_url":"https://old.example","session_succession":"bad"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateConfig(cfgPath, FileConfig{Hub: "https://new.example"}); err != nil {
		t.Fatal(err)
	}
	if raw, err = os.ReadFile(cfgPath); err != nil || bytes.Contains(raw, []byte("session_succession")) {
		t.Fatalf("invalid value not dropped cleanly: %s (%v)", raw, err)
	}

	// Exact race: atomic replacement with disable swapped in after open/read (before staging/rename) via CAS retry.
	for _, tc := range []struct {
		name         string
		ownerContent string
		wantNil      bool
	}{
		{name: "explicit false swapped after open", ownerContent: `{"hub_url":"https://old.example","session_succession":false}`, wantNil: false},
		{name: "key removal swapped after open", ownerContent: `{"hub_url":"https://old.example"}`, wantNil: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := UpdateConfig(cfgPath, FileConfig{Hub: "https://old.example", SessionSuccession: boolPtr(true)}); err != nil {
				t.Fatal(err)
			}
			origAfterRead := afterConfigRead
			t.Cleanup(func() { afterConfigRead = origAfterRead })
			swapped := false
			afterConfigRead = func(p string) {
				if !swapped {
					swapped = true
					atomicSwapFile(t, p, tc.ownerContent)
				}
			}
			if err := UpdateConfig(cfgPath, FileConfig{Hub: "https://updated.example"}); err != nil {
				t.Fatal(err)
			}
			afterConfigRead = origAfterRead
			var merged FileConfig
			data, _ := os.ReadFile(cfgPath)
			if err := json.Unmarshal(data, &merged); err != nil {
				t.Fatal(err)
			}
			if merged.Hub != "https://updated.example" {
				t.Fatalf("hub not updated: %+v", merged)
			}
			if tc.wantNil && merged.SessionSuccession != nil {
				t.Fatalf("expected nil session_succession, got %v", *merged.SessionSuccession)
			}
			if !tc.wantNil && (merged.SessionSuccession == nil || *merged.SessionSuccession) {
				t.Fatalf("expected explicit false, got %v", merged.SessionSuccession)
			}
		})
	}

	// Compare-and-swap transitions (absent->present, identical bytes atomically replaced, valid->corrupt) & abort after max retries.
	origBefore := beforeConfigRename
	t.Cleanup(func() { beforeConfigRename = origBefore })

	absentRacePath := filepath.Join(dir, "absent-race.json")
	swappedAbsent := false
	beforeConfigRename = func(p string) {
		if !swappedAbsent {
			swappedAbsent = true
			atomicSwapFile(t, p, `{"hub_url":"https://old.example","session_succession":false}`)
		}
	}
	if err := UpdateConfig(absentRacePath, FileConfig{Hub: "https://new.example"}); err != nil {
		t.Fatal(err)
	}
	var absCfg FileConfig
	if data, err := os.ReadFile(absentRacePath); err != nil || json.Unmarshal(data, &absCfg) != nil || absCfg.SessionSuccession == nil || *absCfg.SessionSuccession {
		t.Fatalf("absent->present CAS lost false: %s (%v)", data, err)
	}

	// Same bytes replaced by new inode (non-same file identity) & persistent conflict -> ErrConfigChanged.
	beforeConfigRename = func(p string) {
		atomicSwapFile(t, p, `{"hub_url":"https://old.example","session_succession":false}`)
	}
	if err := UpdateConfig(absentRacePath, FileConfig{Hub: "https://abort.example"}); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("persistent CAS swap = %v, want ErrConfigChanged", err)
	}
	beforeConfigRename = origBefore

	// Exact race: owner false swapped in right after the CAS compare before os.Rename.
	if err := UpdateConfig(cfgPath, FileConfig{Hub: "https://old.example", SessionSuccession: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	origAfterCompare := afterConfigCompare
	t.Cleanup(func() { afterConfigCompare = origAfterCompare })
	swappedAfterCompare := false
	afterConfigCompare = func(p string) {
		if !swappedAfterCompare {
			swappedAfterCompare = true
			atomicSwapFile(t, p, `{"hub_url":"https://old.example","session_succession":false}`)
		}
	}
	if err := UpdateConfig(cfgPath, FileConfig{Hub: "https://after-compare.example", TokenFile: "hub.token"}); err != nil {
		t.Fatal(err)
	}
	afterConfigCompare = origAfterCompare
	var afterCompareCfg FileConfig
	if data, err := os.ReadFile(cfgPath); err != nil || json.Unmarshal(data, &afterCompareCfg) != nil ||
		afterCompareCfg.Hub != "https://after-compare.example" ||
		afterCompareCfg.SessionSuccession == nil || *afterCompareCfg.SessionSuccession {
		t.Fatalf("after-compare CAS race lost owner false: %s (%v)", data, err)
	}

	// Stage failure and fresh config without existing file and rename failure cleanup.
	origWrite := prepareConfigWrite
	origCreateTemp := createConfigTemp
	t.Cleanup(func() {
		prepareConfigWrite = origWrite
		createConfigTemp = origCreateTemp
	})
	createConfigTemp = func(string, string) (*os.File, error) { return nil, os.ErrPermission }
	if err := UpdateConfig(cfgPath, FileConfig{Hub: "https://fail.example"}); err == nil {
		t.Fatal("expected create temp failure")
	}
	createConfigTemp = origCreateTemp
	prepareConfigWrite = func(f *os.File) { _ = f.Close() }
	if err := UpdateConfig(cfgPath, FileConfig{Hub: "https://fail.example"}); err == nil {
		t.Fatal("expected stage failure")
	}
	prepareConfigWrite = origWrite
	beforeConfigRename = origBefore

	freshPath := filepath.Join(dir, "fresh.json")
	if err := UpdateConfig(freshPath, FileConfig{Hub: "https://fresh.example"}); err != nil {
		t.Fatal(err)
	}
	dirTarget := filepath.Join(dir, "dir-target")
	if err := os.MkdirAll(filepath.Join(dirTarget, "keep"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := UpdateConfig(dirTarget, FileConfig{Hub: "https://fresh.example"}); !errors.Is(err, errConfigUnreadable) {
		t.Fatalf("update did not reject a config directory: %v", err)
	}
}

func TestUpdateConfigAndHoldsLockAcrossFollowUpWrite(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "client.json")
	tokenPath := filepath.Join(dir, "hub.token")

	inFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondEntered := make(chan struct{})
	secondDone := make(chan error, 1)

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- UpdateConfigAnd(cfgPath, FileConfig{Hub: "https://hub.example", TokenFile: tokenPath, HostID: "h_1"}, func() error {
			close(inFirst)
			<-releaseFirst
			return os.WriteFile(tokenPath, []byte("tok-1\n"), 0o600)
		})
	}()
	<-inFirst

	go func() {
		secondDone <- UpdateConfigAnd(cfgPath, FileConfig{Hub: "https://hub.example", TokenFile: tokenPath, HostID: "h_2"}, func() error {
			close(secondEntered)
			return os.WriteFile(tokenPath, []byte("tok-2\n"), 0o600)
		})
	}()

	select {
	case <-secondEntered:
		t.Fatal("second UpdateConfigAnd entered follow-up while first still held the lock")
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("first UpdateConfigAnd: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second UpdateConfigAnd: %v", err)
	}
	resolved := (EnvConfig{DefaultTokenFile: tokenPath, Getenv: func(string) string { return "" }}).Load()
	host, hostErr := resolved.EffectiveHost(nil)
	tok, err := resolved.Token()
	if err != nil || hostErr != nil || host != "h_2" || tok != "tok-2" {
		t.Fatalf("final pair = (%q, %q, %v, %v), want (h_2, tok-2, nil, nil)", host, tok, hostErr, err)
	}
}

// reloadSuccession is what a long-lived process does with the profile it resolved at start: read
// session_succession again from that client.json within the default budget. The profile is
// resolved here as if client.json were absent, so a FIFO or stalled reader is met only by the
// bounded reload under test.
func reloadSuccession(e EnvConfig) bool {
	absent := e
	absent.ReadFile = func(string) ([]byte, error) { return nil, os.ErrNotExist }
	resolved := absent.Load()
	resolved.configReadFile = e.ReadFile
	return resolved.SuccessionEnabledContext(context.Background())
}
