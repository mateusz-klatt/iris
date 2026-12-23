package hubclient

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClientHostIDUsesExactConfiguredSpelling(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "client.json")
	raw := `{"hub_url":"https://file.example","token_file":"relative.token","host_id":"Desk-\"-İ-\ud83d\ude00-\ufffd"}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"IRIS_TOKEN_FILE": filepath.Join(dir, "custom.token"),
		"IRIS_HUB_URL":    "https://env.example",
		"IRIS_HOST_ID":    "untrusted-environment",
	}
	profile := (EnvConfig{
		DefaultTokenFile: filepath.Join(t.TempDir(), "hub.token"),
		Getenv:           func(key string) string { return env[key] },
	}).Load()
	host, err := profile.EffectiveHost(func() (string, error) {
		t.Fatal("configured host ID called the OS fallback")
		return "", nil
	})
	if err != nil || host != "Desk-\"-İ-😀-�" {
		t.Fatalf("effective host = %q, %v", host, err)
	}
	if profile.ConfigFile != path || profile.HubURL() != env["IRIS_HUB_URL"] || profile.TokenFile != env["IRIS_TOKEN_FILE"] {
		t.Fatal("host override changed ordinary client config precedence")
	}
}

func TestAbsentClientHostIDPreservesLegacyHostnameFallback(t *testing.T) {
	profile := (EnvConfig{
		DefaultTokenFile: filepath.Join(t.TempDir(), "hub.token"),
		Getenv:           func(string) string { return "" },
	}).Load()
	const legacy = "Legacy OS host:untouched"
	host, err := profile.EffectiveHost(func() (string, error) { return legacy, nil })
	if err != nil || host != legacy {
		t.Fatalf("legacy host = %q, %v", host, err)
	}
	wantErr := errors.New("hostname lookup failed")
	if _, err := profile.EffectiveHost(func() (string, error) { return "", wantErr }); !errors.Is(err, wantErr) {
		t.Fatalf("effective host lost the lookup failure: %v", err)
	}
	want, wantErr := os.Hostname()
	if got, err := profile.EffectiveHost(nil); got != want || (err == nil) != (wantErr == nil) {
		t.Fatalf("default host = %q, %v, want %q, %v", got, err, want, wantErr)
	}
}

func TestInvalidClientHostIDCannotFallBack(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "hub.token")
	if err := os.WriteFile(token, []byte("example-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	e := EnvConfig{DefaultTokenFile: token, Getenv: func(string) string { return "" }}
	for _, value := range []string{
		`null`, `42`, `{}`, `""`, `"host\u2003suffix"`, `"unknown"`,
		`"host\ud800"`, `"host\ud800!012345"`, `"host\ud800\u0041"`, `"host\udc00"`,
		"\"host" + string([]byte{0xff}) + "\"",
	} {
		raw := []byte(`{"hub_url":"https://file.example","host_id":` + value + "}")
		if err := os.WriteFile(filepath.Join(dir, "client.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		profile := e.Load()
		if err := profile.ConfigErr(); !errors.Is(err, ErrInvalidHostID) {
			t.Fatalf("invalid override %q, config error = %v", value, err)
		}
		host, err := profile.EffectiveHost(func() (string, error) {
			t.Fatal("invalid override fell back to the OS hostname")
			return "", nil
		})
		if host != "" || !errors.Is(err, ErrInvalidHostID) {
			t.Fatalf("invalid override %q, host = %q, %v", value, host, err)
		}
		credential, err := profile.Token()
		if profile.HubURL() != "https://file.example" || err != nil || credential != "example-token" {
			t.Fatal("invalid host ID changed independent URL or credential resolution")
		}
	}
}

func TestConfigUpdatePreservesHostID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "client.json")
	e := EnvConfig{DefaultTokenFile: filepath.Join(dir, "hub.token"), Getenv: func(string) string { return "" }}
	first := FileConfig{Hub: "https://old.example", HostID: "Pinned-İ"}
	if err := UpdateConfig(path, first); err != nil {
		t.Fatal(err)
	}
	// An update preserves a saved host when the caller edits only the URL or token path.
	if err := UpdateConfig(path, FileConfig{Hub: "https://new.example", TokenFile: "client.token"}); err != nil {
		t.Fatal(err)
	}
	profile := e.Load()
	if host, err := profile.EffectiveHost(nil); err != nil || host != first.HostID || profile.HubURL() != "https://new.example" {
		t.Fatalf("host ID changed while editing the connection: %q, %v", host, err)
	}
	if err := UpdateConfig(path, FileConfig{Hub: "https://new.example", HostID: "bad host"}); !errors.Is(err, ErrInvalidHostID) {
		t.Fatalf("invalid host ID on write: %v", err)
	}
	if host, _ := e.Load().EffectiveHost(nil); host != first.HostID {
		t.Fatal("an invalid change modified the saved identity")
	}
}

// The file is compared with the preview on every CAS attempt, so a change between the first read
// and the rename is not overwritten either, whichever setting it touched.
func TestConfigUpdateRechecksThePreviewOnCASRetry(t *testing.T) {
	for name, replacement := range map[string]string{
		"host ID":         `{"hub_url":"https://old.example","host_id":"changed","future":true}`,
		"token path":      `{"hub_url":"https://old.example","host_id":"previewed","token_file":"other.token"}`,
		"unknown setting": `{"hub_url":"https://old.example","token_file":"","host_id":"previewed","future":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "client.json")
			if err := UpdateConfig(path, FileConfig{Hub: "https://old.example", HostID: "previewed"}); err != nil {
				t.Fatal(err)
			}
			env := EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: filepath.Join(filepath.Dir(path), "hub.token")}
			preview := env.Load().Preview()
			original := afterConfigCompare
			t.Cleanup(func() { afterConfigCompare = original })
			afterConfigCompare = func(p string) { atomicSwapFile(t, p, replacement) }
			err := UpdateConfigIfPreviewed(path, FileConfig{Hub: "https://new.example", HostID: "proposed"}, preview)
			if !errors.Is(err, ErrPreviewChanged) {
				t.Fatalf("update returned %v, want ErrPreviewChanged", err)
			}
			if raw, err := os.ReadFile(path); err != nil || string(raw) != replacement {
				t.Fatalf("setup overwrote the changed config: %s (%v)", raw, err)
			}
		})
	}
}

