package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestCapturedEditsAgainstRealHub(t *testing.T) {
	// Every client has a captured edit fixture; no synthetic tool payload is needed.
	cases := []struct {
		client               Client
		fixture, event, path string
	}{
		{ClientClaude, "claude/PreToolUse-write.json", "PreToolUse", "allowed.txt"},
		{ClientCodex, "codex/PreToolUse-apply_patch.json", "PreToolUse", "allowed.txt"},
		{ClientCopilot, "copilot/preToolUse-apply_patch.json", "preToolUse", "allowed.txt"},
		{ClientCursor, "cursor/preToolUse.json", "preToolUse", "fixtures/deny-target.txt"},
		{ClientAntigravity, "antigravity/pre_tool_use.json", "pre_tool_use", "test_edit.txt"},
		{ClientGrok, "grok/PreToolUse.json", "PreToolUse", "note.txt"},
		{ClientKimi, "kimi/pre_tool_use_write_denied.json", "PreToolUse", "deny-me.txt"},
	}
	for _, tc := range cases {
		t.Run(string(tc.client), func(t *testing.T) {
			for _, conflict := range []bool{true, false} {
				name := "unclaimed"
				if conflict {
					name = "conflict"
				}
				t.Run(name, func(t *testing.T) {
					root := t.TempDir()
					cmd := exec.Command("git", "init", "--initial-branch=main", root)
					if output, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("git init: %v: %s", err, output)
					}
					target := filepath.Join(root, filepath.FromSlash(tc.path))
					if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(target, []byte("before\n"), 0600); err != nil {
						t.Fatal(err)
					}
					raw, err := os.ReadFile(filepath.Join("testdata", tc.fixture))
					if err != nil {
						t.Fatal(err)
					}
					captured, err := Decode(tc.client, tc.event, raw)
					if err != nil {
						t.Fatal(err)
					}
					var payload any
					if err = json.Unmarshal(raw, &payload); err != nil {
						t.Fatal(err)
					}
					payload = rewriteCapturedPaths(payload, captured.CWD, filepath.ToSlash(root))
					raw, err = json.Marshal(payload)
					if err != nil {
						t.Fatal(err)
					}

					database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = database.Close() }()
					server := httptest.NewUnstartedServer(nil)
					server.Config.Handler = hub.New(database, "secret", []string{server.Listener.Addr().String()})
					server.Start()
					defer server.Close()
					token := tokenFile(t)
					getenv := func(key string) string {
						switch key {
						case "IRIS_TOKEN_FILE":
							return token
						case "IRIS_HUB_URL":
							return server.URL
						}
						return ""
					}
					client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: getenv}}
					// Setup against the real hub is not timed. The test binary's own timeout bounds a hang.
					ctx := context.Background()
					otherClient := "codex"
					if tc.client == ClientCodex {
						otherClient = "claude"
					}
					holder, err := client.RegisterSession(ctx, hubclient.SessionRequest{Client: otherClient, SessionID: "holder", Host: "testhost", CWD: root, Worktree: root, Source: "hook"})
					if err != nil {
						t.Fatal(err)
					}
					if conflict {
						if err = client.Do(ctx, "POST", "/v1/claims", map[string]any{"execution_id": holder.ExecutionID, "generation": holder.Generation, "key": "hold", "kind": "exact", "path": tc.path}, nil); err != nil {
							t.Fatal(err)
						}
					}

					out := (Runner{ClientName: string(tc.client), EventName: tc.event, Stdin: bytes.NewReader(raw), Getenv: getenv, Hub: client, Host: func() string { return "testhost" }, Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil }, after: never, logAfter: never, lockClock: stands}).Run()
					var listed struct {
						Claims []struct{ Path, Kind, Origin, Holder string }
					}
					if err = client.Do(ctx, "GET", "/v1/claims?repository_id="+url.QueryEscape(holder.RepositoryID), nil, &listed); err != nil {
						t.Fatal(err)
					}
					if len(listed.Claims) != 1 {
						t.Fatalf("claims after hook: %+v; stdout=%s stderr=%s", listed, out.Stdout, out.Stderr)
					}
					claim := listed.Claims[0]
					if claim.Path != tc.path || claim.Kind != "exact" {
						t.Fatal(claim)
					}
					if conflict {
						assertRealDeny(t, tc.client, out, tc.path, holder.Agent.Name)
						if claim.Origin != "explicit" || claim.Holder != holder.Agent.Name {
							t.Fatalf("conflict created an auto claim: %+v", claim)
						}
					} else {
						assertAllow(t, tc.client, out)
						if len(out.Stderr) != 0 {
							t.Fatalf("successful hook stderr: %s", out.Stderr)
						}
						if claim.Origin != "auto" || claim.Holder == holder.Agent.Name {
							t.Fatalf("edit did not take its own auto claim: %+v", claim)
						}
					}
					failures, err := ReadRecentFailures(token, 20)
					if err != nil || len(failures) != 0 {
						t.Fatalf("successful hook logged failures: %+v %v", failures, err)
					}
				})
			}
		})
	}
}

