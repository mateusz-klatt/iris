package hub

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
	"github.com/mateusz-klatt/iris/internal/untrusted"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestConnectorHandoffCatalogue(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure []func(*Hub)
		read      bool
		update    bool
	}{
		{name: "off"},
		{name: "read", configure: []func(*Hub){func(h *Hub) { h.EnableConnectorHandoffs(false) }}, read: true},
		{name: "update", configure: []func(*Hub){func(h *Hub) { h.EnableConnectorHandoffs(true) }}, read: true, update: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := connectorSetup(t, tc.configure...)
			consoleAccount(t, h, "Member", "member")
			// A grant with only the base scope still sees the same catalogue.
			token := connectorApproveTokens(t, h, "Member", "iris.read", "")["access_token"].(string)
			tools := connectorToolNames(t, h, token)
			readScopes := []any{"iris.read", "iris.handoffs.read", "offline_access"}
			updateScopes := []any{"iris.read", "iris.handoffs.read", "iris.handoffs.update", "offline_access"}
			for _, tool := range []struct {
				name     string
				want     bool
				readOnly bool
				scopes   []any
			}{
				{"list_handoffs", tc.read, true, readScopes},
				{"read_handoff", tc.read, true, readScopes},
				{"record_handoff", tc.update, false, updateScopes},
			} {
				got, exists := tools[tool.name]
				if exists != tool.want {
					t.Fatalf("%s present = %t, want %t", tool.name, exists, tool.want)
				}
				if !exists {
					continue
				}
				annotations, _ := got["annotations"].(map[string]any)
				readOnly, _ := annotations["readOnlyHint"].(bool)
				if readOnly != tool.readOnly {
					t.Fatalf("%s readOnlyHint = %v, want %t", tool.name, annotations["readOnlyHint"], tool.readOnly)
				}
				security := got["securitySchemes"].([]any)[0].(map[string]any)
				if !reflect.DeepEqual(security["scopes"], tool.scopes) {
					t.Fatalf("%s scopes = %v, want %v", tool.name, security["scopes"], tool.scopes)
				}
				require := got["inputSchema"].(map[string]any)["required"].([]any)
				if require[0] != "repository_id" {
					t.Fatalf("%s does not require repository_id: %v", tool.name, require)
				}
			}
			if got := strings.Contains(h.connectorInstructions(), "it is read-only"); got == tc.update {
				t.Fatalf("read-only instructions with update=%t: %s", tc.update, h.connectorInstructions())
			}
		})
	}
}

func TestConnectorHandoffMCPStoreDisabled(t *testing.T) {
	h, _ := connectorSetup(t, func(h *Hub) { h.EnableConnectorHandoffs(true) })
	consoleAccount(t, h, "Member", "member")
	token := connectorApproveTokens(t, h, "Member", connectorHandoffScopes,
		`,"allow_handoffs_read":true,"allow_handoffs_update":true`)["access_token"].(string)
	repo := connectorSession(t, h, "handoff-tests")["repository_id"].(string)

	for _, tc := range []struct {
		name string
		args map[string]any
		code string
	}{
		{"list_handoffs", map[string]any{"repository_id": repo}, "notes_off"},
		{"read_handoff", map[string]any{"repository_id": repo, "task": "test-key"}, "notes_off"},
		{"record_handoff", map[string]any{"repository_id": repo, "stream": "stream-test", "task": "test-key", "creation_generation": "create-test", "text": "test note body"}, "notes_off"},
		{"read_handoff", map[string]any{"task": "test-key"}, "bad_request"},
		{"record_handoff", map[string]any{"repository_id": repo, "stream": "stream-test", "text": "test note body", "author": "private-author"}, "bad_request"},
	} {
		_, payload, result := mcpTool(t, h, token, tc.name, tc.args)
		if result["isError"] != true || !strings.Contains(payload, `"code":"`+tc.code+`"`) ||
			strings.Contains(payload, "test note body") || strings.Contains(payload, "private-author") {
			t.Fatalf("%s: unwanted refusal %s", tc.name, payload)
		}
	}
}

func TestConnectorHandoffResultNoticeAndRefusals(t *testing.T) {
	h, _ := connectorSetup(t, func(h *Hub) { h.EnableConnectorHandoffs(true) })
	body := map[string]any{"text": "a handoff from another session"}
	result := h.connectorResult(handoffReadOperation, map[string]any{"untrusted_data": body})
	var decoded map[string]any
	if err := json.Unmarshal(result.StructuredContent.(json.RawMessage), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["notice"] != untrusted.NoteNotice || !reflect.DeepEqual(decoded["untrusted_data"], body) {
		t.Fatalf("handoff content was not kept inside untrusted_data: %v", decoded)
	}

	for _, tc := range []struct {
		op   string
		want string
	}{
		{handoffListOperation, "iris.handoffs.read"},
		{handoffReadOperation, "iris.handoffs.read"},
		{handoffRecordOperation, "iris.handoffs.read and iris.handoffs.update"},
	} {
		res := h.connectorToolError(tc.op, &store.Error{Code: "insufficient_scope", Message: "consent is required"})
		got := res.Meta["mcp/www_authenticate"].([]string)[0]
		if !strings.Contains(got, "grant needs "+tc.want+`"`) || !strings.Contains(got, `scope="`+connectorHandoffScopes+`"`) {
			t.Fatalf("%s scope challenge = %q", tc.op, got)
		}
	}

	conflict := &store.Error{
		Code: "conflict", Message: "the head has moved",
		Details: map[string]any{"note_id": "nt_test", "head_sequence": 7},
	}
	payload := h.connectorToolError(handoffRecordOperation, conflict).Content[0].(*mcp.TextContent).Text
	if !strings.Contains(payload, `"details":{"head_sequence":7,"note_id":"nt_test"}`) {
		t.Fatalf("missing conflict fields: %s", payload)
	}
	ordinary := h.connectorToolError("ui_access", conflict).Content[0].(*mcp.TextContent).Text
	if !strings.Contains(ordinary, `"code":"conflict"`) || strings.Contains(ordinary, `"details"`) {
		t.Fatalf("unexpected details in an ordinary conflict: %s", ordinary)
	}
}
