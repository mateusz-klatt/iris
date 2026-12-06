package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/mcpserver/testdata/mcptest"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
	"github.com/mateusz-klatt/iris/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Both forms reach clients: some read text, others read structuredContent.
func assertLostResult(t *testing.T, result *mcp.CallToolResult, details any) {
	t.Helper()
	assertToolError(t, result, map[string]any{"code": "lost", "message": mcptest.LostMessageV0115, "details": details})
}

// assertToolError requires exactly this error object in both forms of the result.
func assertToolError(t *testing.T, result *mcp.CallToolResult, typed map[string]any) {
	t.Helper()
	if !result.IsError || len(result.Content) != 1 {
		t.Fatalf("%s was not a single tool error: %+v", typed["code"], result)
	}
	content, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("%s was not text: %T", typed["code"], result.Content[0])
	}
	structured, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"error": typed}
	for name, raw := range map[string][]byte{"text": []byte(content.Text), "structured": structured} {
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("%s is not JSON: %v", name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s %s answer: %s, want %+v", name, typed["code"], raw, want)
		}
	}
}

func callLost(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any, meta mcp.Meta, details any) {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args, Meta: meta})
	if err != nil {
		t.Fatal(err)
	}
	assertLostResult(t, result, details)
}

func TestLostAnswersKeepDetailsWithoutMutatingTheirSource(t *testing.T) {
	for _, wrap := range []string{"typed", "wrapped", "binding retry"} {
		t.Run(wrap, func(t *testing.T) {
			source := &hubclient.Error{Code: "lost", Message: "a specific hub diagnosis", Details: map[string]any{"key": "retry", "fence": float64(7)}}
			var err error = source
			details := source.Details
			switch wrap {
			case "wrapped":
				err = fmt.Errorf("request failed: %w", source)
			case "binding retry":
				err = &binding.LostError{Cause: source}
				// The stable outer lost answer is public; its cause stays diagnostic.
				details = nil
			}
			before := err.Error()
			assertLostResult(t, toolError(err, false), details)
			if source.Message != "a specific hub diagnosis" || err.Error() != before || !errors.Is(err, source) {
				t.Fatalf("formatting changed the diagnostic source: %+v, %v", source, err)
			}
			if !reflect.DeepEqual(source.Details, map[string]any{"key": "retry", "fence": float64(7)}) {
				t.Fatalf("formatting changed the source details: %+v", source)
			}
		})
	}
}

func TestOffLostAnswerMatchesV0115Bytes(t *testing.T) {
	if legacyLostMessage != mcptest.LostMessageV0115 {
		t.Fatalf("OFF prose drifted from the v0.1.15 golden")
	}
	details := map[string]any{"reason": "unknown"}
	source := &hubclient.Error{Code: "lost", Message: "a specific hub diagnosis", Details: details}
	off := toolError(source, false)
	on := toolError(source, true)
	text := off.Content[0].(*mcp.TextContent).Text
	structured, err := json.Marshal(off.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	want := mcptest.LostJSONV0115(t, details)
	if text != want || string(structured) != want {
		t.Fatalf("OFF forms\ntext %s\nstructured %s\nwant %s", text, structured, want)
	}
	onText := on.Content[0].(*mcp.TextContent).Text
	onStructured, err := json.Marshal(on.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if onText == text || string(onStructured) == string(structured) || !strings.Contains(onText, "When session succession is enabled") || strings.Contains(text, "When session succession is enabled") {
		t.Fatalf("ON did not add the succession sentence\noff %s\non %s", text, onText)
	}
	if !strings.Contains(text, "heartbeats immediately to reattach") || strings.Contains(onText, "heartbeats immediately to reattach") {
		t.Fatalf("the v0.1.15 retry sentence was not kept for OFF only\noff %s\non %s", text, onText)
	}
}

func TestLostWordingFollowsSuccession(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeLost(w, "Execution is unknown; register the session again", map[string]any{"reason": "unknown"})
	})
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint(on), func(t *testing.T) {
			session, resolver := lostSession(t, handler, "codex", nil)
			resolver.SuccessionEnabled = func(context.Context) bool { return on }
			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "peers", Arguments: map[string]any{"execution": "ex"}})
			if err != nil {
				t.Fatal(err)
			}
			text := result.Content[0].(*mcp.TextContent).Text
			structured, err := json.Marshal(result.StructuredContent)
			if err != nil {
				t.Fatal(err)
			}
			var fromText, fromStructured map[string]any
			if err := json.Unmarshal([]byte(text), &fromText); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(structured, &fromStructured); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(fromText, fromStructured) {
				t.Fatalf("response forms differ\n%s\n%s", text, structured)
			}
			message, _ := fromText["error"].(map[string]any)["message"].(string)
			if on != strings.Contains(message, "When session succession is enabled") {
				t.Fatalf("succession %t text %s", on, message)
			}
			if on == strings.Contains(message, "heartbeats immediately to reattach") {
				t.Fatalf("legacy retry sentence with succession %t: %s", on, message)
			}
		})
	}
}