func TestHookChecksLiteralBracketedPathsAgainstRealHub(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "init", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = hub.New(database, "secret", []string{server.Listener.Addr().String()})
	server.Start()
	defer server.Close()
	client := &hubclient.Client{Config: hubURL(server.URL)}
	ctx := t.Context()
	holder, err := client.RegisterSession(ctx, hubclient.SessionRequest{
		Client: "claude", SessionID: "holder", Host: "testhost", CWD: root, Worktree: root, Source: "hook",
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, kind := range map[string]string{"app": "prefix", "held.txt": "exact"} {
		if err := client.Do(ctx, "POST", "/v1/claims", map[string]any{
			"execution_id": holder.ExecutionID, "generation": holder.Generation, "key": path, "kind": kind, "path": path,
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name, conflict string
		paths          []string
	}{
		{"prefix", "app/[slug]/page.tsx", []string{"app/[slug]/page.tsx"}},
		{"multi-file", "held.txt", []string{"routes/[id].tsx", "held.txt"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			patch := "*** Begin Patch\n"
			for _, path := range test.paths {
				patch += "*** Add File: " + path + "\n+ok\n"
			}
			body, err := json.Marshal(map[string]any{
				"session_id": "editor", "cwd": root, "tool_name": "apply_patch", "tool_use_id": test.name,
				"tool_input": map[string]string{"command": patch + "*** End Patch"},
			})
			if err != nil {
				t.Fatal(err)
			}
			out := (Runner{
				ClientName: "codex", EventName: "PreToolUse", Stdin: bytes.NewReader(body),
				Getenv: func(string) string { return "" }, Hub: client, Host: func() string { return "testhost" },
				Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil }, after: never, logAfter: never, lockClock: stands,
			}).Run()
			assertRealDeny(t, ClientCodex, out, test.conflict, holder.Agent.Name)
		})
	}
	var listed struct{ Claims []hubclient.Claim }
	if err := client.Do(ctx, "GET", "/v1/claims?repository_id="+url.QueryEscape(holder.RepositoryID), nil, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Claims) != 2 {
		t.Fatalf("a refused edit took a claim: %+v", listed.Claims)
	}
}

func TestEditPathsAllowColonAfterNonDriveCharacter(t *testing.T) {
	// On POSIX, drive-like prefixes are ordinary relative directory names, so C:/outside
	// joins to the subdirectory cwd alongside 1:/edit and ?:/edit.
	paths, skipped := repoPaths("/worktree", "/worktree/nested", []string{"1:/edit", "?:/edit", "C:/outside"})
	if len(skipped) != 0 || len(paths) != 3 || paths[0] != "nested/1:/edit" || paths[1] != "nested/?:/edit" || paths[2] != "nested/C:/outside" {
		t.Fatalf("POSIX relative edit paths: %q skipped=%+v", paths, skipped)
	}
	// On Windows, C:/outside is on drive C: and escapes a worktree on drive D:.
	winPaths, winSkipped := repoPaths(`D:\worktree`, `D:\worktree\nested`, []string{"C:/outside", `sub\edit.go`})
	if len(winPaths) != 1 || winPaths[0] != "nested/sub/edit.go" || len(winSkipped) != 1 || winSkipped["C:/outside"] != EscapedEditPath {
		t.Fatalf("Windows edit paths: %q skipped=%+v", winPaths, winSkipped)
	}
}

func TestTouchRetryKeysAreNamespacedPerConversation(t *testing.T) {
	cases := []struct {
		client                Client
		fixture, event, field string
		call, path            string
	}{
		{client: ClientAntigravity, fixture: "antigravity/pre_tool_use.json", event: "pre_tool_use", field: "conversationId", call: "3", path: "test_edit.txt"},
		{client: ClientKimi, fixture: "kimi/pre_tool_use_write_denied.json", event: "PreToolUse", field: "session_id", call: "Write_0_a89dd82f", path: "deny-me.txt"},
	}
	for _, tc := range cases {
		t.Run(string(tc.client), func(t *testing.T) {
			root := t.TempDir()
			cmd := exec.Command("git", "init", "--initial-branch=main", root)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git init: %v: %s", err, output)
			}
			if err := os.WriteFile(filepath.Join(root, tc.path), []byte("before\n"), 0600); err != nil {
				t.Fatal(err)
			}
			capturedRaw, err := os.ReadFile(filepath.Join("testdata", tc.fixture))
			if err != nil {
				t.Fatal(err)
			}
			captured, err := Decode(tc.client, tc.event, capturedRaw)
			if err != nil {
				t.Fatal(err)
			}
			if captured.ToolCallID != tc.call {
				t.Fatalf("captured tool call ID = %q, want %q", captured.ToolCallID, tc.call)
			}
			payload := func(conversation string) []byte {
				var value any
				if err := json.Unmarshal(capturedRaw, &value); err != nil {
					t.Fatal(err)
				}
				value = rewriteCapturedPaths(value, captured.CWD, filepath.ToSlash(root))
				value.(map[string]any)[tc.field] = conversation
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}

			database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = database.Close() }()
			keys := make(chan string, 4)
			var realHub http.Handler
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && (r.URL.Path == "/v1/claims/touch" || r.URL.Path == "/v1/claims/touch/files") {
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read touch: %v", err)
						http.Error(w, "read failed", http.StatusBadRequest)
						return
					}
					var request struct {
						ToolCallID string `json:"tool_call_id"`
					}
					if err := json.Unmarshal(raw, &request); err != nil {
						t.Errorf("decode touch: %v", err)
						http.Error(w, "decode failed", http.StatusBadRequest)
						return
					}
					keys <- request.ToolCallID
					r.Body = io.NopCloser(bytes.NewReader(raw))
				}
				realHub.ServeHTTP(w, r)
			}))
			realHub = hub.New(database, "secret", []string{server.Listener.Addr().String()})
			server.Start()
			defer server.Close()
			token := tokenFile(t)
			getenv := func(key string) string {
				switch key {
				case "IRIS_TOKEN_FILE":
					return token
				case "IRIS_HUB_URL":
					return server.URL
				}
				return ""
			}
			client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: getenv}}
			runHook := func(raw []byte) Output {
				return Runner{
					ClientName: string(tc.client), EventName: tc.event, Stdin: bytes.NewReader(raw),
					Getenv: getenv, Hub: client, Host: func() string { return "testhost" },
					Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
					after:    never, logAfter: never, lockClock: stands,
				}.Run()
			}
			nextKey := func() string {
				t.Helper()
				select {
				case key := <-keys:
					return key
				case <-time.After(10 * time.Second):
					t.Fatal("real hub did not receive a touch")
					return ""
				}
			}
			ctx := context.Background()
			bind := func(conversation string) hubclient.SessionResponse {
				t.Helper()
				var bound hubclient.SessionResponse
				if err := client.Do(ctx, http.MethodPost, "/v1/bind", map[string]any{
					"client": tc.client, "host": "testhost", "session_id": conversation,
				}, &bound); err != nil {
					t.Fatal(err)
				}
				return bound
			}
			assertGranted := func(bound hubclient.SessionResponse) {
				t.Helper()
				var listed struct {
					Claims []struct{ Path, Origin string }
				}
				if err := client.Do(ctx, http.MethodGet, "/v1/claims?repository_id="+url.QueryEscape(bound.RepositoryID), nil, &listed); err != nil {
					t.Fatal(err)
				}
				if len(listed.Claims) != 1 || listed.Claims[0].Path != tc.path || listed.Claims[0].Origin != "auto" {
					t.Fatalf("claims after grant = %+v", listed.Claims)
				}
			}

			conversations := []string{"conversation-one", "conversation-two"}
			gotKeys := make([]string, 0, len(conversations))
			var reusedAgent string
			for i, conversation := range conversations {
				raw := payload(conversation)
				assertAllow(t, tc.client, runHook(raw))
				firstKey := nextKey()
				wantKey := namespaceToolCallID(Event{Client: tc.client, ConversationID: conversation, ToolCallID: tc.call, NamespaceVerified: true})
				if firstKey != wantKey || len(firstKey) != 64 || strings.Contains(firstKey, conversation) {
					t.Fatalf("touch key = %q, want %q", firstKey, wantKey)
				}
				assertAllow(t, tc.client, runHook(raw))
				if retryKey := nextKey(); retryKey != firstKey {
					t.Fatalf("same-conversation retry key = %q, first = %q", retryKey, firstKey)
				}
				gotKeys = append(gotKeys, firstKey)
				bound := bind(conversation)
				assertGranted(bound)
				if i == 0 {
					reusedAgent = bound.Agent.ID
					if err := client.EndExecution(ctx, bound.ExecutionID, bound.Generation); err != nil {
						t.Fatal(err)
					}
				} else if bound.Agent.ID != reusedAgent {
					t.Fatalf("second Agent = %q, want reused %q", bound.Agent.ID, reusedAgent)
				}
			}
			if gotKeys[0] == gotKeys[1] {
				t.Fatalf("two conversations reused key %q", gotKeys[0])
			}
		})
	}
}

