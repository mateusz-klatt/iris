package hubclient

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRegistrationListPreferenceKeepsLegacyRequestBody(t *testing.T) {
	legacyRequest := SessionRequest{Client: "codex", SessionID: "test", Host: "local"}
	leanRequest := legacyRequest
	leanRequest.OmitSessionLists = true
	for _, test := range []struct {
		route        string
		legacy, lean any
	}{
		{"/v1/sessions", legacyRequest, leanRequest},
		{"/v1/sessions/outside", legacyRequest, leanRequest},
		{"/v1/shell", ShellSessionRequest{SessionRequest: legacyRequest}, ShellSessionRequest{SessionRequest: leanRequest}},
		{"/v1/shell/scoped", ScopedSessionRequest{ShellSessionRequest: ShellSessionRequest{SessionRequest: legacyRequest}}, ScopedSessionRequest{ShellSessionRequest: ShellSessionRequest{SessionRequest: leanRequest}}},
		{"/v1/sessions/succeed/exact", SucceedRequest{Client: "codex"}, SucceedRequest{Client: "codex", OmitSessionLists: true}},
	} {
		t.Run(test.route, func(t *testing.T) {
			wantBody, _ := json.Marshal(test.legacy)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || string(wantBody) != string(body) || r.URL.Path != test.route || r.Header.Get(OmitSessionListsHeader) != "true" {
					t.Errorf("unexpected registration body or header: %s %s: %v", r.URL.Path, body, err)
				}
				// An older hub ignores the header and returns the original shape.
				_, _ = io.WriteString(w, `{"execution_id":"ex_legacy","peers":[{"name":"codex-test"}],"claims":[]}`)
			}))
			t.Cleanup(server.Close)
			client := &Client{Config: staticConfig{url: server.URL}}
			var reply SessionResponse
			if err := client.Do(t.Context(), http.MethodPost, test.route, test.lean, &reply); err != nil || reply.ExecutionID != "ex_legacy" || len(reply.Peers) != 1 || reply.PeersOmitted != 0 || reply.ClaimsOmitted != 0 {
				t.Fatalf("old reply was not accepted: %+v, %v", reply, err)
			}
		})
	}
}