// Succession is on when the handler samples it and off when the resolver finishes
// the exact-succession request. Both result forms must follow that later observation.
func TestMidCallDisableUsesTheObservedOffLostAnswer(t *testing.T) {
	const sessionID = "codex-root-session"
	const prior = "ex_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var on atomic.Bool
	on.Store(true)
	var sawSucceed atomic.Bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sessions/succeed/exact":
			on.Store(false)
			sawSucceed.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			writeLost(w, "expired generations cannot be revived", map[string]any{"reason": "expired"})
		}
	})
	session, resolver := lostSession(t, handler, "codex", nil)
	installHookRecord(t, resolver, "codex", sessionID, prior)
	resolver.SuccessionEnabled = func(context.Context) bool { return on.Load() }
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "peers", Arguments: map[string]any{},
		Meta: mcp.Meta{"sessionId": sessionID, "threadId": sessionID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sawSucceed.Load() || on.Load() {
		t.Fatalf("succession was not disabled during the exact request: saw %t still on %t", sawSucceed.Load(), on.Load())
	}
	assertLostResult(t, result, nil)
}

func replyRead(ctx context.Context) bool {
	set, _ := ctx.Value(replyReadKey{}).(bool)
	return set
}

func offAtReply(ctx context.Context) bool {
	return !replyRead(ctx)
}

