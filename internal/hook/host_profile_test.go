package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestHookSharesItsProfileWithSuccessionAndFailureLogging(t *testing.T) {
	for _, tc := range []struct {
		name, setting string
		wantProof     bool
	}{
		{"enabled", "true", true},
		{"non-boolean", `"true"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			defaultToken := filepath.Join(root, "hub.token")
			relocatedToken := filepath.Join(t.TempDir(), "hub.token")
			configPath := filepath.Join(root, "client.json")
			profile := fmt.Sprintf(`{"hub_url":"https://hub.example","token_file":%s,"session_succession":%s}`, quote(relocatedToken), tc.setting)
			if err := os.WriteFile(configPath, []byte(profile), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(relocatedToken, []byte("bound-token\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			env := func(string) string { return "" }
			var reads, requests int
			cfg := hubclient.EnvConfig{
				Getenv: env, DefaultTokenFile: defaultToken,
				ReadFile: func(path string) ([]byte, error) {
					raw, err := os.ReadFile(path)
					if path == configPath {
						reads++
						if reads == 1 && err == nil {
							// The next lookup would move the log and read a different setting.
							err = os.WriteFile(configPath, []byte(`{"session_succession":`+fmt.Sprint(!tc.wantProof)+`}`), 0o600)
						}
					}
					return raw, err
				},
			}
			transport := restoreTransport(func(req *http.Request) (*http.Response, error) {
				requests++
				var session hubclient.SessionRequest
				if err := json.NewDecoder(req.Body).Decode(&session); err != nil {
					return nil, err
				}
				if req.URL.Path != "/v1/sessions" || req.Header.Get("Authorization") != "Bearer bound-token" ||
					session.SuccessionProof != tc.wantProof {
					t.Errorf("registration at %s with proof=%v and expected bearer=%v", req.URL.Path,
						session.SuccessionProof, req.Header.Get("Authorization") == "Bearer bound-token")
				}
				return &http.Response{StatusCode: http.StatusInternalServerError,
					Body: io.NopCloser(strings.NewReader(`{"error":{"code":"internal"}}`))}, nil
			})
			r := Runner{
				ClientName: "claude", EventName: "SessionStart", Getenv: env,
				Stdin: strings.NewReader(`{"session_id":"s","cwd":` + quote(root) + `}`),
				Hub:   &hubclient.Client{Config: cfg, HTTP: &http.Client{Transport: transport}},
				Find:  func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
				after: never, logAfter: never, lockClock: stands, configAfter: never,
			}
			assertAllow(t, ClientClaude, r.Run())
			if reads != 1 || requests != 1 {
				t.Fatalf("config reads=%d, registrations=%d, want one of each", reads, requests)
			}
			if failures, err := ReadRecentFailures(relocatedToken, 10); err != nil || len(failures) != 1 ||
				failures[0].Stage != "session" || failures[0].Error != "hub request failed" {
				t.Fatalf("relocated failure log: %+v, %v", failures, err)
			}
			if failures, err := ReadRecentFailures(defaultToken, 10); err != nil || len(failures) != 0 {
				t.Fatalf("default failure log: %+v, %v", failures, err)
			}
		})
	}
}

// With the default reader, a real regular client.json passes the strict read, so its
// session_succession setting reaches the registration as a succession proof (#583).
func TestHookSendsSuccessionProofFromARegularClientJSON(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "hub.token")
	profile := `{"hub_url":"https://hub.example","session_succession":true}`
	if err := os.WriteFile(filepath.Join(root, "client.json"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("bound-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(string) string { return "" }
	var proofs []bool
	transport := restoreTransport(func(req *http.Request) (*http.Response, error) {
		var session hubclient.SessionRequest
		if err := json.NewDecoder(req.Body).Decode(&session); err != nil {
			return nil, err
		}
		if req.URL.String() != "https://hub.example/v1/sessions" || req.Header.Get("Authorization") != "Bearer bound-token" {
			t.Errorf("registration at %s or with the wrong bearer", req.URL)
		}
		proofs = append(proofs, session.SuccessionProof)
		return &http.Response{StatusCode: http.StatusInternalServerError,
			Body: io.NopCloser(strings.NewReader(`{"error":{"code":"internal"}}`))}, nil
	})
	r := Runner{
		ClientName: "claude", EventName: "SessionStart", Getenv: env,
		Stdin: strings.NewReader(`{"session_id":"s","cwd":` + quote(root) + `}`),
		Hub:   &hubclient.Client{Config: hubclient.EnvConfig{Getenv: env, DefaultTokenFile: token}, HTTP: &http.Client{Transport: transport}},
		Find:  func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
		after: never, logAfter: never, lockClock: stands, configAfter: never,
	}
	assertAllow(t, ClientClaude, r.Run())
	if len(proofs) != 1 || !proofs[0] {
		t.Fatalf("registrations sent proofs %v, want one with a succession proof", proofs)
	}
}

func TestHookUsesOneHubProfileForHostURLAndToken(t *testing.T) {
	root := t.TempDir()
	for _, event := range []struct{ name, payload, route string }{
		{"PreToolUse", editPayload(ClientClaude, root), "/v1/sessions"},
		{"PostToolUse", `{"session_id":"s","cwd":` + quote(root) + `,"tool_name":"Bash","tool_input":{"command":"true"}}`, "/v1/shell/reconcile"},
	} {
		t.Run(event.route, func(t *testing.T) {
			for _, profile := range []struct{ name, fields, host, failure string }{
				{"explicit", `,"host_id":"logical-host"`, "logical-host", failHostMismatch},
				{"legacy", "", "old-host", failHostMismatch},
				{"invalid", `,"host_id":"private host"`, "", hubclient.ErrInvalidHostID.Error()},
			} {
				t.Run(profile.name, func(t *testing.T) {
					var reads, requests int
					env := failureEnv(t)
					cfg := hubclient.EnvConfig{
						Getenv:           func(string) string { return "" },
						DefaultTokenFile: env("IRIS_TOKEN_FILE"),
						ReadFile: func(path string) ([]byte, error) {
							switch filepath.Base(path) {
							case "client.json":
								reads++
								if reads > 1 {
									return []byte(`{"hub_url":"https://changed.example","host_id":"different","token_file":"other.token"}`), nil
								}
								return []byte(`{"hub_url":"https://original.example","token_file":"bound.token"` + profile.fields + `}`), nil
							case "bound.token":
								return []byte("bound-token\n"), nil
							default:
								return nil, os.ErrNotExist
							}
						},
					}
					transport := restoreTransport(func(req *http.Request) (*http.Response, error) {
						requests++
						var got hubclient.SessionRequest
						if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
							t.Errorf("decode session request: %v", err)
						}
						if got.Host != profile.host || req.URL.String() != "https://original.example"+event.route || req.Header.Get("Authorization") != "Bearer bound-token" {
							t.Errorf("host %q or request %v used inconsistent profile", got.Host, req.URL)
						}
						return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"unauthorized","message":"private message","details":{"reason":"host_mismatch","host":"private host"}}}`))}, nil
					})
					r := Runner{
						ClientName: "claude", EventName: event.name, Stdin: strings.NewReader(event.payload), Getenv: env,
						Hub:  &hubclient.Client{Config: cfg, HTTP: &http.Client{Transport: transport}},
						Host: func() string { return "old-host" },
						Find: func(string) (gitinfo.Repo, error) {
							return gitinfo.Repo{Worktree: root, CommonDir: filepath.Join(root, ".git")}, nil
						},
						Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
							return map[string]string{}, nil
						},
						after: never, logAfter: never, lockClock: stands, shellTimeout: handTimeout,
					}
					out := r.Run()
					wantRequests := 0
					if profile.host != "" {
						wantRequests = 1
					}
					if reads != 1 || requests != wantRequests {
						t.Errorf("profile reads %d, requests %d, host %q", reads, requests, profile.host)
					}
					if text := string(out.Stdout); out.Exit != 0 || !strings.Contains(text, "iris doctor") || strings.Contains(text, "private ") || denied(ClientClaude, out) {
						t.Errorf("hook output %+v", out)
					}
					if got := waitForFailure(t, env("IRIS_TOKEN_FILE")); got.Error != profile.failure {
						t.Errorf("failure %q, want %q", got.Error, profile.failure)
					}
				})
			}
		})
	}
}

