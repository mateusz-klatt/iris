package hub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Only the hub's own token manages connector clients, and a new client's secret is in the one
// response that creates it (ADR 045).
func TestConnectorClientsAreTheOwnersOnly(t *testing.T) {
	h, s := setup(t)
	host := request(t, s, "POST", "/v1/tokens", map[string]string{"host": "laptop"}, 200)["token"].(string)
	for _, route := range []struct{ method, path, body string }{
		{"GET", "/v1/connector/clients", ""},
		{"POST", "/v1/connector/clients", `{"name":"Claude","redirect_uris":["https://claude.ai/api/mcp/auth_callback"]}`},
		{"DELETE", "/v1/connector/clients/cc_x", ""},
	} {
		r := httptest.NewRequest(route.method, s.URL+route.path, strings.NewReader(route.body))
		r.Header.Set("Authorization", "Bearer "+host)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("a host token reached %s %s: %d", route.method, route.path, w.Code)
		}
	}
	if n := len(request(t, s, "GET", "/v1/connector/clients", nil, 200)["clients"].([]any)); n != 0 {
		t.Fatalf("a refused request registered %d clients", n)
	}

	request(t, s, "POST", "/v1/connector/clients", "not an object", 400)
	refused := request(t, s, "POST", "/v1/connector/clients", map[string]any{"name": "Claude", "redirect_uris": []string{"http://claude.ai/cb"}}, 400)
	if refused["error"].(map[string]any)["code"] != "bad_request" {
		t.Fatal(refused)
	}
	added := request(t, s, "POST", "/v1/connector/clients", map[string]any{"name": "ChatGPT", "redirect_uris": []string{"https://chatgpt.com/cb"}, "auth_method": "client_secret_post"}, 200)
	client := added["client"].(map[string]any)
	secret, _ := added["client_secret"].(string)
	// 384 random bits in unpadded base64url.
	if len(secret) != 64 || client["auth_method"] != "client_secret_post" || client["name"] != "ChatGPT" {
		t.Fatalf("unexpected registration %v", added)
	}
	listed := request(t, s, "GET", "/v1/connector/clients", nil, 200)["clients"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["client_id"] != client["client_id"] || strings.Contains(fmt.Sprint(listed), secret) {
		t.Fatalf("listed %v", listed)
	}
	id := client["client_id"].(string)
	if out := request(t, s, "DELETE", "/v1/connector/clients/"+id, nil, 200); out["removed"] != id {
		t.Fatal(out)
	}
	request(t, s, "DELETE", "/v1/connector/clients/"+id, nil, 404)
}

func TestClosedStoreConnectorErrorsStayPrivate(t *testing.T) {
	h, s := setup(t)
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/v1/connector/clients", ""},
		{"POST", "/v1/connector/clients", `{"name":"Claude","redirect_uris":["https://claude.ai/cb"]}`},
		{"DELETE", "/v1/connector/clients/cc_x", ""},
	} {
		r := httptest.NewRequest(tc.method, s.URL+tc.path, strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer test-secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 400 || strings.Contains(w.Body.String(), "closed") {
			t.Fatal(tc.path, w.Code, w.Body.String())
		}
	}
}