// TestDiscoveredChildOffFlipKeepsV0115Bytes is the post-HTTP OFF flip after bind
// discovered an unpublished hookless child. The reply setting is on again, and
// both forms still use the v0.1.15 bytes. Recovery must not run on the floor veto.
func TestDiscoveredChildOffFlipKeepsV0115Bytes(t *testing.T) {
	const sessionID = "codex-root-session"
	const prior = "ex_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const child = "ex_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var sawSucceed atomic.Bool
	var paths []string
	var mu sync.Mutex
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/sessions/succeed/exact":
			sawSucceed.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/v1/bind":
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"execution_id":%q,"generation":2,"session_id":%q,"capabilities":["shell_scope","file_claims","succession_proof"],"prior_execution_id":%q,"creation_source":"shim","creation_proof":"shim_succession","hook_seen":false,"lease_ms":60000}`, child, sessionID, prior)
		default:
			writeLost(w, "recovery ran after a local floor veto", nil)
		}
	})
	session, resolver := lostSession(t, handler, "codex", nil)
	installHookRecord(t, resolver, "codex", sessionID, prior)
	var afterSucceed atomic.Int32
	resolver.SuccessionEnabled = func(ctx context.Context) bool {
		if replyRead(ctx) {
			return true
		}
		if !sawSucceed.Load() {
			return true
		}
		return afterSucceed.Add(1) != 1
	}
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "peers", Arguments: map[string]any{},
		Meta: mcp.Meta{"sessionId": sessionID, "threadId": sessionID},
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := append([]string(nil), paths...)
	mu.Unlock()
	if !sawSucceed.Load() || len(got) != 2 || got[0] != "/v1/bind" || got[1] != "/v1/sessions/succeed/exact" {
		t.Fatalf("exact veto did not stay local: saw %t paths %v", sawSucceed.Load(), got)
	}
	assertLostResult(t, result, nil)
}

// TestPreDispatchOffKeepsV0115Bytes turns succession off before exact succeed is
// sent, then back on at reply time. Both forms stay the v0.1.15 bytes.
func TestPreDispatchOffKeepsV0115Bytes(t *testing.T) {
	const sessionID = "codex-root-session"
	const prior = "ex_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const child = "ex_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var afterBind atomic.Int32
	var paths []string
	var mu sync.Mutex
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if strings.Contains(r.URL.Path, "succeed") {
			t.Errorf("pre-dispatch rejection sent %s", r.URL.Path)
			writeLost(w, "succeed was sent", nil)
			return
		}
		if r.URL.Path != "/v1/bind" {
			t.Errorf("unexpected %s", r.URL.Path)
			writeLost(w, "unexpected request", nil)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"execution_id":%q,"generation":2,"session_id":%q,"capabilities":["shell_scope","file_claims","succession_proof"],"prior_execution_id":%q,"creation_source":"shim","creation_proof":"shim_succession","hook_seen":false,"lease_ms":60000}`, child, sessionID, prior)
	})
	session, resolver := lostSession(t, handler, "codex", nil)
	installHookRecord(t, resolver, "codex", sessionID, prior)
	resolver.SuccessionEnabled = func(ctx context.Context) bool {
		if replyRead(ctx) {
			return true
		}
		if len(paths) == 0 {
			return true
		}
		// Bind has returned the unpublished child. The third setting read is the
		// pre-dispatch check: entry, prepare, then the check itself.
		return afterBind.Add(1) != 3
	}
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "peers", Arguments: map[string]any{},
		Meta: mcp.Meta{"sessionId": sessionID, "threadId": sessionID},
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := append([]string(nil), paths...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "/v1/bind" {
		t.Fatalf("pre-dispatch rejection paths %v", got)
	}
	assertLostResult(t, result, nil)
}

// TestEveryLostPathUsesV0115WhenOffAtReply runs each tool that can answer lost.
// Succession stays on while the call runs and is off when the reply is formatted.
func TestEveryLostPathUsesV0115WhenOffAtReply(t *testing.T) {
	const execution = "ex_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tools := []struct {
		name string
		args map[string]any
	}{
		{"peers", nil},
		{"claims", nil},
		{"inbox", nil},
		{"history", nil},
		{"thread", map[string]any{"thread_id": "thread-1"}},
		{"read", map[string]any{"message_id": "message-1"}},
		{"receipts", map[string]any{"message_id": "message-1"}},
		{"send", map[string]any{"to": []any{"agent"}, "body": "hello"}},
		{"ack", map[string]any{"delivery_id": "delivery-1", "attempt": 1}},
		{"claim", map[string]any{"kind": "exclusive", "path": "file.txt"}},
		{"release", map[string]any{"all": true}},
		{"watch_ticket", nil},
		{"whoami", nil},
	}
	for _, tool := range tools {
		t.Run(tool.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/bind" {
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprintf(w, `{"execution_id":%q,"generation":1,"session_id":"native-session","hook_seen":true,"lease_ms":60000}`, execution)
					return
				}
				writeLost(w, "the hub lost this call", map[string]any{"reason": "unknown"})
			})
			session, resolver := lostSession(t, handler, "claude", nil)
			resolver.SuccessionEnabled = offAtReply
			args := tool.args
			if args == nil {
				args = map[string]any{}
			}
			args["execution"] = execution
			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool.name, Arguments: args})
			if err != nil {
				t.Fatal(err)
			}
			assertOffLostMessage(t, result)
		})
		t.Run(tool.name+" bind lost", func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeLost(w, "the hub lost this call", map[string]any{"reason": "unknown"})
			})
			session, resolver := lostSession(t, handler, "claude", nil)
			resolver.SuccessionEnabled = offAtReply
			args := map[string]any{"execution": execution}
			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool.name, Arguments: args})
			if err != nil {
				t.Fatal(err)
			}
			assertLostResult(t, result, map[string]any{"reason": "unknown"})
		})
	}
}