// Substitute paths only in memory. Timestamp, tool IDs, casing, argument encoding
// and all other captured fields remain as supplied by the real client.
func rewriteCapturedPaths(value any, oldRoot, newRoot string) any {
	switch v := value.(type) {
	case string:
		return strings.ReplaceAll(v, oldRoot, newRoot)
	case []any:
		for i, item := range v {
			v[i] = rewriteCapturedPaths(item, oldRoot, newRoot)
		}
	case map[string]any:
		for k, item := range v {
			v[k] = rewriteCapturedPaths(item, oldRoot, newRoot)
		}
	}
	return value
}
func assertRealDeny(t *testing.T, client Client, out Output, path, holder string) {
	t.Helper()
	wantExit := 0
	if client == ClientKimi || client == ClientGrok {
		wantExit = 2
	}
	if out.Exit != wantExit {
		t.Fatalf("deny exit=%d want=%d stdout=%s stderr=%s", out.Exit, wantExit, out.Stdout, out.Stderr)
	}
	if client == ClientKimi {
		if len(out.Stdout) != 0 || !strings.Contains(string(out.Stderr), path) || !strings.Contains(string(out.Stderr), holder) {
			t.Fatalf("Kimi deny: stdout=%s stderr=%s", out.Stdout, out.Stderr)
		}
		return
	}
	var body map[string]any
	if err := json.Unmarshal(out.Stdout, &body); err != nil {
		t.Fatal(err)
	}
	key := "decision"
	switch client {
	case ClientClaude, ClientCodex:
		nested, ok := body["hookSpecificOutput"].(map[string]any)
		if !ok || nested["hookEventName"] != "PreToolUse" {
			t.Fatal(body)
		}
		body = nested
		key = "permissionDecision"
	case ClientCopilot:
		key = "permissionDecision"
	case ClientCursor:
		key = "permission"
	}
	if body[key] != "deny" || !strings.Contains(string(out.Stdout), path) || !strings.Contains(string(out.Stdout), holder) {
		t.Fatalf("%s real deny missing: %s", client, out.Stdout)
	}
}

