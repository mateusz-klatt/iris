package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/doctor"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

// The token command runs in the hub's shell, not the client's, so setup quotes it for no shell.
// An ID that any shell would need quoted is shown on its own line instead of in a command.
// Default zsh expands a word that starts with = to a command path, so =ls is not safe either.
func TestSetupLeavesQuotingAHostIDToTheHubShell(t *testing.T) {
	for _, tc := range []struct{ id, goos string }{
		{"Desk'$(echo);&’#", "linux"}, {"Desk'$(echo);&’#", "windows"}, {"=ls", "linux"},
	} {
		id, goos := tc.id, tc.goos
		t.Run(goos+" "+id, func(t *testing.T) {
			home := t.TempDir()
			var out bytes.Buffer
			code := setup([]string{"--hub", "https://hub.example", "--host-id", id}, setupEnv{
				in: strings.NewReader("n\n"), out: &out, errw: &out,
				getenv: func(string) string { return "" }, tokenFile: filepath.Join(home, "hub.token"),
				layout: integrate.Layout{Home: home, GOOS: goos},
				detect: func(func(string) (string, error)) []string { return nil },
			})
			printed := out.String()
			want := "Host ID (saved as host_id):\n" + id + "\nThe hub needs a token bound to it: iris token add --host-id ID NAME, with this ID quoted for the hub's shell.\n"
			if code != 0 || !strings.Contains(printed, want) || strings.Contains(printed, "--host-id '") || strings.Contains(printed, "--host-id "+id) {
				t.Fatalf("setup returned %d and did not display %q alone:\n%s", code, want, printed)
			}
		})
	}
}

type setupPromptWriter struct {
	io.Writer
	onPrompt func()
}

func (w setupPromptWriter) Write(data []byte) (int, error) {
	if string(data) == "Proceed? [y/N] " {
		w.onPrompt()
	}
	return w.Writer.Write(data)
}

func TestSetupReconfirmsAChangedHostID(t *testing.T) {
	for _, tc := range []struct {
		name, hub, nextAnswer, wantID string
	}{
		{"decline the new preview", "http://127.0.0.1:9983", "n", "concurrent"},
		{"approve the new preview", "https://hub.example", "yes", "proposed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serviceSandbox(t)
			home := t.TempDir()
			token := filepath.Join(home, "hub.token")
			path := filepath.Join(home, "client.json")
			if err := hubclient.UpdateConfig(path, hubclient.FileConfig{Hub: tc.hub, HostID: "previewed"}); err != nil {
				t.Fatal(err)
			}
			cfg := hubclient.EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: token}
			saved := func() string {
				t.Helper()
				host, err := cfg.Load().EffectiveHost(nil)
				if err != nil {
					t.Fatal(err)
				}
				return host
			}
			var out bytes.Buffer
			prompts, doctorCalls := 0, 0
			code := setup([]string{"--host-id", "proposed"}, setupEnv{
				in: strings.NewReader("y\n" + tc.nextAnswer + "\n"), errw: &out,
				out: setupPromptWriter{Writer: &out, onPrompt: func() {
					prompts++
					if prompts == 1 {
						err := hubclient.UpdateConfig(path, hubclient.FileConfig{Hub: tc.hub, HostID: "concurrent"})
						if err != nil {
							t.Fatal(err)
						}
					}
					if got := saved(); got != "concurrent" {
						t.Fatalf("saved ID before the user answered prompt %d: %q", prompts, got)
					}
				}},
				getenv: cfg.Getenv, tokenFile: token,
				detect: func(func(string) (string, error)) []string { return nil },
				installService: func(serviceSettings) error {
					t.Fatal("declining a changed ID started the service")
					return nil
				},
				runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
					doctorCalls++
					return doctor.Result{HubUp: true, TokenOK: true}, nil
				},
			})
			wantDoctor := 0
			if tc.nextAnswer == "yes" {
				wantDoctor = 1
			}
			printed := out.String()
			if code != 0 || prompts != 2 || doctorCalls != wantDoctor || saved() != tc.wantID ||
				!strings.Contains(printed, "This replaces host_id previewed.") ||
				!strings.Contains(printed, "This replaces host_id concurrent.") ||
				!strings.Contains(printed, "Have the matching token ready before saving. Hooks use the new ID on the next invocation. Running iris mcp and iris watch switch IDs when they restart.") ||
				!strings.Contains(printed, "Handle this host's mail before saving, and start fresh client sessions afterwards. A session resumed across the change keeps any session proof it saved under the old ID, and the hub then refuses its hooks. One that saved none registers under the new ID as a new session.") {
				t.Fatalf("setup returned %d, prompts=%d, doctor calls=%d, saved host=%q:\n%s", code, prompts, doctorCalls, saved(), printed)
			}
		})
	}
}