func assertOffLostMessage(t *testing.T, result *mcp.CallToolResult) {
	t.Helper()
	if !result.IsError || len(result.Content) != 1 {
		t.Fatalf("lost was not a single tool error: %+v", result)
	}
	content, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("lost was not text: %T", result.Content[0])
	}
	structured, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{"text": []byte(content.Text), "structured": structured} {
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("%s is not JSON: %v", name, err)
		}
		message, _ := got["error"].(map[string]any)["message"].(string)
		if message != mcptest.LostMessageV0115 || strings.Contains(message, "When session succession is enabled") {
			t.Fatalf("%s lost wording: %s", name, message)
		}
	}
}

func installHookRecord(t *testing.T, resolver *binding.Resolver, client, sessionID, prior string) {
	t.Helper()
	frozen := time.Now()
	sessions := hook.NewTestSessions(filepath.Join(t.TempDir(), "hub.token"), func() time.Time { return frozen }, func(time.Duration) <-chan time.Time { return nil })
	mcptest.InstallHookRecord(t, sessions, client, sessionID, prior)
	resolver.Evidence = sessions
	resolver.ParentAlive = func() bool { return true }
}

// TestExplicitWhoamiDoesNotSucceed resolves a live handle, then loses it on the
// whoami renewal. The handle on the call must not send exact succession.
func TestExplicitWhoamiDoesNotSucceed(t *testing.T) {
	const sessionID = "native-session"
	const prior = "ex_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var sawSucceed atomic.Bool
	var binds atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "succeed"):
			sawSucceed.Store(true)
			writeLost(w, "explicit whoami must not succeed", nil)
		case strings.HasSuffix(r.URL.Path, "/heartbeat"):
			writeLost(w, "expired generations cannot be revived", map[string]any{"reason": "expired"})
		default:
			binds.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"execution_id":%q,"generation":1,"session_id":%q,"hook_seen":true,"lease_ms":60000}`, prior, sessionID)
		}
	})
	session, resolver := lostSession(t, handler, "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": sessionID})
	installHookRecord(t, resolver, "claude", sessionID, prior)
	resolver.SuccessionEnabled = func(context.Context) bool { return true }
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "whoami", Arguments: map[string]any{"execution": prior},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || sawSucceed.Load() || binds.Load() == 0 {
		t.Fatalf("explicit whoami err %t succeed %t binds %d result %+v", result.IsError, sawSucceed.Load(), binds.Load(), result)
	}
}

// A resolver is exposed here so a real maintenance tick can confirm a loss before
// the next MCP call; the test never changes binding's private state.
func lostSession(t *testing.T, handler http.Handler, client string, env map[string]string) (*mcp.ClientSession, *binding.Resolver) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	resolver := &binding.Resolver{Hub: &hubclient.Client{Config: config{srv.URL}}, Client: client, Host: "h", CWD: t.TempDir(), Getenv: func(key string) string { return env[key] }}
	serverSide, clientSide := mcp.NewInMemoryTransports()
	if _, err := New(resolver).Connect(context.Background(), serverSide, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, resolver
}

func writeLost(w http.ResponseWriter, message string, details any) {
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "lost", "message": message, "details": details}})
}

func TestInitialHandleAndOverrideLossExplainRecovery(t *testing.T) {
	for _, override := range []bool{false, true} {
		t.Run(fmt.Sprint("override=", override), func(t *testing.T) {
			var mu sync.Mutex
			var requests []map[string]any
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				requests = append(requests, body)
				mu.Unlock()
				writeLost(w, "Execution is unknown; register the session again", map[string]any{"reason": "unknown"})
			})
			env := map[string]string{}
			args := map[string]any{"execution": "ex"}
			if override {
				env["IRIS_EXECUTION"] = "ex"
				args = nil
			}
			session, resolver := lostSession(t, handler, "codex", env)
			// With an override, even Codex ids for another session cannot replace it.
			var meta mcp.Meta
			if override {
				meta = mcp.Meta{"sessionId": "other", "threadId": "other"}
			}
			callLost(t, session, "peers", args, meta, map[string]any{"reason": "unknown"})
			if resolver.Lost() {
				t.Fatal("a binding refusal confirmed a heartbeat loss")
			}
			mu.Lock()
			defer mu.Unlock()
			if len(requests) != 1 || requests[0]["execution"] != "ex" || requests[0]["session_id"] != nil {
				t.Fatalf("the explicit identity was not used alone: %+v", requests)
			}
		})
	}
}

func TestCachedBindingsExplainLossAndKeepTheirHeartbeatProof(t *testing.T) {
	for _, mode := range []string{"legacy session", "override", "Codex root"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var binds []map[string]any
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/bind" {
					_, _ = w.Write([]byte(`{}`))
					return
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				binds = append(binds, body)
				count := len(binds)
				mu.Unlock()
				if count > 1 {
					writeLost(w, "Execution lease or generation is lost; reattach the session", nil)
					return
				}
				_, _ = w.Write([]byte(`{"execution_id":"ex","generation":3,"repository_id":"rp"}`))
			})
			client, env := "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "s"}
			var meta mcp.Meta
			if mode == "override" {
				env = map[string]string{"IRIS_EXECUTION": "ex"}
			}
			if mode == "Codex root" {
				client, env, meta = "codex", nil, mcp.Meta{"sessionId": "s", "threadId": "s"}
			}
			session, resolver := lostSession(t, handler, client, env)
			if out, failed := useWith(t, session, "peers", nil, meta); failed {
				t.Fatal(out)
			}
			callLost(t, session, "peers", nil, meta, nil)
			if resolver.Lost() {
				t.Fatal("refresh discarded the generation before its heartbeat")
			}
			mu.Lock()
			defer mu.Unlock()
			if len(binds) != 3 || binds[1]["execution"] != "ex" || binds[2]["execution"] != "ex" {
				t.Fatalf("a cached binding was not refreshed and retried by Execution: %+v", binds)
			}
		})
	}
}

func TestWhoamiHonorsAnEndRecordedAfterBinding(t *testing.T) {
	for _, phase := range []string{"before heartbeat", "during heartbeat"} {
		t.Run(phase, func(t *testing.T) {
			token := filepath.Join(t.TempDir(), "hub.token")
			proof := hook.NewTestSessions(token, nil, func(time.Duration) <-chan time.Time { return nil })
			if err := os.MkdirAll(proof.Dir(), 0o700); err != nil {
				t.Fatal(err)
			}
			hash := sha256.Sum256([]byte("claude\x00s"))
			marker := filepath.Join(proof.Dir(), fmt.Sprintf("%x.ended", hash[:16]))
			markEnded := func() {
				if err := os.WriteFile(marker, []byte("3\n"), 0o600); err != nil {
					t.Errorf("record SessionEnd: %v", err)
				}
			}
			var beats atomic.Int64
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/bind":
					_, _ = w.Write([]byte(`{"execution_id":"ex","generation":3,"repository_id":"rp","session_id":"s"}`))
				case "/v1/executions/ex/heartbeat":
					beats.Add(1)
					if phase == "during heartbeat" {
						markEnded()
					}
					_, _ = w.Write([]byte(`{"lease_ms":60000}`))
				default:
					t.Errorf("unexpected hub request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			session, resolver := lostSession(t, handler, "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "s"})
			var afterBind sync.Once
			resolver.Recall = func(client, session string) (int, int, error) {
				generation, ended, err := proof.RecallBindingGeneration(client, session)
				if phase == "before heartbeat" {
					afterBind.Do(markEnded)
				}
				return generation, ended, err
			}
			resolver.ObserveBindingRefusal = proof.ObserveBindingRefusal
			callLost(t, session, "whoami", nil, nil, nil)
			var want int64
			if phase == "during heartbeat" {
				want = 1
			}
			if beats.Load() != want || !resolver.Lost() {
				t.Fatalf("whoami sent %d heartbeats, want %d, binding lost = %t", beats.Load(), want, resolver.Lost())
			}
			entries, err := hook.ReadRecentObservations(token, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || !entries[0].Observed() || !strings.Contains(entries[0].Error, marker) {
				t.Fatalf("doctor observations = %+v, want %s", entries, marker)
			}
		})
	}
}

func TestInitialLegacyFallbackExplainsMissingRecoveryProof(t *testing.T) {
	var mu sync.Mutex
	var registration map[string]any
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/bind" {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"unbound","message":"no positive binding"}}`))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		registration = body
		mu.Unlock()
		writeLost(w, "recovery requires the prior session generation", nil)
	})
	session, _ := lostSession(t, handler, "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "s"})
	callLost(t, session, "peers", nil, nil, nil)
	mu.Lock()
	defer mu.Unlock()
	if registration["session_id"] != "s" || registration["source"] != "mcp" || registration["generation"] != float64(0) {
		t.Fatalf("fallback did not attempt registration without recovery proof: %+v", registration)
	}
}