// A logical host change leaves a client session's local proof in place, because the proof is
// named by client and session alone. A session resumed across the change sends that generation
// under the new host ID, where the hub has no such session, so the hub refuses it and the hook
// gives no handle. A fresh client session, or a resumed one that never saved proof, registers
// under the new ID. deploy.md tells operators
// to start fresh sessions after the change for this reason.
func TestHostIDCutoverRefusesAResumedSessionAndAdmitsAFreshOne(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = hub.New(database, "secret", []string{server.Listener.Addr().String()})
	server.Start()
	defer server.Close()
	token := tokenFile(t)
	getenv := func(key string) string {
		switch key {
		case "IRIS_TOKEN_FILE":
			return token
		case "IRIS_HUB_URL":
			return server.URL
		}
		return ""
	}
	clientJSON := filepath.Join(filepath.Dir(token), "client.json")
	saveHost := func(host string) {
		t.Helper()
		if err := hubclient.UpdateConfig(clientJSON, hubclient.FileConfig{Hub: server.URL, TokenFile: token, HostID: host}); err != nil {
			t.Fatal(err)
		}
	}
	root := gitRepo(t)
	start := func(session, source string) Output {
		t.Helper()
		return Runner{
			ClientName: "claude", EventName: "SessionStart", Getenv: getenv,
			Stdin:    strings.NewReader(`{"session_id":` + quote(session) + `,"cwd":` + quote(root) + `,"hook_event_name":"SessionStart","source":` + quote(source) + `}`),
			Hub:      &hubclient.Client{Config: hubclient.EnvConfig{Getenv: getenv}},
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:    never, logAfter: never, lockClock: stands,
		}.Run()
	}
	mem := sessionsFor(getenv)

	saveHost("old-host")
	if out := start("resumed", "startup"); !strings.Contains(string(out.Stdout), "Iris handle:") || !strings.Contains(string(out.Stdout), "-old-host-") {
		t.Fatalf("SessionStart under the old ID: %s", out.Stdout)
	}
	if got := mem.Recall("claude", "resumed"); got != 1 {
		t.Fatalf("local proof after the first SessionStart = G%d, want G1", got)
	}

	saveHost("new-host")
	out := start("resumed", "resume")
	fails, err := ReadRecentFailures(token, 10)
	if err != nil || out.Exit != 0 || strings.Contains(string(out.Stdout), "Iris handle:") ||
		len(fails) != 1 || fails[0].Stage != "session" || fails[0].Error != "restore_floor_refused" {
		t.Fatalf("resumed session under the new ID: exit %d, stdout %s, failures %+v (%v)", out.Exit, out.Stdout, fails, err)
	}
	if got := mem.Recall("claude", "resumed"); got != 1 {
		t.Fatalf("the refusal changed the resumed session's local proof to G%d, want G1 kept", got)
	}

	if out := start("fresh", "startup"); !strings.Contains(string(out.Stdout), "Iris handle:") || !strings.Contains(string(out.Stdout), "-new-host-") {
		t.Fatalf("fresh SessionStart under the new ID: %s", out.Stdout)
	}
	// The refusal rests on the saved proof. A session resumed without one sends no generation
	// and registers under the new ID as a new session.
	if out := start("unproven", "resume"); !strings.Contains(string(out.Stdout), "Iris handle:") || !strings.Contains(string(out.Stdout), "-new-host-") {
		t.Fatalf("resumed SessionStart without saved proof under the new ID: %s", out.Stdout)
	}
}
