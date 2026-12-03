package hook

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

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
						after: never, logAfter: never, shellTimeout: handTimeout,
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
		after: never, logAfter: never,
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