func TestConfigUpdateKeepsPreservedSettingsWithinTheReadLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "client.json")
	const prefix = `{"hub_url":"https://old.example","token_file":"hub.token","host_id":"old","padding":"`
	const suffix = `"}`
	padding := strings.Repeat("x", maxConfigBytes-len(prefix)-len(suffix)-1)
	if err := os.WriteFile(path, []byte(prefix+padding+suffix), 0o600); err != nil {
		t.Fatal(err)
	}
	update := FileConfig{Hub: "https://new.example", TokenFile: "hub.token", HostID: "new"}
	if err := UpdateConfig(path, update); err != nil {
		t.Fatal(err)
	}
	profile := (EnvConfig{DefaultTokenFile: filepath.Join(dir, "hub.token"), Getenv: func(string) string { return "" }}).Load()
	if host, err := profile.EffectiveHost(nil); err != nil || host != "new" {
		t.Fatalf("updated profile could not be loaded: host=%q, %v", host, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(raw, []byte(padding)) {
		t.Fatalf("update dropped padding or left an unreadable file: %v", err)
	}
	update.HostID = "longer"
	if err := UpdateConfig(path, update); !errors.Is(err, errConfigTooLarge) {
		t.Fatalf("update returned %v, want the size limit error", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, raw) {
		t.Fatalf("oversized update changed the profile: %v", err)
	}
}

func TestConfigUpdatePreservesReplacedHostIDAndRefusesAnInvalidOne(t *testing.T) {
	for _, tc := range []struct {
		name        string
		replacement string
		wantErr     error
	}{
		{"valid concurrent change", `{"hub_url":"https://old.example","host_id":"New-Μ","future":true}`, nil},
		{"invalid concurrent change", `{"hub_url":"https://old.example","host_id":null}`, ErrInvalidHostID},
		{"unreadable concurrent change", `{"host_id":`, errConfigUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "client.json")
			if err := UpdateConfig(path, FileConfig{Hub: "https://old.example", HostID: "Old-Μ"}); err != nil {
				t.Fatal(err)
			}
			original := afterConfigCompare
			t.Cleanup(func() { afterConfigCompare = original })
			replaced := false
			afterConfigCompare = func(p string) {
				if !replaced {
					replaced = true
					atomicSwapFile(t, p, tc.replacement)
				}
			}
			err := UpdateConfig(path, FileConfig{Hub: "https://changed.example", TokenFile: "client.token"})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("UpdateConfig = %v, want %v", err, tc.wantErr)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != nil {
				if string(raw) != tc.replacement {
					t.Fatal("update erased the invalid explicit host override")
				}
				return
			}
			if !bytes.Contains(raw, []byte(`"host_id": "New-Μ"`)) || !bytes.Contains(raw, []byte("https://changed.example")) ||
				!bytes.Contains(raw, []byte(`"future": true`)) {
				t.Fatalf("update did not merge against the newer configuration: %s", raw)
			}
		})
	}
}

func TestConfigUpdatePreservesExistingSettingsWhenRenameFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.json")
	e := EnvConfig{DefaultTokenFile: filepath.Join(filepath.Dir(path), "hub.token"), Getenv: func(string) string { return "" }}
	if err := UpdateConfig(path, FileConfig{Hub: "https://old.example", HostID: "Old-Μ"}); err != nil {
		t.Fatal(err)
	}

	originalClose, originalRename := prepareConfigClose, beforeConfigRename
	t.Cleanup(func() {
		prepareConfigClose, beforeConfigRename = originalClose, originalRename
	})
	var staged string
	prepareConfigClose = func(f *os.File) { staged = f.Name() }
	beforeConfigRename = func(string) {
		if err := os.Remove(staged); err != nil {
			t.Fatal(err)
		}
	}

	if err := UpdateConfig(path, FileConfig{Hub: "https://new.example"}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("UpdateConfig after losing the staged file = %v", err)
	}
	profile := e.Load()
	if host, err := profile.EffectiveHost(nil); err != nil || host != "Old-Μ" || profile.HubURL() != "https://old.example" {
		t.Fatalf("failed update changed existing settings: %q, %v", host, err)
	}
}