// A concurrent writer that saves the very ID the user approved leaves nothing new to confirm,
// unless it also changed the connection settings that setup resolved before the prompt. Then
// writing the previewed token path would pair the approved ID with a bearer nobody chose for it,
// so setup stops and leaves the writer's settings in place.
func TestSetupDoesNotReconfirmTheApprovedHostID(t *testing.T) {
	for _, tc := range []struct {
		name, hub, token string
		changed          bool
	}{
		{"same connection settings", "https://hub.example", "", false},
		{"another token path", "https://hub.example", "other.token", true},
		{"another hub", "https://other.example", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			token := filepath.Join(home, "hub.token")
			path := filepath.Join(home, "client.json")
			if err := hubclient.UpdateConfig(path, hubclient.FileConfig{Hub: "https://hub.example", HostID: "previewed"}); err != nil {
				t.Fatal(err)
			}
			cfg := hubclient.EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: token}
			var out bytes.Buffer
			prompts, doctorCalls := 0, 0
			code := setup([]string{"--host-id", "proposed"}, setupEnv{
				in: strings.NewReader("y\n"), errw: &out,
				out: setupPromptWriter{Writer: &out, onPrompt: func() {
					prompts++
					if err := hubclient.UpdateConfig(path, hubclient.FileConfig{Hub: tc.hub, HostID: "proposed", TokenFile: tc.token}); err != nil {
						t.Fatal(err)
					}
				}},
				getenv: cfg.Getenv, tokenFile: token,
				detect: func(func(string) (string, error)) []string { return nil },
				runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
					doctorCalls++
					return doctor.Result{HubUp: true, TokenOK: true}, nil
				},
			})
			loaded := cfg.Load()
			host, err := loaded.EffectiveHost(nil)
			printed := out.String()
			wantCode, wantDoctor, wantToken := 0, 1, token
			if tc.changed {
				wantCode, wantDoctor = 1, 0
				if tc.token != "" {
					wantToken = filepath.Join(home, tc.token)
				}
			}
			stopped := strings.Contains(printed, "client.json changed while setup was waiting for confirmation. Run iris setup again to review the current settings.")
			if code != wantCode || prompts != 1 || doctorCalls != wantDoctor || err != nil || host != "proposed" ||
				loaded.TokenFile != wantToken || loaded.HubURL() != tc.hub || stopped != tc.changed ||
				strings.Contains(printed, "saved host_id changed while setup was waiting") {
				t.Fatalf("setup returned %d, prompts=%d, doctor calls=%d, saved host=%q (%v), token=%q, hub=%q:\n%s",
					code, prompts, doctorCalls, host, err, loaded.TokenFile, loaded.HubURL(), printed)
			}
		})
	}
}

// A writer that changes only the token path or the saved hub during the prompt leaves host_id
// alone. Setup compares the whole preview under the config lock, so it writes nothing then, with
// or without --host-id, instead of restoring the settings it showed.
func TestSetupStopsWhenOnlyTheConnectionChangesDuringThePrompt(t *testing.T) {
	for _, tc := range []struct {
		name, hub, token string
		args             []string
	}{
		{"token path with --host-id", "https://hub.example", "other.token", []string{"--host-id", "proposed"}},
		{"hub with --host-id", "https://other.example", "", []string{"--host-id", "proposed"}},
		{"token path without --host-id", "https://hub.example", "other.token", nil},
		{"hub without --host-id", "https://other.example", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			token := filepath.Join(home, "hub.token")
			path := filepath.Join(home, "client.json")
			if err := hubclient.UpdateConfig(path, hubclient.FileConfig{Hub: "https://hub.example", HostID: "previewed"}); err != nil {
				t.Fatal(err)
			}
			cfg := hubclient.EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: token}
			var out bytes.Buffer
			doctorCalls := 0
			code := setup(tc.args, setupEnv{
				in: strings.NewReader("y\n"), errw: &out,
				out: setupPromptWriter{Writer: &out, onPrompt: func() {
					if err := hubclient.UpdateConfig(path, hubclient.FileConfig{Hub: tc.hub, HostID: "previewed", TokenFile: tc.token}); err != nil {
						t.Fatal(err)
					}
				}},
				getenv: cfg.Getenv, tokenFile: token,
				detect: func(func(string) (string, error)) []string { return nil },
				runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
					doctorCalls++
					return doctor.Result{HubUp: true, TokenOK: true}, nil
				},
			})
			loaded := cfg.Load()
			host, err := loaded.EffectiveHost(nil)
			wantToken := token
			if tc.token != "" {
				wantToken = filepath.Join(home, tc.token)
			}
			printed := out.String()
			if code != 1 || doctorCalls != 0 || err != nil || host != "previewed" || loaded.TokenFile != wantToken || loaded.HubURL() != tc.hub ||
				!strings.Contains(printed, "client.json changed while setup was waiting for confirmation. Run iris setup again to review the current settings.") {
				t.Fatalf("setup returned %d, doctor calls=%d, saved host=%q (%v), token=%q, hub=%q:\n%s",
					code, doctorCalls, host, err, loaded.TokenFile, loaded.HubURL(), printed)
			}
		})
	}
}

