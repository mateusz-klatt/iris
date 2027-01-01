package hub

import (
	"net/url"
	"reflect"
	"testing"
)

const connectorHandoffScopes = "iris.read iris.handoffs.read iris.handoffs.update offline_access"

func TestConnectorHandoffOAuthDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure []func(*Hub)
		want      []any
		refused   []string
	}{
		{
			name:    "off",
			want:    []any{"iris.read", "offline_access"},
			refused: []string{"iris.read iris.handoffs.read", "iris.read iris.handoffs.update"},
		},
		{
			name:      "read",
			configure: []func(*Hub){func(h *Hub) { h.EnableConnectorHandoffs(false) }},
			want:      []any{"iris.read", "iris.handoffs.read", "offline_access"},
			refused:   []string{connectorHandoffScopes},
		},
		{
			name:      "read and update",
			configure: []func(*Hub){func(h *Hub) { h.EnableConnectorHandoffs(true) }},
			want:      []any{"iris.read", "iris.handoffs.read", "iris.handoffs.update", "offline_access"},
			refused:   []string{"iris.read iris.handoffs.update"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := connectorSetup(t, tc.configure...)
			for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server/mcp"} {
				got := connectorJSON(t, connectorCall(h, "GET", path, "", nil))["scopes_supported"]
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("%s scopes_supported = %v, want %v", path, got, tc.want)
				}
			}
			client, _ := addConnectorClient(t, h, connectorCallback, "")
			for _, scope := range tc.refused {
				w := connectorCall(h, "GET", authorizeQuery(client.ID, func(q url.Values) { q.Set("scope", scope) }), "", nil)
				location, err := url.Parse(w.Header().Get("Location"))
				if err != nil || location.Query().Get("error") != "invalid_scope" {
					t.Fatalf("request for %q: status %d, Location %q, err %v", scope, w.Code, w.Header().Get("Location"), err)
				}
			}
		})
	}
}

func TestConnectorHandoffConsentNeedsBothTicks(t *testing.T) {
	h, _ := connectorSetup(t, func(h *Hub) { h.EnableConnectorHandoffs(true) })
	consoleAccount(t, h, "Member", "member")

	const allowRead = `,"allow_handoffs_read":true`
	const allowUpdate = `,"allow_handoffs_update":true`
	for _, tc := range []struct {
		ticks string
		want  string
	}{
		{"", "iris.read offline_access"},
		{allowUpdate, "iris.read offline_access"},
		{allowRead, "iris.read iris.handoffs.read offline_access"},
		{allowRead + allowUpdate, connectorHandoffScopes},
	} {
		got := connectorApproveTokens(t, h, "Member", connectorHandoffScopes, tc.ticks)["scope"]
		if got != tc.want {
			t.Fatalf("ticks %s: got %q, want %q", tc.ticks, got, tc.want)
		}
	}
	got := connectorApproveTokens(t, h, "Member", "iris.read offline_access", allowRead+allowUpdate)["scope"]
	if got != "iris.read offline_access" {
		t.Fatalf("approval added scopes the client did not request: %q", got)
	}
}