// hostMismatchRefusal is the envelope the hub writes when a bound credential
// acts for another host: 401, a fixed message that is the credential repair
// hint, and only a fixed reason. It never names the expected host or the bearer.
const hostMismatchRefusal = `{"error":{"code":"unauthorized","message":"This credential cannot act for this host. Run iris doctor and use the host's owner-issued token.","details":{"reason":"host_mismatch"}}}`

// A refused credential is not a loss (ADR 040). Its retry keeps the typed
// unauthorized error and repair hint, and stops binding without registering.
func TestConfirmedLegacyLossExplainsFailedRetriesWithoutRegistering(t *testing.T) {
	for _, retry := range []string{"unbound", "ambiguous", "unauthorized", "lost", "stale Execution"} {
		t.Run(retry, func(t *testing.T) {
			var failed atomic.Bool
			var operations, registrations, heartbeats, retries atomic.Int64
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/heartbeat"):
					heartbeats.Add(1)
					writeLost(w, "wrong generation", nil)
				case r.URL.Path == "/v1/bind" && failed.Load() && retry == "unauthorized":
					retries.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(hostMismatchRefusal))
				case r.URL.Path == "/v1/bind":
					if failed.Load() && retry != "stale Execution" {
						w.WriteHeader(http.StatusConflict)
						_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": retry, "message": "specific retry diagnosis must stay diagnostic"}})
						return
					}
					_, _ = w.Write([]byte(`{"execution_id":"ex","generation":3,"repository_id":"rp"}`))
				case r.URL.Path == "/v1/sessions":
					registrations.Add(1)
				default:
					operations.Add(1)
					_, _ = w.Write([]byte(`{}`))
				}
			})
			session, resolver := lostSession(t, handler, "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "s"})
			if out, bad := use(t, session, "peers", nil); bad {
				t.Fatal(out)
			}
			failed.Store(true)
			// One maintenance heartbeat is enough to confirm and blacklist the generation.
			ticks := 0
			resolver.Maintain(context.Background(), "shim", time.Millisecond, func() bool { ticks++; return ticks == 1 }, func() {})
			if !resolver.Lost() {
				t.Fatal("the heartbeat did not confirm the loss")
			}
			if retry != "unauthorized" {
				callLost(t, session, "peers", nil, nil, nil)
			} else {
				result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "peers"})
				if err != nil {
					t.Fatal(err)
				}
				// The exact envelope proves that no lost wording, hub diagnosis or credential was added.
				var refusal map[string]map[string]any
				if err := json.Unmarshal([]byte(hostMismatchRefusal), &refusal); err != nil {
					t.Fatal(err)
				}
				assertToolError(t, result, refusal["error"])
				if text := result.Content[0].(*mcp.TextContent).Text; strings.Contains(text, "Bearer") || strings.Contains(text, `"h"`) {
					t.Fatalf("the refusal echoed the credential or host: %s", text)
				}
				if retries.Load() != 1 {
					t.Fatalf("a refused credential kept binding: %d bind attempts after the refusal", retries.Load())
				}
			}
			if !resolver.Lost() || heartbeats.Load() != 1 || operations.Load() != 1 || registrations.Load() != 0 {
				t.Fatalf("a retry reused or registered an identity: lost %v, heartbeats %d, operations %d, registrations %d", resolver.Lost(), heartbeats.Load(), operations.Load(), registrations.Load())
			}
		})
	}
}