func TestSetupEnrollmentPreservesUnknownClientSettings(t *testing.T) {
	home := t.TempDir()
	token := filepath.Join(home, "hub.token")
	path := filepath.Join(home, "client.json")
	const future = `{"nested":[false,null,{"large":9007199254740993}]}`
	profile := `{"hub_url":"https://old.example","host_id":"old","token_file":"hub.token","session_succession":false,"SESSION_SUCCESSION":true,"future_setting":` + future + `,"Future-Flag":null}`
	if err := os.WriteFile(path, []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := setup([]string{"--yes", "--hub", "https://hub.example", "--host-id", "new"}, setupEnv{
		out: &out, errw: &out, getenv: func(string) string { return "" }, tokenFile: token,
		detect: func(func(string) (string, error)) []string { return nil },
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
	})
	if code != 0 {
		t.Fatalf("setup returned %d:\n%s", code, out.String())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"hub_url": `"https://hub.example"`, "host_id": `"new"`, "session_succession": "false",
		"SESSION_SUCCESSION": "true", "future_setting": future, "Future-Flag": "null",
	} {
		var compact bytes.Buffer
		if err := json.Compact(&compact, fields[key]); err != nil || compact.String() != want {
			t.Errorf("%s = %s (%v), want %s", key, fields[key], err, want)
		}
	}
	var gotToken string
	if err := json.Unmarshal(fields["token_file"], &gotToken); err != nil || gotToken != token {
		t.Errorf("token path = %q (%v), want %q", gotToken, err, token)
	}
}

// A loopback setup can leave the service reading its owner token from the client token file.
// Enrolling a host ID, new or already saved, needs a host token at the client path, which the
// service would read as its owner token on its next restart. Setup warns until the service has
// its own owner file (ADR 040). After that migration, enrollment keeps the service on the owner file and the
// client on its own path.
func TestSetupWarnsWhenTheHostTokenWouldReplaceTheOwnerToken(t *testing.T) {
	const warning = "Warning: the local service reads its owner token from the client token file"
	for _, tc := range []struct {
		name string
		// owner prepares the service's saved owner path. Empty means no saved service.
		owner func(t *testing.T, client, dir string) string
		warn  bool
		// saved is a host_id already in client.json before setup runs.
		saved string
	}{
		{"new service on the client file", func(*testing.T, string, string) string { return "" }, true, ""},
		{"saved service on the client file", func(_ *testing.T, client, _ string) string { return client }, true, ""},
		{"same ID on the client file", func(_ *testing.T, client, _ string) string { return client }, true, "desk"},
		{"owner file linked to the client file", func(t *testing.T, client, dir string) string {
			owner := filepath.Join(dir, "owner.token")
			if err := os.Link(client, owner); err != nil {
				t.Fatal(err)
			}
			return owner
		}, true, ""},
		{"separate owner file", func(t *testing.T, _, dir string) string {
			owner := filepath.Join(dir, "owner.token")
			if err := os.WriteFile(owner, []byte("owner-secret\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return owner
		}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serviceSandbox(t)
			home := t.TempDir()
			client := filepath.Join(home, "hub.token")
			if err := os.WriteFile(client, []byte("owner-secret\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			owner := tc.owner(t, client, t.TempDir())
			if owner != "" {
				err := saveServiceSettings(serviceSettings{Listen: "127.0.0.1:9983", TokenFile: owner, Database: filepath.Join(home, "iris.db")})
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.saved != "" {
				err := hubclient.UpdateConfig(filepath.Join(home, "client.json"), hubclient.FileConfig{Hub: "http://127.0.0.1:9983", TokenFile: client, HostID: tc.saved})
				if err != nil {
					t.Fatal(err)
				}
			}
			cfg := hubclient.EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: client}
			var out bytes.Buffer
			var installed serviceSettings
			code := setup([]string{"--yes", "--hub", "http://127.0.0.1:9983", "--host-id", "desk"}, setupEnv{
				out: &out, errw: &out, getenv: cfg.Getenv, tokenFile: client,
				detect: func(func(string) (string, error)) []string { return nil },
				installService: func(s serviceSettings) error {
					installed = s
					return nil
				},
				runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
					return doctor.Result{HubUp: true, TokenOK: true}, nil
				},
			})
			loaded := cfg.Load()
			host, err := loaded.EffectiveHost(nil)
			printed := out.String()
			wantService := owner
			if owner == "" {
				wantService = client
			}
			if code != 0 || err != nil || host != "desk" || loaded.TokenFile != client ||
				installed.TokenFile != wantService || strings.Contains(printed, warning) != tc.warn {
				t.Fatalf("setup returned %d, host=%q (%v), client token=%q, service token=%q, warned=%v:\n%s",
					code, host, err, loaded.TokenFile, installed.TokenFile, strings.Contains(printed, warning), printed)
			}
		})
	}
}
