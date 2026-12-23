package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// Another process may change client.json while setup waits for an answer. Setup compares the file
// itself with the one it read for the plan, so it writes nothing, starts nothing and leaves the
// other process's file exactly as it is, whatever changed (#643).
func TestSetupStopsWhenClientJSONChangesDuringThePrompt(t *testing.T) {
	const saved = `{"hub_url":"https://hub.example","host_id":"previewed"}`
	for _, tc := range []struct {
		name          string
		before, after string // after "" deletes the file
		env           map[string]string
		args          []string
	}{
		{name: "host ID", before: saved, after: `{"hub_url":"https://hub.example","host_id":"concurrent"}`, args: []string{"--host-id", "proposed"}},
		{name: "the approved host ID", before: saved, after: `{"hub_url":"https://hub.example","host_id":"proposed"}`, args: []string{"--host-id", "proposed"}},
		{name: "host ID on a local hub", before: `{"hub_url":"http://127.0.0.1:9983"}`, after: `{"hub_url":"http://127.0.0.1:9983","host_id":"concurrent"}`},
		{name: "token path", before: saved, after: `{"hub_url":"https://hub.example","host_id":"previewed","token_file":"other.token"}`},
		{name: "hub", before: saved, after: `{"hub_url":"https://other.example","host_id":"previewed"}`},
		{
			name: "hub hidden by IRIS_HUB_URL", before: saved, after: `{"hub_url":"https://other.example","host_id":"previewed"}`,
			env: map[string]string{"IRIS_HUB_URL": "https://env.example"},
		},
		{
			name: "token path hidden by IRIS_TOKEN_FILE", before: saved, after: `{"hub_url":"https://hub.example","host_id":"previewed","token_file":"other.token"}`,
			env: map[string]string{"IRIS_TOKEN_FILE": "hub.token"},
		},
		{name: "deleted file that resolved to the defaults", before: `{"session_succession":true}`, args: []string{"--hub", "https://hub.example"}},
		{name: "truncated JSON", before: saved, after: `{"hub_url":"https://hub.example","host_`},
		{name: "invalid host ID", before: saved, after: `{"hub_url":"https://hub.example","host_id":"two words"}`},
		{name: "wrong type that falls back to the same path", before: saved, after: `{"hub_url":"https://hub.example","host_id":"previewed","token_file":[]}`, args: []string{"--hub", "https://hub.example"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serviceSandbox(t)
			home := t.TempDir()
			token := filepath.Join(home, "hub.token")
			path := filepath.Join(home, "client.json")
			if err := os.WriteFile(path, []byte(tc.before), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			prompts := 0
			code := setup(tc.args, setupEnv{
				in: strings.NewReader("y\ny\n"), errw: &out, tokenFile: token,
				out: setupPromptWriter{Writer: &out, onPrompt: func() {
					prompts++
					if tc.after == "" {
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
						return
					}
					if err := os.WriteFile(path, []byte(tc.after), 0o600); err != nil {
						t.Fatal(err)
					}
				}},
				getenv: func(key string) string {
					if v := tc.env[key]; key == "IRIS_TOKEN_FILE" && v != "" {
						return filepath.Join(home, v)
					}
					return tc.env[key]
				},
				detect: func(func(string) (string, error)) []string { return nil },
				installService: func(serviceSettings) error {
					t.Error("setup started the service after the configuration changed")
					return nil
				},
				runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
					t.Error("setup went on to doctor after the configuration changed")
					return doctor.Result{HubUp: true, TokenOK: true}, nil
				},
			})
			if code != 1 || prompts != 1 || !strings.Contains(out.String(), "client.json changed while setup was waiting for confirmation. Run iris setup again to review the current settings.") {
				t.Fatalf("setup returned %d after %d prompts:\n%s", code, prompts, out.String())
			}
			raw, err := os.ReadFile(path)
			if tc.after == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("setup recreated the deleted file: %s (%v)", raw, err)
				}
			} else if err != nil || string(raw) != tc.after {
				t.Fatalf("setup overwrote the other process's file: %s (%v)", raw, err)
			}
		})
	}
}

// The cutover advice is for a change of identity. Without a saved host_id the clients already use
// the OS hostname, so saving that name changes nothing, and neither does repeating a saved ID. An
// unknown hostname counts as a change.
func TestSetupExplainsTheCutoverOnlyWhenTheHostIDChanges(t *testing.T) {
	const ready = "Have the matching token ready before saving. Hooks use the new ID on the next invocation. Running iris mcp and iris watch switch IDs when they restart."
	const sessions = "Handle this host's mail before saving, and start fresh client sessions afterwards. A session resumed across the change keeps any session proof it saved under the old ID, and the hub then refuses its hooks unless the new ID already has that session at the same or a later generation. One that saved none registers under the new ID as a new session."
	for _, tc := range []struct {
		name, saved string
		hostErr     error
		cutover     bool
		replaces    string
	}{
		{name: "first saved ID is the OS hostname"},
		{name: "first saved ID is unlike the unknown hostname", hostErr: errors.New("no hostname"), cutover: true},
		{name: "same saved ID", saved: "desk"},
		{name: "another saved ID", saved: "old-desk", cutover: true, replaces: "This replaces host_id old-desk."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			token := filepath.Join(home, "hub.token")
			if tc.saved != "" {
				if err := hubclient.UpdateConfig(filepath.Join(home, "client.json"), hubclient.FileConfig{Hub: "https://hub.example", TokenFile: token, HostID: tc.saved}); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			code := setup([]string{"--hub", "https://hub.example", "--host-id", "desk"}, setupEnv{
				in: strings.NewReader("n\n"), out: &out, errw: &out, tokenFile: token,
				getenv: func(string) string { return "" },
				hostname: func() (string, error) {
					if tc.hostErr != nil {
						return "", tc.hostErr
					}
					return "desk", nil
				},
				detect: func(func(string) (string, error)) []string { return nil },
			})
			printed := out.String()
			if code != 0 || !strings.Contains(printed, "Host ID: desk (saved as host_id") ||
				strings.Contains(printed, ready) != tc.cutover || strings.Contains(printed, sessions) != tc.cutover ||
				strings.Contains(printed, "This replaces host_id") != (tc.replaces != "") || !strings.Contains(printed, tc.replaces) {
				t.Fatalf("setup returned %d, want cutover advice %v:\n%s", code, tc.cutover, printed)
			}
		})
	}
}

// IRIS_TOKEN_FILE can be relative, while the service plan is absolute. The token file of this hub is
// gone, so only the absolute paths show that the service and the client name one file.
func TestSetupWarnsAboutASharedOwnerTokenAtARelativePath(t *testing.T) {
	serviceSandbox(t)
	usedHub(t)
	t.Chdir(t.TempDir())
	var out bytes.Buffer
	code := setup([]string{"--hub", "http://127.0.0.1:9983", "--host-id", "desk"}, setupEnv{
		in: strings.NewReader("n\n"), out: &out, errw: &out,
		getenv: func(key string) string {
			if key == "IRIS_TOKEN_FILE" {
				return "hub.token"
			}
			return ""
		},
		detect: func(func(string) (string, error)) []string { return nil },
	})
	if code != 0 || !strings.Contains(out.String(), "Warning: the local service reads its owner token from the client token file hub.token.") {
		t.Fatalf("setup returned %d without the shared-file warning:\n%s", code, out.String())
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