func TestEveryToolOperationExplainsLostAndPreservesRetryKeys(t *testing.T) {
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"whoami", nil}, {"peers", nil}, {"claims", nil}, {"inbox", nil}, {"history", nil},
		{"thread", map[string]any{"thread_id": "thread"}},
		{"read", map[string]any{"delivery_id": "delivery"}},
		{"read", map[string]any{"message_id": "message"}},
		{"receipts", map[string]any{"message_id": "message"}},
		{"send", map[string]any{"to": []string{"peer"}, "body": "hello", "key": "same-send"}},
		{"send", map[string]any{"to": []string{"peer"}, "body": "hello"}},
		{"claim", map[string]any{"kind": "exact", "path": "file", "key": "same-claim"}},
		{"claim", map[string]any{"kind": "exact", "path": "file"}},
		{"release", map[string]any{"all": true}},
		{"ack", map[string]any{"delivery_id": "delivery", "attempt": 1}},
		{"watch_ticket", nil},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			hubDetails := map[string]any{"diagnosis": "retained"}
			f := &fakeHub{status: http.StatusConflict, reply: `{"error":{"code":"lost","message":"cached or session state is lost","details":{"diagnosis":"retained"}}}`}
			session := connect(t, f)
			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			if err != nil {
				t.Fatal(err)
			}
			var details any = hubDetails
			if tc.tool == "send" || tc.tool == "claim" {
				key, ok := f.last(t).body["key"].(string)
				if !ok || key == "" || (tc.args["key"] != nil && key != tc.args["key"]) {
					t.Fatalf("a lost mutation discarded its retry key: %+v", f.last(t))
				}
				details = map[string]any{"key": key, "hub_details": hubDetails}
			}
			assertLostResult(t, result, details)
		})
	}
}