// A machine name the system cannot give is an error, not an empty host: with no host_id the hook
// registers nothing, still allows, and records why (#583, as binding.New refuses to bind).
func TestHookRefusesToRegisterWithoutAMachineName(t *testing.T) {
	root := t.TempDir()
	original := osHostname
	t.Cleanup(func() { osHostname = original })
	osHostname = func() (string, error) { return "", errors.New("hostname unavailable") }
	requests := 0
	env := failureEnv(t)
	cfg := hubclient.EnvConfig{
		Getenv:           func(string) string { return "" },
		DefaultTokenFile: env("IRIS_TOKEN_FILE"),
		ReadFile: func(path string) ([]byte, error) {
			switch filepath.Base(path) {
			case "client.json":
				return []byte(`{"hub_url":"https://hub.example","token_file":"bound.token"}`), nil
			case "bound.token":
				return []byte("bound-token\n"), nil
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	transport := restoreTransport(func(*http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})
	out := Runner{
		ClientName: "claude", EventName: "PreToolUse", Stdin: strings.NewReader(editPayload(ClientClaude, root)), Getenv: env,
		Hub: &hubclient.Client{Config: cfg, HTTP: &http.Client{Transport: transport}},
		Find: func(string) (gitinfo.Repo, error) {
			return gitinfo.Repo{Worktree: root, CommonDir: filepath.Join(root, ".git")}, nil
		},
		Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
			return map[string]string{}, nil
		},
		after: never, logAfter: never, lockClock: stands, shellTimeout: handTimeout,
	}.Run()
	if requests != 0 {
		t.Fatalf("registered %d times without a machine name", requests)
	}
	if out.Exit != 0 || denied(ClientClaude, out) {
		t.Fatalf("hook output %+v", out)
	}
	// The log keeps the error's type, never its text (D3).
	if got := waitForFailure(t, env("IRIS_TOKEN_FILE")); got.Error != "dependency failure (*errors.errorString)" {
		t.Fatalf("failure %q", got.Error)
	}
}

func TestHookKeepsSessionProofInItsResolvedProfile(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("APPDATA", root)
	env := func(string) string { return "" } // client.json decides the token path
	cfg := hubclient.EnvConfig{Getenv: env}
	defaultToken, _, err := cfg.BaseTokenPath()
	if err != nil {
		t.Fatal(err)
	}
	configFile := filepath.Join(filepath.Dir(defaultToken), "client.json")
	replacement := filepath.Join(filepath.Dir(configFile), "replacement.json")

	type profile struct {
		host, url, token string
		generation       int
	}
	original := profile{"original-host", "https://original.example", "original-token", 3}
	changed := profile{"changed-host", "https://changed.example", "changed-token", 1}
	writeProfile := func(path string, p profile) fileMemory {
		t.Helper()
		dir := filepath.Join(root, p.host)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		token := filepath.Join(dir, "hub.token")
		if err := os.WriteFile(token, []byte(p.token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := hubclient.UpdateConfig(path, hubclient.FileConfig{Hub: p.url, TokenFile: token, HostID: p.host}); err != nil {
			t.Fatal(err)
		}
		mem := fileMemory{dir: filepath.Join(dir, "sessions"), now: time.Now, restrict: config.OwnerOnly}
		mem.Remember("claude", "shell", p.generation)
		return mem
	}
	oldMem, newMem := writeProfile(configFile, original), writeProfile(replacement, changed)

	var configReads, requests int
	cfg.ReadFile = func(path string) ([]byte, error) {
		raw, err := os.ReadFile(path)
		if path == configFile && err == nil {
			configReads++
			if configReads == 1 {
				// Swap the file after the first snapshot has read its bytes and
				// before the shell checks its generation or sends a request.
				if err := os.Rename(replacement, configFile); err != nil {
					return nil, err
				}
			}
		}
		return raw, err
	}
	profiles := []profile{original, changed}
	transport := restoreTransport(func(req *http.Request) (*http.Response, error) {
		if requests >= len(profiles) {
			t.Errorf("unexpected request %s", req.URL.Path)
			return nil, context.Canceled
		}
		want := profiles[requests]
		requests++
		var session hubclient.SessionRequest
		if err := json.NewDecoder(req.Body).Decode(&session); err != nil {
			return nil, err
		}
		if session.Host != want.host || session.Generation != want.generation || req.URL.String() != want.url+"/v1/shell/reconcile" || req.Header.Get("Authorization") != "Bearer "+want.token {
			t.Errorf("request %d selected host %q, generation %d, URL %s or the wrong bearer", requests, session.Host, session.Generation, req.URL)
		}
		body := fmt.Sprintf(`{"session":{"execution_id":"ex_profile","generation":%d}}`, want.generation+1)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	repo := gitinfo.Repo{Worktree: t.TempDir()}
	r := Runner{
		ClientName: "claude", EventName: "PostToolUse", Getenv: env,
		Hub:  &hubclient.Client{Config: cfg, HTTP: &http.Client{Transport: transport}},
		Find: func(string) (gitinfo.Repo, error) { return repo, nil },
		Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
			return map[string]string{}, nil
		},
		after: never, logAfter: never, lockClock: stands, shellTimeout: handTimeout,
	}
	runShell := func() {
		t.Helper()
		r.Stdin = strings.NewReader(`{"session_id":"shell","cwd":` + quote(repo.Worktree) + `,"tool_name":"Bash","tool_input":{"command":"true"}}`)
		assertAllow(t, ClientClaude, r.Run())
	}
	runShell()
	if old, new := oldMem.Recall("claude", "shell"), newMem.Recall("claude", "shell"); old != 4 || new != 1 {
		t.Fatalf("first hook published generation %d in its original profile and %d in the replacement, want 4 and 1", old, new)
	}
	runShell()
	if old, new := oldMem.Recall("claude", "shell"), newMem.Recall("claude", "shell"); old != 4 || new != 2 {
		t.Fatalf("next hook published generation %d in the original profile and %d in the replacement, want 4 and 2", old, new)
	}
	if configReads != 2 || requests != 2 {
		t.Fatalf("config reads %d, requests %d, want one of each per hook", configReads, requests)
	}
}

func TestHookCanConsumeAnExplicitPathWakeWithoutLoadingTheProfile(t *testing.T) {
	payload, session, prompt := queued(t)
	env := failureEnv(t)
	t.Setenv("IRIS_TOKEN_FILE", env("IRIS_TOKEN_FILE"))
	mem := sessionsFor(env)
	writeWake(t, mem, "codex", session, wakeFile(prompt, 0))
	cfg := hubclient.EnvConfig{ReadFile: func(path string) ([]byte, error) {
		t.Errorf("wake consumption tried to read %s", filepath.Base(path))
		return nil, os.ErrNotExist
	}}
	transport := restoreTransport(func(req *http.Request) (*http.Response, error) {
		t.Errorf("hook attempted %s after failed repo discovery", req.URL.Path)
		return nil, context.Canceled
	})
	r := Runner{
		ClientName: "codex", EventName: "UserPromptSubmit", Stdin: bytes.NewReader(payload), Getenv: env,
		Hub:   &hubclient.Client{Config: cfg, HTTP: &http.Client{Transport: transport}},
		Find:  func(string) (gitinfo.Repo, error) { return gitinfo.Repo{}, errors.New("repo discovery failed") },
		after: never, logAfter: never, lockClock: stands,
	}
	assertAllow(t, ClientCodex, r.Run())
	if got := newestAttempt(wakeOf(t, mem, session))["consumed_ms"]; got == nil {
		t.Fatal("the wake was left unconsumed after the hook ran")
	}
}

func TestNoNetworkCanarySkipsTheHubProfile(t *testing.T) {
	const nonce = "ac14bedfa8c82c12"
	env := failureEnv(t)
	cfg := hubclient.EnvConfig{Getenv: env, ReadFile: func(path string) ([]byte, error) {
		t.Errorf("canary tried to read %s", filepath.Base(path))
		return nil, os.ErrNotExist
	}}
	transport := restoreTransport(func(req *http.Request) (*http.Response, error) {
		t.Errorf("canary attempted %s", req.URL.Path)
		return nil, context.Canceled
	})
	r := Runner{
		ClientName: "claude", EventName: "SessionStart",
		Stdin: strings.NewReader(`{"session_id":"` + CanarySession + `","cwd":"/outside"}`),
		Getenv: func(key string) string {
			if key == CanaryNonce {
				return nonce
			}
			return env(key)
		},
		Hub:   &hubclient.Client{Config: cfg, HTTP: &http.Client{Transport: transport}},
		Find:  func(string) (gitinfo.Repo, error) { return gitinfo.Repo{}, gitinfo.ErrNotRepo },
		after: never, logAfter: never, lockClock: stands,
	}
	out := r.Run()
	assertAllow(t, ClientClaude, out)
	if got := string(out.Stderr); got != "iris: canary "+nonce+"\n" {
		t.Fatalf("receipt %q", got)
	}
}

func TestCredentialRefusalDoesNotRecheckOrPublishLocalProof(t *testing.T) {
	for _, mode := range []string{"first request", "proofless retry"} {
		t.Run(mode, func(t *testing.T) {
			const generation = 4
			env := failureEnv(t)
			mem := sessionsFor(env)
			mem.Remember("claude", "s1", generation)
			prefix := mem.name("claude", "s1")
			ended := endedMarkerPath(prefix)
			root := gitRepo(t)
			wantRequests := 1
			if mode == "proofless retry" {
				wantRequests = 2
			}
			var attempts int
			transport := restoreTransport(func(req *http.Request) (*http.Response, error) {
				attempts++
				if req.URL.Path != "/v1/sessions" {
					t.Errorf("unexpected request %s", req.URL.Path)
				}
				if attempts < wantRequests {
					const lost = `{"error":{"code":"lost","details":{"highest_generation":4}}}`
					return &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(lost))}, nil
				}
				if err := os.WriteFile(ended, []byte("damaged concurrently"), 0o600); err != nil {
					t.Errorf("write concurrent end marker: %v", err)
				}
				const denied = `{"error":{"code":"unauthorized","details":{"reason":"host_binding_required"}}}`
				return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(denied))}, nil
			})
			r := Runner{
				ClientName: "claude", EventName: "PreToolUse", Stdin: strings.NewReader(editPayload(ClientClaude, root)),
				Getenv: env, Hub: &hubclient.Client{Config: hubURL("http://127.0.0.1:1"), HTTP: &http.Client{Transport: transport}},
				Memory: mem, after: never, logAfter: never,
			}
			out := r.Run()
			if attempts != wantRequests || out.Exit != 0 || !strings.Contains(string(out.Stdout), "iris doctor") || denied(ClientClaude, out) {
				t.Fatalf("requests %d, want %d, output %+v", attempts, wantRequests, out)
			}
			if got := waitForFailure(t, env("IRIS_TOKEN_FILE")); got.Error != failHostBindingRequired {
				t.Errorf("failure %q, want %q", got.Error, failHostBindingRequired)
			}
			if got, err := readGeneration(prefix); got != generation || err != nil {
				t.Errorf("generation changed to %d: %v", got, err)
			}
			if got, err := os.ReadFile(ended); string(got) != "damaged concurrently" || err != nil {
				t.Errorf("end marker changed to %q: %v", got, err)
			}
		})
	}
}

// A run whose hub carries no environment profile still reads client.json once (#583). Its
// session files, Antigravity and Grok token paths and hub URL all come from that one snapshot,
// so a client.json replaced during the run moves none of them.
func TestARunWithoutAHubProfileReadsTheEnvironmentOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		hub  Hub
	}{
		{"no hub client", nil},
		{"a hub client with its own configuration", &hubclient.Client{Config: hubURL("http://127.0.0.1:1")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			token := filepath.Join(dir, "hub.token")
			clientJSON := filepath.Join(dir, "client.json")
			if err := os.WriteFile(clientJSON, []byte(`{"hub_url":"https://first.example"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			reads := map[string]int{}
			r := Runner{Hub: tc.hub, Getenv: func(key string) string {
				reads[key]++
				if key == "IRIS_TOKEN_FILE" {
					return token
				}
				return ""
			}}.withHubProfile()
			if r.Hub != tc.hub {
				t.Fatalf("a hub without an environment profile was replaced: %#v", r.Hub)
			}
			for i := range 2 {
				m, ok := r.memory().(fileMemory)
				path, err := r.tokenPath()
				grok, grokErr := grokPIDDirectoryFor(r.tokenPath())
				if !ok || m.dir != filepath.Join(dir, "sessions") || path != token || err != nil ||
					r.antigravityTokenPath() != token || grok != filepath.Join(dir, grokPIDDirName) || grokErr != nil ||
					r.hubURL() != "https://first.example" {
					t.Fatalf("pass %d: memory %#v, token %q %v, grok %q %v, hub %q", i, r.memory(), path, err, grok, grokErr, r.hubURL())
				}
				if err := os.WriteFile(clientJSON, []byte(`{"hub_url":"https://second.example"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if reads["IRIS_TOKEN_FILE"] != 1 || reads["IRIS_HUB_URL"] != 1 {
				t.Fatalf("environment reads %v, want one of each", reads)
			}
		})
	}
}