func TestClientEffectiveHostFollowsItsProfile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte(`{"host_id":"enrolled-desk"}`), 0600); err != nil {
		t.Fatal(err)
	}
	enrolled := (EnvConfig{DefaultTokenFile: filepath.Join(dir, "hub.token"), Getenv: func(string) string { return "" }}).Load()
	host, err := (&Client{Config: enrolled}).EffectiveHost(func() (string, error) {
		t.Fatal("an enrolled profile asked the OS for a hostname")
		return "", nil
	})
	if err != nil || host != "enrolled-desk" {
		t.Fatalf("enrolled client host = %q, %v", host, err)
	}

	if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte(`{"host_id":"bad host"}`), 0600); err != nil {
		t.Fatal(err)
	}
	invalid := (EnvConfig{DefaultTokenFile: filepath.Join(dir, "hub.token"), Getenv: func(string) string { return "" }}).Load()
	if host, err := (&Client{Config: invalid}).EffectiveHost(func() (string, error) { return "os-host", nil }); host != "" || !errors.Is(err, ErrInvalidHostID) {
		t.Fatalf("invalid profile host = %q, %v; it must refuse, not fall back", host, err)
	}

	// A transport configuration without a profile, or no client at all, keeps the OS hostname.
	for name, c := range map[string]*Client{"plain": {Config: EnvConfig{}}, "nil": nil} {
		if host, err := c.EffectiveHost(func() (string, error) { return "os-host", nil }); err != nil || host != "os-host" {
			t.Fatalf("%s client host = %q, %v", name, host, err)
		}
	}
	want, wantErr := os.Hostname()
	if got, err := (*Client)(nil).EffectiveHost(nil); got != want || (err == nil) != (wantErr == nil) {
		t.Fatalf("default host = %q, %v, want %q, %v", got, err, want, wantErr)
	}
}

// A file that cannot be read at all was not compared with the preview, so the error says that it
// could not be read, rather than that it changed.
func TestConfigUpdateReportsAnUnreadableConfigAsUnreadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.json")
	env := EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: filepath.Join(filepath.Dir(path), "hub.token")}
	preview := env.Load().Preview()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := UpdateConfigIfPreviewed(path, FileConfig{Hub: "https://hub.example"}, preview); !errors.Is(err, errConfigUnreadable) {
		t.Fatalf("update returned %v, want errConfigUnreadable", err)
	}
}

// A preview taken before client.json existed still matches while it is absent, so the first
// interactive setup writes it.
func TestConfigUpdateMatchesAPreviewOfAnAbsentConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.json")
	env := EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: filepath.Join(filepath.Dir(path), "hub.token")}
	preview := env.Load().Preview()
	update := FileConfig{Hub: DefaultHubURL, TokenFile: env.DefaultTokenFile, HostID: "desk"}
	if err := UpdateConfigIfPreviewed(path, update, preview); err != nil {
		t.Fatal(err)
	}
	// Now the file exists, so the same preview no longer describes it.
	if err := UpdateConfigIfPreviewed(path, update, preview); !errors.Is(err, ErrPreviewChanged) {
		t.Fatalf("a file created after the preview: %v, want ErrPreviewChanged", err)
	}
	if host, err := env.Load().EffectiveHost(nil); err != nil || host != "desk" {
		t.Fatalf("saved host %q (%v), want desk", host, err)
	}
}

func TestAPreviewIsCurrentUntilTheFileChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.json")
	env := EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: filepath.Join(filepath.Dir(path), "hub.token")}
	write := func(text string) func() error {
		return func() error { return os.WriteFile(path, []byte(text), 0o600) }
	}
	var preview ConfigPreview
	for _, step := range []struct {
		name    string
		change  func() error
		preview bool // whether to take a new preview after the change
		want    bool
	}{
		{"no file", func() error { return nil }, true, true},
		{"a new file", write(`{"host_id":"desk"}`), false, false},
		{"the file as previewed", func() error { return nil }, true, true},
		{"the same bytes again", write(`{"host_id":"desk"}`), false, true},
		{"one more space", write(`{"host_id": "desk"}`), false, false},
		{"no file any more", func() error { return os.Remove(path) }, false, false},
		{"a directory", func() error { return os.Mkdir(path, 0o700) }, false, false},
	} {
		if err := step.change(); err != nil {
			t.Fatal(step.name, err)
		}
		if step.preview {
			preview = env.Load().Preview()
		}
		if got := preview.Current(path); got != step.want {
			t.Errorf("%s: current is %t, want %t", step.name, got, step.want)
		}
	}
}
