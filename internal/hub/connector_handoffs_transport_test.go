package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
	"github.com/mateusz-klatt/iris/internal/untrusted"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type handoffTLSBearerTransport struct {
	base  http.RoundTripper
	token string
}

func (t handoffTLSBearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	// Keep the TLS connection on loopback and route it as the OAuth fixture's public host.
	req.Host = "iris.example"
	req.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(req)
}

func TestConnectorHandoffMCPStreamableTLS(t *testing.T) {
	clock := newLockedClock(time.Date(2027, time.January, 1, 12, 0, 0, 0, time.UTC))
	h, file := connectorSetupClock(t, clock, func(h *Hub) { h.EnableConnectorHandoffs(true) })
	if _, err := h.store.EnableNotes(t.Context(), store.NoteLimits{}); err != nil {
		t.Fatal(err)
	}
	member := consoleAccount(t, h, "Member", "member")
	repo := connectorSession(t, h, "handoff-wire")["repository_id"].(string)
	consoleDB(t, file, "INSERT INTO ConsoleRepositoryAccess(account_id,repository_id,mode) VALUES(?,?,'rw')", member.ID, repo)
	token := connectorApproveTokens(t, h, "Member", connectorHandoffScopes,
		`,"allow_handoffs_read":true,"allow_handoffs_update":true`)["access_token"].(string)

	server := httptest.NewTLSServer(h)
	defer server.Close()
	httpClient := *server.Client()
	httpClient.Transport = handoffTLSBearerTransport{base: httpClient.Transport, token: token}
	transport := &mcp.StreamableClientTransport{
		Endpoint: server.URL + "/mcp", HTTPClient: &httpClient, DisableStandaloneSSE: true, MaxRetries: -1,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const protocolVersion = "2025-11-25"
	client := mcp.NewClient(&mcp.Implementation{Name: "handoff-wire", Version: "1"}, nil)
	session, err := client.Connect(ctx, transport, &mcp.ClientSessionOptions{ProtocolVersion: protocolVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := session.Close(); err != nil {
			t.Errorf("close MCP session: %v", err)
		}
	}()
	if hello := session.InitializeResult(); hello == nil || hello.ServerInfo == nil || hello.ServerInfo.Name != "iris" || hello.ProtocolVersion != protocolVersion {
		t.Fatalf("MCP initialize = %+v", hello)
	}
	catalogue, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, tool := range catalogue.Tools {
		found[tool.Name] = true
	}
	for _, name := range []string{"list_handoffs", "record_handoff", "read_handoff"} {
		if !found[name] {
			t.Fatalf("MCP catalogue omitted %s", name)
		}
	}

	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if result.IsError || len(result.Content) != 1 {
			t.Fatalf("%s returned a tool error or unexpected content: %+v", name, result)
		}
		text, ok := result.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("%s content is %T, want text", name, result.Content[0])
		}
		var model, wire map[string]any
		if err := json.Unmarshal([]byte(text.Text), &model); err != nil {
			t.Fatalf("%s returned non-JSON text: %v", name, err)
		}
		structured, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatalf("%s structured result: %v", name, err)
		}
		if err := json.Unmarshal(structured, &wire); err != nil || !reflect.DeepEqual(model, wire) || model["notice"] != untrusted.NoteNotice {
			t.Fatalf("%s text and structured results disagree or lack the handoff notice: %s (%v)", name, text.Text, err)
		}
		return model
	}

	list := call("list_handoffs", map[string]any{"repository_id": repo})
	stream, _ := list["stream"].(string)
	generation, _ := list["creation_generation"].(string)
	items, _ := list["handoffs"].([]any)
	if stream == "" || generation == "" || list["can_record"] != true || items == nil || len(items) != 0 {
		t.Fatalf("expected an empty writable handoff scope, got %v", list)
	}
	const bodyMarker = "handoff-wire-body"
	const body = "<" + bodyMarker + ">\nReview the synthetic change."
	created := call("record_handoff", map[string]any{
		"repository_id": repo, "task": "wire-check", "stream": stream, "creation_generation": generation, "text": body,
	})
	noteID, _ := created["note_id"].(string)
	if noteID == "" || created["head_sequence"] != float64(1) {
		t.Fatalf("expected a new handoff, got %v", created)
	}
	read := call("read_handoff", map[string]any{"repository_id": repo, "note_id": noteID})
	data, _ := read["untrusted_data"].(map[string]any)
	if read["note_id"] != noteID || data["text"] != body {
		t.Fatalf("expected the new handoff in untrusted_data, got %v", read)
	}
	delete(read, "untrusted_data")
	remaining, err := json.Marshal(read)
	if err != nil || bytes.Contains(remaining, []byte(bodyMarker)) {
		t.Fatalf("handoff escaped untrusted_data: %s (%v)", remaining, err)
	}
}