func TestLookupOnlyCodexOperationsExplainLossWithoutRenewing(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(fmt.Sprint("foreign=", foreign), func(t *testing.T) {
			var beats atomic.Int64
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v1/bind":
					_, _ = w.Write([]byte(`{"execution_id":"ex","generation":3,"repository_id":"rp"}`))
				case strings.HasSuffix(r.URL.Path, "/heartbeat"):
					beats.Add(1)
					_, _ = w.Write([]byte(`{}`))
				default:
					writeLost(w, "Execution lease or generation is lost; reattach the session", nil)
				}
			})
			session, _ := lostSession(t, handler, "codex", nil)
			meta := mcp.Meta{"sessionId": "root", "threadId": "child"}
			if foreign {
				// Establish root mode before a call naming another session is looked up.
				if _, failed := useWith(t, session, "whoami", nil, mcp.Meta{"sessionId": "root", "threadId": "root"}); failed {
					t.Fatal("root could not bind")
				}
				meta = mcp.Meta{"sessionId": "other", "threadId": "other"}
			}
			callLost(t, session, "peers", nil, meta, nil)
			want := int64(0)
			if foreign {
				want = 1
			}
			if beats.Load() != want {
				t.Fatalf("lookup-only binding renewed the root: got %d heartbeats, want %d", beats.Load(), want)
			}
		})
	}
}

