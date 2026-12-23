package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/mcpserver"
	"github.com/mateusz-klatt/iris/internal/mcpserver/testdata/mcptest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestShimPublicationGuardOffKeepsV0115Bytes(t *testing.T) {
	const sessionID = "codex-root-session"
	const prior = "ex_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const child = "ex_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	childReply := fmt.Sprintf(`{"execution_id":%q,"generation":2,"session_id":%q,"capabilities":["shell_scope","file_claims","succession_proof"],"prior_execution_id":%q,"creation_source":"shim","creation_proof":"shim_succession","hook_seen":false,"lease_ms":60000}`, child, sessionID, prior)
	var sawSucceed atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/bind":
		case "/v1/sessions/succeed/exact":
			sawSucceed.Store(true)
		default:
			t.Errorf("unexpected hub request %s after the publication veto", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprint(w, childReply)
	}))
	t.Cleanup(hub.Close)

	dir := t.TempDir()
	env := map[string]string{"IRIS_HUB_URL": hub.URL}
	getenv := func(key string) string { return env[key] }
	tokenPath := filepath.Join(dir, "hub.token")
	config := (hubclient.EnvConfig{Getenv: getenv, DefaultTokenFile: tokenPath}).Load()
	frozen := time.Now()
	var guardOff, replyOn atomic.Bool
	resolver := &binding.Resolver{
		Hub: &hubclient.Client{Config: config}, Client: "codex", Host: "h", CWD: dir, Getenv: getenv,
		ParentAlive: func() bool { return true },
		SuccessionEnabled: func(ctx context.Context) bool {
			// Only the guard under the sessions lock has the short hold deadline. It counts from this
			// call, so it stays short after a slow start.
			if deadline, ok := ctx.Deadline(); sawSucceed.Load() && ok && time.Until(deadline) < time.Second {
				guardOff.Store(true)
				return false
			}
			if guardOff.Load() {
				replyOn.Store(true)
			}
			return true
		},
	}
	sessions := hook.NewTestSessions(tokenPath, func() time.Time { return frozen }, func(time.Duration) <-chan time.Time { return nil })
	connectBindingSessions(resolver, sessions)
	mcptest.InstallHookRecord(t, sessions, "codex", sessionID, prior)

	// Read the JSON-RPC result before SDK decoding can reorder structuredContent.
	ctx, cancel := context.WithTimeout(t.Context(), hangLimit)
	defer cancel()
	serverSide, clientSide := mcp.NewInMemoryTransports()
	server, err := mcpserver.New(resolver).Connect(ctx, serverSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	client, err := clientSide.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	id, err := jsonrpc.MakeID(float64(1))
	if err != nil {
		t.Fatal(err)
	}
	params := json.RawMessage(`{"name":"peers","arguments":{},"_meta":{"sessionId":"codex-root-session","threadId":"codex-root-session","io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"codex","title":"Codex","version":"0.171.0"},"io.modelcontextprotocol/clientCapabilities":{}}}`)
	if err := client.Write(ctx, &jsonrpc.Request{ID: id, Method: "tools/call", Params: params}); err != nil {
		t.Fatal(err)
	}
	msg, err := client.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	response, ok := msg.(*jsonrpc.Response)
	if !ok || response.Error != nil || response.ID != id {
		t.Fatalf("unexpected tools/call reply: %+v", msg)
	}
	if !guardOff.Load() || !replyOn.Load() {
		t.Fatalf("succession setting did not go OFF at the guard and ON at the reply: guard OFF %t, reply ON %t", guardOff.Load(), replyOn.Load())
	}
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(response.Result, &result); err != nil {
		t.Fatal(err)
	}
	if !result.IsError || len(result.Content) != 1 || result.Content[0].Type != "text" {
		t.Fatalf("expected a single text error, got %s", response.Result)
	}
	want := mcptest.LostJSONV0115(t, nil)
	if result.Content[0].Text != want {
		t.Errorf("text lost reply differs from v0.1.15: %s", result.Content[0].Text)
	}
	if string(result.StructuredContent) != want {
		t.Errorf("structured lost reply differs from v0.1.15: %s", result.StructuredContent)
	}
}