// A lost cached claim does not mean the session was lost. The same session can
// inspect its claims and acquire a new one with a fresh key, as the advice says.
func TestReleasedClaimReplayExplainsRecoveryWithoutLosingTheSession(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	dir := t.TempDir()
	registration, err := s.Call(context.Background(), "sessions", store.Request{Client: "claude", Host: "h", SessionID: "s", Cwd: dir, Worktree: dir})
	if err != nil {
		t.Fatal(err)
	}
	h := hub.New(s, "token", []string{"iris.test"})
	session, resolver := lostSession(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "iris.test"
		h.ServeHTTP(w, r)
	}), "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "s"})
	args := map[string]any{"kind": "exact", "path": "file", "key": "first"}
	if out, failed := use(t, session, "claim", args); failed {
		t.Fatal(out)
	}
	if out, failed := use(t, session, "release", map[string]any{"all": true}); failed {
		t.Fatal(out)
	}
	callLost(t, session, "claim", args, nil, map[string]any{"key": "first", "hub_details": map[string]any{}})
	if out, failed := use(t, session, "claims", nil); failed || len(out["claims"].([]any)) != 0 {
		t.Fatalf("released claims are not readable: %+v", out)
	}
	if out, failed := use(t, session, "whoami", nil); failed || out["execution_id"] != registration["execution_id"] || resolver.Lost() {
		t.Fatalf("a lost claim discarded a healthy session: %+v", out)
	}
	args["key"] = "new"
	if out, failed := use(t, session, "claim", args); failed || out["key"] != "new" {
		t.Fatalf("a fresh key could not obtain a new claim: %+v", out)
	}
}

type timeoutEvidenceStore struct {
	fail atomic.Bool
	snap sessionproof.Snapshot
}

func (e *timeoutEvidenceStore) InspectEvidence(string, string, time.Time, bool, bool) (sessionproof.Snapshot, error) {
	if e.fail.Load() {
		return sessionproof.Snapshot{}, os.ErrDeadlineExceeded
	}
	return e.snap, nil
}

func (e *timeoutEvidenceStore) ObserveRefusal(string, string, string, bool) {}

func TestEvidenceReadDeadlineSurfacesUnavailableNotLost(t *testing.T) {
	const execID = "ex_11111111111111111111111111111111"
	const priorID = "ex_33333333333333333333333333333333"
	ev := &timeoutEvidenceStore{
		snap: sessionproof.Snapshot{
			Generation: 2, GenerationState: sessionproof.FileValid,
			Record:      sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: execID},
			RecordState: sessionproof.FileValid,
			EndedState:  sessionproof.FileAbsent,
		},
	}
	ev.fail.Store(true)

	session, resolver := lostSession(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"execution_id": execID, "generation": 2, "session_id": "s",
			"repository_id": "rp_1", "hook_seen": true,
			"capabilities":    []string{hubclient.SuccessionProofCapability},
			"creation_source": "hook", "creation_proof": "stale_retry",
			"prior_execution_id": priorID,
		})
	}), "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "s"})
	resolver.Evidence = ev
	resolver.SuccessionEnabled = func(context.Context) bool { return true }
	resolver.ParentAlive = func() bool { return true }

	out, failed := use(t, session, "whoami", nil)
	if !failed {
		t.Fatalf("expected error on evidence deadline, got %+v", out)
	}
	errObj, _ := out["error"].(map[string]any)
	if errObj["code"] != "unavailable" {
		t.Fatalf("expected error.code=unavailable (not lost) on evidence deadline, got %+v", out)
	}
	if resolver.Lost() {
		t.Fatal("evidence deadline must not mark resolver lost")
	}

	ev.fail.Store(false)
	out, failed = use(t, session, "whoami", nil)
	if failed || out["execution_id"] != execID || resolver.Lost() {
		t.Fatalf("retry whoami after evidence deadline failed: failed=%t out=%+v lost=%t", failed, out, resolver.Lost())
	}
}
