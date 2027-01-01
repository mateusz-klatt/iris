package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

const (
	connectorOrigin   = "https://iris.example"
	connectorIssuer   = connectorOrigin + "/mcp"
	connectorCallback = "https://claude.ai/api/mcp/auth_callback"
	connectorVerifier = "verifier-verifier-verifier-verifier-verifier"
)

func connectorChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// connectorSetup is a hub behind its public origin, as claude.ai and ChatGPT reach it.
func connectorSetup(t *testing.T, configure ...func(*Hub)) (*Hub, string) {
	t.Helper()
	return connectorSetupClock(t, nil, configure...)
}

func connectorSetupClock(t *testing.T, clock store.Clock, configure ...func(*Hub)) (*Hub, string) {
	t.Helper()
	h, _, file := consoleSetupClock(t, clock)
	if err := h.SetPublicURL(connectorOrigin); err != nil {
		t.Fatal(err)
	}
	for _, f := range configure {
		f(h)
	}
	if err := h.EnableConnectors(); err != nil {
		t.Fatal(err)
	}
	h.SetUI(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("console page")) }))
	return h, file
}

// deadlineRecorder takes a write deadline, as the writers of net/http do.
type deadlineRecorder struct{ *httptest.ResponseRecorder }

func (deadlineRecorder) SetWriteDeadline(time.Time) error { return nil }

// connectorCall sends a request through the hub's trusted loopback proxy.
func connectorCall(h *Hub, method, target, body string, header http.Header, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://iris.example"+target, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("X-Forwarded-Proto", "https")
	for name, values := range header {
		r.Header[name] = values
	}
	for _, c := range cookies {
		if c != nil {
			r.AddCookie(c)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(deadlineRecorder{w}, r)
	return w
}

func connectorJSON(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("not JSON: %q", w.Body.String())
	}
	return out
}

// connectorBrowser signs a person in to the console at the public origin.
func connectorBrowser(t *testing.T, h *Hub, name string) consoleBrowser {
	t.Helper()
	w := connectorCall(h, "GET", "/v1/ui/login", "", nil)
	challenge := consoleBrowser{cookie: w.Result().Cookies()[0], csrf: connectorJSON(t, w)["csrf"].(string)}
	w = connectorCall(h, "POST", "/v1/ui/login", `{"username":"`+name+`","password":"`+consoleTestPassword+`"}`,
		http.Header{"Origin": {connectorOrigin}, "X-Iris-Csrf": {challenge.csrf}}, challenge.cookie)
	if w.Code != 200 {
		t.Fatal("sign-in failed", w.Code, w.Body.String())
	}
	var b consoleBrowser
	for _, c := range w.Result().Cookies() {
		if c.Name == consoleCookieName {
			b.cookie = c
		}
	}
	b.csrf = connectorJSON(t, connectorCall(h, "GET", "/v1/ui/session", "", nil, b.cookie))["csrf"].(string)
	return b
}

func (b consoleBrowser) consent(h *Hub, action, request string) *httptest.ResponseRecorder {
	return connectorCall(h, "POST", "/v1/ui/connector/"+action, `{"request":"`+request+`"}`,
		http.Header{"Origin": {connectorOrigin}, "X-Iris-Csrf": {b.csrf}}, b.cookie)
}

func authorizeQuery(clientID string, change func(url.Values)) string {
	q := url.Values{"client_id": {clientID}, "redirect_uri": {connectorCallback}, "response_type": {"code"},
		"code_challenge": {connectorChallenge(connectorVerifier)}, "code_challenge_method": {"S256"},
		"state": {"opaque state"}, "resource": {connectorIssuer}}
	if change != nil {
		change(q)
	}
	return "/mcp/authorize?" + q.Encode()
}

// pendingRequest follows an authorization request to the console and returns its request value.
func pendingRequest(t *testing.T, h *Hub, clientID string, change func(url.Values)) string {
	t.Helper()
	w := connectorCall(h, "GET", authorizeQuery(clientID, change), "", nil)
	location := w.Header().Get("Location")
	if w.Code != http.StatusFound || !strings.HasPrefix(location, connectorOrigin+"/#/connect?request=") {
		t.Fatalf("authorize answered %d %q %s", w.Code, location, w.Body.String())
	}
	return strings.TrimPrefix(location, connectorOrigin+"/#/connect?request=")
}

func basicAuth(id, secret string) http.Header {
	raw := url.QueryEscape(id) + ":" + url.QueryEscape(secret)
	return http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(raw))}, "Content-Type": {"application/x-www-form-urlencoded"}}
}

func formHeader() http.Header {
	return http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
}

func addConnectorClient(t *testing.T, h *Hub, redirect, method string) (store.ConnectorClient, string) {
	t.Helper()
	client, secret, err := h.store.AddConnectorClient(t.Context(), "Claude", []string{redirect}, method)
	if err != nil {
		t.Fatal(err)
	}
	return client, secret
}

func TestConnectorsAreOffByDefault(t *testing.T) {
	h, _, _ := consoleSetup(t)
	if err := h.EnableConnectors(); err == nil || !strings.Contains(err.Error(), "--public-url") {
		t.Fatal("connectors turned on without an issuer", err)
	}
	if err := h.SetPublicURL(connectorOrigin); err != nil {
		t.Fatal(err)
	}
	h.SetUI(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("console page")) }))
	consoleAccount(t, h, "Person", "member")
	b := connectorBrowser(t, h, "Person")
	// Every connector path is an unknown path: the console's static handler answers it, with the
	// same headers and the same Origin check as any other path.
	for _, tc := range []struct{ method, path string }{
		{"GET", "/.well-known/oauth-protected-resource/mcp"},
		{"GET", "/mcp/.well-known/oauth-authorization-server"},
		{"GET", "/.well-known/openid-configuration"},
		{"GET", "/mcp/authorize?client_id=x&redirect_uri=y"},
		{"POST", "/mcp/token"},
		{"POST", "/mcp/revoke"},
		{"GET", "/mcp"},
		{"POST", "/mcp"},
		{"POST", "/mcp/"},
	} {
		w := connectorCall(h, tc.method, tc.path, "", nil)
		if w.Code != 200 || w.Body.String() != "console page" || w.Header().Get("Referrer-Policy") != "" {
			t.Fatal(tc.path, w.Code, w.Body.String())
		}
		if w := connectorCall(h, tc.method, tc.path, "", http.Header{"Origin": {"https://claude.ai"}}); w.Code != 401 {
			t.Fatal("a cross-site request skipped the Origin check while connectors are off", tc.path, w.Code)
		}
	}
	w := b.consent(h, "request", "x")
	if w.Code != 404 || !strings.Contains(w.Body.String(), "unknown console route") {
		t.Fatal("consent API while off", w.Code, w.Body.String())
	}
	if session := connectorJSON(t, connectorCall(h, "GET", "/v1/ui/session", "", nil, b.cookie)); session["connectors"] != false {
		t.Fatal("the console was told connectors are on", session)
	}
	if err := h.EnableConnectors(); err != nil {
		t.Fatal(err)
	}
	if session := connectorJSON(t, connectorCall(h, "GET", "/v1/ui/session", "", nil, b.cookie)); session["connectors"] != true {
		t.Fatal("the console was not told connectors are on", session)
	}
}

func TestDisabledConnectorDiscoveryRootMatchesUnknownPath(t *testing.T) {
	h, _, _ := consoleSetup(t)
	if err := h.SetPublicURL(connectorOrigin); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"GET", "HEAD", "POST"} {
		want := connectorCall(h, method, "/unknown-path", "", nil)
		for _, path := range []string{"/.well-known", "/.well-known/", "/mcp", "/mcp/"} {
			got := connectorCall(h, method, path, "", nil)
			if got.Code != want.Code || !reflect.DeepEqual(got.Header(), want.Header()) || got.Body.String() != want.Body.String() {
				t.Errorf("disabled %s %s returned %d, want the unknown-path response (%d)", method, path, got.Code, want.Code)
			}
		}
	}
}

func TestConnectorDiscovery(t *testing.T) {
	h, _ := connectorSetup(t)
	resource := map[string]any{
		"resource": connectorIssuer, "authorization_servers": []any{connectorIssuer}, "resource_name": "Iris",
		"scopes_supported": []any{"iris.read", "offline_access"}, "bearer_methods_supported": []any{"header"},
	}
	methods := []any{"client_secret_basic", "client_secret_post"}
	server := map[string]any{
		"issuer": connectorIssuer, "authorization_endpoint": connectorIssuer + "/authorize",
		"token_endpoint": connectorIssuer + "/token", "revocation_endpoint": connectorIssuer + "/revoke",
		"response_types_supported": []any{"code"}, "response_modes_supported": []any{"query"},
		"grant_types_supported":            []any{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported": []any{"S256"}, "token_endpoint_auth_methods_supported": methods,
		"revocation_endpoint_auth_methods_supported": methods, "scopes_supported": []any{"iris.read", "offline_access"},
		"authorization_response_iss_parameter_supported": true,
	}
	for path, want := range map[string]map[string]any{
		"/.well-known/oauth-protected-resource/mcp":   resource,
		"/mcp/.well-known/oauth-protected-resource":   resource,
		"/.well-known/oauth-protected-resource":       resource,
		"/.well-known/oauth-authorization-server/mcp": server,
		"/mcp/.well-known/oauth-authorization-server": server,
	} {
		// A browser on the assistant's site may fetch these, so another Origin is not refused.
		w := connectorCall(h, "GET", path, "", http.Header{"Origin": {"https://claude.ai"}})
		if w.Code != 200 || !reflect.DeepEqual(connectorJSON(t, w), want) {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		for header, value := range map[string]string{"Cache-Control": "no-store", "Pragma": "no-cache", "Referrer-Policy": "no-referrer"} {
			if w.Header().Get(header) != value {
				t.Fatalf("%s: %s is %q", path, header, w.Header().Get(header))
			}
		}
	}
	// OpenID discovery, other well-known paths and unknown paths under /mcp/ are absent, not
	// the console page. The root authorization server form would name the issuer <origin>, not
	// <origin>/mcp (RFC 8414 3.3), so it is absent too.
	for _, path := range []string{"/.well-known/oauth-authorization-server", "/.well-known/openid-configuration", "/.well-known/openid-configuration/mcp", "/mcp/.well-known/openid-configuration", "/mcp/other"} {
		if w := connectorCall(h, "GET", path, "", nil); w.Code != 404 || connectorJSON(t, w)["error"] != "not_found" {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	if w := connectorCall(h, "GET", "/mcp/%0Aauthorize", "", nil); w.Code != 400 || connectorJSON(t, w)["error"] != "invalid_request" {
		t.Fatalf("a control character reached routing: %d", w.Code)
	}
	// The console's routes keep the same-origin check, and other hosts stay refused.
	if w := connectorCall(h, "POST", "/v1/ui/connector/request", `{}`, http.Header{"Origin": {"https://claude.ai"}}); w.Code != 401 {
		t.Fatal("a cross-site console call passed the Origin check", w.Code)
	}
	r := httptest.NewRequest("GET", "http://evil.example/.well-known/oauth-protected-resource/mcp", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal("an unknown Host reached discovery", w.Code)
	}
}

func TestConnectorAuthorizationCodeFlow(t *testing.T) {
	h, _ := connectorSetup(t)
	consoleAccount(t, h, "Person", "member")
	client, secret := addConnectorClient(t, h, connectorCallback, "")
	var logs bytes.Buffer
	h.Log, h.AccessLog = log.New(&logs, "", 0), true

	// A navigation from the assistant's site logs the redirect even if an owner bearer
	// happens to be present. The access line carries the fixed authorize label.
	w := connectorCall(h, "GET", authorizeQuery(client.ID, nil), "", http.Header{"Origin": {"https://claude.ai"}, "Authorization": {"Bearer test-secret"}})
	if w.Code != http.StatusFound || logs.String() != "connector access: method=\"GET\" route=\"authorize\" status=302\n" {
		t.Fatalf("authorize %d, expected one redirect log with the authorize label", w.Code)
	}
	request := pendingRequest(t, h, client.ID, nil)

	// Consent needs a signed-in person, the console's CSRF token and its exact Origin.
	if w := (consoleBrowser{}).consent(h, "request", request); w.Code != 401 {
		t.Fatal("consent without a session", w.Code)
	}
	b := connectorBrowser(t, h, "Person")
	if w := (consoleBrowser{cookie: b.cookie, csrf: "wrong"}).consent(h, "approve", request); w.Code != 403 {
		t.Fatal("approval without CSRF", w.Code)
	}
	w = b.consent(h, "request", request)
	consent := connectorJSON(t, w)
	if w.Code != 200 || consent["client_name"] != "Claude" || !reflect.DeepEqual(consent["scopes"], []any{"iris.read", "offline_access"}) {
		t.Fatalf("consent %d %v", w.Code, consent)
	}
	if w := b.consent(h, "request", "unknown"); w.Code != 404 {
		t.Fatal("unknown request", w.Code)
	}
	if w := connectorCall(h, "POST", "/v1/ui/connector/approve", `{"request":1}`, http.Header{"Origin": {connectorOrigin}, "X-Iris-Csrf": {b.csrf}}, b.cookie); w.Code != 400 {
		t.Fatal("malformed approval", w.Code)
	}
	w = b.consent(h, "approve", request)
	redirect, err := url.Parse(connectorJSON(t, w)["redirect_to"].(string))
	if err != nil || w.Code != 200 || redirect.Scheme+"://"+redirect.Host+redirect.Path != connectorCallback {
		t.Fatalf("approve %d %s", w.Code, w.Body.String())
	}
	q := redirect.Query()
	if q.Get("state") != "opaque state" || q.Get("iss") != connectorIssuer || q.Get("code") == "" || len(q) != 3 {
		t.Fatalf("callback %v", q)
	}
	if w := b.consent(h, "approve", request); w.Code != 404 {
		t.Fatal("a request was decided twice", w.Code)
	}

	exchange := url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "code_verifier": {connectorVerifier},
		"redirect_uri": {connectorCallback}, "resource": {connectorIssuer}}
	// RFC 6749 2.3.1: the Basic user and password are form-encoded first, so %63 is "c".
	header := basicAuth(client.ID, secret)
	header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("%63"+client.ID[1:]+":"+secret)))
	header.Set("Origin", "https://claude.ai")
	w = connectorCall(h, "POST", "/mcp/token", exchange.Encode(), header)
	tokens := connectorJSON(t, w)
	if w.Code != 200 || tokens["token_type"] != "Bearer" || tokens["expires_in"] != float64(900) || tokens["scope"] != "iris.read offline_access" ||
		tokens["access_token"] == "" || tokens["refresh_token"] == "" || w.Header().Get("Pragma") != "no-cache" {
		t.Fatalf("token %d %v", w.Code, tokens)
	}
	identity, err := h.store.AuthenticateConnectorToken(t.Context(), tokens["access_token"].(string), connectorIssuer)
	if err != nil || identity.Account.Username != "Person" || identity.ClientID != client.ID {
		t.Fatal("the access token does not act as the approving person", err)
	}

	// The registered method is the only one accepted, and a wrong secret is invalid_client.
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens["refresh_token"].(string)}, "resource": {connectorIssuer}}
	post := url.Values{"client_id": {client.ID}, "client_secret": {secret}}
	for k, v := range refresh {
		post[k] = v
	}
	for _, tc := range []struct {
		body   string
		header http.Header
	}{
		{post.Encode(), formHeader()},
		{refresh.Encode(), basicAuth(client.ID, "wrong")},
	} {
		w := connectorCall(h, "POST", "/mcp/token", tc.body, tc.header)
		if w.Code != 401 || connectorJSON(t, w)["error"] != "invalid_client" || w.Header().Get("WWW-Authenticate") != `Basic realm="iris"` {
			t.Fatal("client authentication", w.Code, w.Body.String())
		}
	}
	w = connectorCall(h, "POST", "/mcp/token", refresh.Encode(), basicAuth(client.ID, secret))
	rotated := connectorJSON(t, w)
	if w.Code != 200 || rotated["refresh_token"] == tokens["refresh_token"] || rotated["access_token"] == tokens["access_token"] {
		t.Fatalf("refresh %d %v", w.Code, rotated)
	}
	refresh.Set("refresh_token", rotated["refresh_token"].(string))
	w = connectorCall(h, "POST", "/mcp/token", refresh.Encode(), header)
	if w.Code != http.StatusTooManyRequests || connectorJSON(t, w)["error"] != "temporarily_unavailable" || w.Header().Get("Retry-After") == "" {
		t.Fatalf("immediate refresh did not send a retryable quota refusal, status %d", w.Code)
	}

	// Revocation answers 200 for a token it does not know and revokes the grant of one it does.
	for _, token := range []string{"unknown", tokens["access_token"].(string)} {
		w := connectorCall(h, "POST", "/mcp/revoke", url.Values{"token": {token}}.Encode(), basicAuth(client.ID, secret))
		if w.Code != 200 || w.Body.String() != "{}\n" {
			t.Fatal("revoke", w.Code, w.Body.String())
		}
	}
	if _, err := h.store.AuthenticateConnectorToken(t.Context(), rotated["access_token"].(string), connectorIssuer); err == nil {
		t.Fatal("a revoked grant still authenticates")
	}
	refresh.Set("refresh_token", rotated["refresh_token"].(string))
	w = connectorCall(h, "POST", "/mcp/token", refresh.Encode(), header)
	if w.Code != http.StatusBadRequest || connectorJSON(t, w)["error"] != "invalid_grant" {
		t.Fatal("a revoked grant still refreshes")
	}
}

func TestConnectorAccessLogOmitsQueriesAndCredentials(t *testing.T) {
	h, _ := connectorSetup(t)
	var logs bytes.Buffer
	h.Log = log.New(&logs, "", 0)
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	header := http.Header{
		"Authorization": {"Bearer synthetic-private-credential"},
		"X-Private":     {"synthetic-private-header"},
	}
	for _, tc := range []struct {
		method, target, route string
		status                int
	}{
		{"GET", "/.well-known/oauth-protected-resource?state=synthetic-private-query", "protected_resource", 200},
		{"GET", "/mcp/authorize?code=synthetic-private-query", "authorize", 400},
		{"POST", "/mcp", "mcp", 401},
		{"POST", "/mcp?token=synthetic-private-query", "mcp", 404},
		{"GET", "/mcp/%0Aauthorize?code=synthetic-private-query", "unknown", 400},
	} {
		logs.Reset()
		if w := connectorCall(h, tc.method, tc.target, "", header); w.Code != tc.status {
			t.Fatalf("%s %s returned %d, want %d", tc.method, tc.route, w.Code, tc.status)
		}
		want := fmt.Sprintf("connector access: method=%q route=%q status=%d\n", tc.method, tc.route, tc.status)
		if tc.status >= http.StatusBadRequest {
			want = fmt.Sprintf("connector access: method=%q route=%q status=%d suppressed=0\n", tc.method, tc.route, tc.status)
		}
		if logs.String() != want {
			t.Errorf("%s %s did not emit one route-labeled log with status %d", tc.method, tc.route, tc.status)
		}
		now = now.Add(time.Minute)
	}
}

func TestConnectorAccessLogRecordsPanics(t *testing.T) {
	h, _ := connectorSetup(t)
	var logs bytes.Buffer
	h.Log = log.New(&logs, "", 0)
	const path = "/mcp/panic"
	cause := fmt.Errorf("synthetic panic cause")
	h.mux.HandleFunc("GET "+path, func(http.ResponseWriter, *http.Request) { panic(cause) })
	defer func() {
		if recovered := recover(); recovered != cause {
			t.Errorf("net/http would recover %v, want the original panic", recovered)
		}
		if logs.String() != "connector access: method=\"GET\" route=\"unknown\" status=panic\n" {
			t.Error("access log did not record a route-labeled panic outcome")
		}
	}()
	connectorCall(h, "GET", path, "", nil)
}

func TestConnectorAccessLogBoundsRefusedFloods(t *testing.T) {
	h, _ := connectorSetup(t)
	var logs bytes.Buffer
	h.Log = log.New(&logs, "", 0)
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	h.Limits.AddressPerMinute = 1
	const discovery = "/.well-known/oauth-protected-resource"
	for range 24 {
		r := httptest.NewRequest("GET", "http://wrong.example"+discovery, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(deadlineRecorder{w}, r)
		// The Host refusal uses the RFC 6749 5.2 shape like every other connector refusal.
		if w.Code != http.StatusUnauthorized || w.Header().Get("Content-Type") != "application/json" ||
			!reflect.DeepEqual(connectorJSON(t, w), map[string]any{"error": "invalid_request", "error_description": "Host is not allowed"}) {
			t.Fatalf("wrong Host returned %d %q, want a 401 OAuth refusal", w.Code, w.Body.String())
		}
	}
	if logs.Len() != 0 {
		t.Error("requests refused by the Host check wrote to the log")
	}
	logs.Reset()
	// Each window logs its first refusal with the count left out since the previous line:
	// none before the first window, then the 47 refusals after the first window's sample.
	for window, suppressed := range []int{0, 47} {
		if w := connectorCall(h, "GET", discovery, "", nil); w.Code != http.StatusOK {
			t.Fatalf("discovery got %d, want 200", w.Code)
		}
		for i := range 24 {
			if w := connectorCall(h, "GET", discovery, "", nil); w.Code != http.StatusTooManyRequests {
				t.Fatalf("over-quota discovery got %d, want 429", w.Code)
			}
			if w := connectorCall(h, "GET", "/mcp", "", nil); w.Code != http.StatusMethodNotAllowed {
				t.Fatalf("MCP request %d with a refused method got %d, want 405", i, w.Code)
			}
		}
		want := fmt.Sprintf("connector access: method=\"GET\" route=\"protected_resource\" status=200\n"+
			"connector access: method=\"GET\" route=\"protected_resource\" status=429 suppressed=%d\n", suppressed)
		if logs.String() != want {
			t.Errorf("window %d logged %q, want one success and one sampled refusal carrying suppressed=%d", window, logs.String(), suppressed)
		}
		logs.Reset()
		now = now.Add(time.Minute)
	}
}

// A refusal that answers below 400, and the bare discovery root, share the refusal sampler.
func TestConnectorAccessLogSamplesEveryRefusalPath(t *testing.T) {
	h, _ := connectorSetup(t)
	consoleAccount(t, h, "Person", "member")
	access, _, clientID, _ := connectorAccessToken(t, h, "Person")
	var logs bytes.Buffer
	h.Log = log.New(&logs, "", 0)
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	for range 24 {
		r := httptest.NewRequest("GET", "http://wrong.example/.well-known", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(deadlineRecorder{w}, r)
		if w.Code != http.StatusUnauthorized || !reflect.DeepEqual(connectorJSON(t, w), map[string]any{"error": "invalid_request", "error_description": "Host is not allowed"}) {
			t.Fatalf("the discovery root with a wrong Host returned %d %q, want a 401 OAuth refusal", w.Code, w.Body.String())
		}
	}
	if logs.Len() != 0 {
		t.Errorf("the discovery root's Host refusals wrote %q", logs.String())
	}
	refusedAuthorize := authorizeQuery(clientID, func(q url.Values) { q.Del("response_type") })
	listen := mcpRequest("subscriptions/listen", 1, nil)
	fleet := mcpRequest("tools/call", 1, map[string]any{"name": "fleet", "arguments": map[string]any{}})
	grant := h.store.ConnectorTokenCandidate(access, connectorIssuer)
	const flood = 12
	suppressed := 0
	for _, tc := range []struct {
		method, route string
		status        int
		send          func() *httptest.ResponseRecorder
	}{
		{"GET", "unknown", http.StatusNotFound, func() *httptest.ResponseRecorder { return connectorCall(h, "GET", "/.well-known", "", nil) }},
		{"GET", "authorize", http.StatusFound, func() *httptest.ResponseRecorder { return connectorCall(h, "GET", refusedAuthorize, "", nil) }},
		{"POST", "mcp", http.StatusOK, func() *httptest.ResponseRecorder { return connectorCall(h, "POST", "/mcp", listen, mcpHeader(access)) }},
		// The grant already runs its two tools, so the call is refused with a tool error.
		{"POST", "mcp", http.StatusOK, func() *httptest.ResponseRecorder {
			h.connectorMu.Lock()
			h.mcpToolCounts[grant] = 2
			h.connectorMu.Unlock()
			w := connectorCall(h, "POST", "/mcp", fleet, mcpHeader(access))
			if !strings.Contains(w.Body.String(), "rate_limited") {
				t.Fatalf("the busy grant's tool call returned %s", w.Body.String())
			}
			return w
		}},
		// A reply over the response cap is replaced by a JSON-RPC error.
		{"POST", "mcp", http.StatusOK, func() *httptest.ResponseRecorder {
			h.connectorMu.Lock()
			delete(h.mcpToolCounts, grant)
			h.connectorMu.Unlock()
			h.mcpEndpoint = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(strings.Repeat("x", connectorResponseLimit+1)))
			})
			w := connectorCall(h, "POST", "/mcp", fleet, mcpHeader(access))
			if !strings.Contains(w.Body.String(), "-32000") {
				t.Fatalf("the oversized reply returned %s", w.Body.String())
			}
			return w
		}},
	} {
		logs.Reset()
		for range flood {
			if w := tc.send(); w.Code != tc.status {
				t.Fatalf("%s refusal returned %d, want %d", tc.route, w.Code, tc.status)
			}
		}
		want := fmt.Sprintf("connector access: method=%q route=%q status=%d suppressed=%d\n", tc.method, tc.route, tc.status, suppressed)
		if logs.String() != want {
			t.Errorf("a %s refusal flood logged %q, want one sampled line", tc.route, logs.String())
		}
		suppressed = flood - 1
		now = now.Add(time.Minute)
	}
}

// OAuth 2.1 drops redirect_uri from the code exchange. Without it the code stays bound to its
// own redirect URI. A sent one must match byte for byte, and an empty one is refused.
func TestConnectorCodeExchangeMayOmitRedirectURI(t *testing.T) {
	h, _ := connectorSetup(t)
	consoleAccount(t, h, "Person", "member")
	client, secret := addConnectorClient(t, h, connectorCallback, "")
	browser := connectorBrowser(t, h, "Person")
	code := func() string {
		t.Helper()
		redirect, err := url.Parse(connectorJSON(t, browser.consent(h, "approve", pendingRequest(t, h, client.ID, nil)))["redirect_to"].(string))
		if err != nil {
			t.Fatal(err)
		}
		return redirect.Query().Get("code")
	}
	exchange := func(redirect []string) *httptest.ResponseRecorder {
		form := url.Values{"grant_type": {"authorization_code"}, "code": {code()}, "code_verifier": {connectorVerifier}, "resource": {connectorIssuer}}
		if redirect != nil {
			form["redirect_uri"] = redirect
		}
		return connectorCall(h, "POST", "/mcp/token", form.Encode(), basicAuth(client.ID, secret))
	}
	w := exchange(nil)
	if w.Code != http.StatusOK {
		t.Fatalf("a redemption without redirect_uri got %d %s", w.Code, w.Body.String())
	}
	mcpTool(t, h, connectorJSON(t, w)["access_token"].(string), "whoami", nil)
	for _, tc := range []struct {
		redirect []string
		code     string
	}{
		{[]string{connectorCallback + "?other"}, "invalid_grant"},
		{[]string{""}, "invalid_request"},
	} {
		w := exchange(tc.redirect)
		if w.Code != http.StatusBadRequest || connectorJSON(t, w)["error"] != tc.code {
			t.Errorf("redirect_uri %q got %d %s, want %s", tc.redirect[0], w.Code, w.Body.String(), tc.code)
		}
	}
}

func TestConnectorRefreshMayOmitResource(t *testing.T) {
	h, _ := connectorSetup(t)
	consoleAccount(t, h, "Person", "member")
	_, refresh, clientID, secret := connectorAccessToken(t, h, "Person")
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "resource": {connectorIssuer + "/other"}}
	// A resource that is sent must match, and refusing another one spends nothing.
	w := connectorCall(h, "POST", "/mcp/token", form.Encode(), basicAuth(clientID, secret))
	if w.Code != http.StatusBadRequest || connectorJSON(t, w)["error"] != "invalid_target" {
		t.Fatalf("a refresh for another resource got %d %s", w.Code, w.Body.String())
	}
	form.Del("resource")
	w = connectorCall(h, "POST", "/mcp/token", form.Encode(), basicAuth(clientID, secret))
	if w.Code != http.StatusOK {
		t.Fatalf("a refresh without resource got %d %s", w.Code, w.Body.String())
	}
	// The new token is still bound to the grant's resource.
	access := connectorJSON(t, w)["access_token"].(string)
	mcpTool(t, h, access, "whoami", nil)
	if _, err := h.store.AuthenticateConnectorToken(t.Context(), access, connectorIssuer+"/other"); err == nil {
		t.Fatal("the new token authenticated for another resource")
	}
}

func TestConnectorFloodBoundsAccessLogVolume(t *testing.T) {
	h, _ := connectorSetup(t)
	consoleAccount(t, h, "Person", "member")
	token, _, _, _ := connectorAccessToken(t, h, "Person")
	var logs bytes.Buffer
	h.Log = log.New(&logs, "", 0)
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	h.rates = map[string]window{}
	h.Limits.TokenPerMinute = 1
	h.Limits.AddressPerMinute = 1
	list := mcpRequest("tools/list", 1, nil)
	path := "/mcp/" + strings.Repeat("synthetic-segment", 256)
	if got := connectorCall(h, strings.Repeat("SYNTHETIC", 32), path, "", nil).Code; got != 404 {
		t.Fatalf("unknown route status %d", got)
	}
	if got := logs.String(); got != "connector access: method=\"other\" route=\"unknown\" status=404 suppressed=0\n" {
		t.Error("unknown path did not get a fixed-size route label")
	}
	logs.Reset()
	now = now.Add(time.Minute)
	for i := range 40 {
		want := http.StatusTooManyRequests
		if i == 0 {
			want = http.StatusOK
		}
		if got := connectorCall(h, "POST", "/mcp", list, mcpHeader(token)).Code; got != want {
			t.Fatalf("allowed Host request %d returned %d, want %d", i, got, want)
		}
	}
	const want = "connector access: method=\"POST\" route=\"mcp\" status=200\nconnector access: method=\"POST\" route=\"mcp\" status=429 suppressed=0\n"
	if logs.String() != want {
		t.Error("allowed Host flood did not log one success and one sampled 429 with fixed route labels")
	}
}

func TestConnectorRejectsReservedCallbackQueryKeys(t *testing.T) {
	h, file := connectorSetup(t)
	for _, key := range []string{"state", "iss", "code", "error", "error_description", "error_uri", "%73tate", "error%5furi", "iss%zz", "x=1;state"} {
		callback := connectorCallback + "?" + key + "=value"
		body, _ := json.Marshal(map[string]any{"name": "Callback", "redirect_uris": []string{callback}})
		w := connectorCall(h, "POST", "/v1/connector/clients", string(body), http.Header{"Authorization": {"Bearer test-secret"}})
		if w.Code != http.StatusBadRequest {
			t.Errorf("owner registration accepted query key %q with status %d", key, w.Code)
		}
	}
	addConnectorClient(t, h, connectorCallback+"?return=%2Fwelcome%3Fstate%3Dset&%78=1", "")
	client, _ := addConnectorClient(t, h, connectorCallback, "")
	legacy := connectorCallback + "?%63ode=legacy"
	callbacks, _ := json.Marshal([]string{legacy})
	consoleDB(t, file, "UPDATE ConnectorClient SET redirect_uris=? WHERE id=?", string(callbacks), client.ID)
	w := connectorCall(h, "GET", authorizeQuery(client.ID, func(q url.Values) { q.Set("redirect_uri", legacy) }), "", nil)
	if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
		t.Error("authorize redirected to a legacy callback that conflicts with OAuth response keys")
	}
}

func TestConnectorForeignAndUnknownCredentialsReturnSameError(t *testing.T) {
	h, _ := connectorSetup(t)
	consoleAccount(t, h, "Person", "member")
	_, refresh, issuedTo, _ := connectorAccessToken(t, h, "Person")
	client, secret := addConnectorClient(t, h, connectorCallback, "")
	w := connectorBrowser(t, h, "Person").consent(h, "approve", pendingRequest(t, h, issuedTo, nil))
	redirect, err := url.Parse(connectorJSON(t, w)["redirect_to"].(string))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		form       url.Values
		key, value string
	}{
		{url.Values{"grant_type": {"authorization_code"}, "code_verifier": {connectorVerifier}, "redirect_uri": {connectorCallback}, "resource": {connectorIssuer}}, "code", redirect.Query().Get("code")},
		{url.Values{"grant_type": {"refresh_token"}, "resource": {connectorIssuer}}, "refresh_token", refresh},
	} {
		call := func(value string) *httptest.ResponseRecorder {
			tc.form.Set(tc.key, value)
			return connectorCall(h, "POST", "/mcp/token", tc.form.Encode(), basicAuth(client.ID, secret))
		}
		foreign, unknown := call(tc.value), call("unissued-credential")
		if foreign.Code != 400 || unknown.Code != 400 || connectorJSON(t, unknown)["error"] != "invalid_grant" || foreign.Body.String() != unknown.Body.String() {
			t.Errorf("foreign and unknown %s did not get identical invalid_grant responses", tc.key)
		}
	}
}

func TestConnectorDenialAndCallbackQuery(t *testing.T) {
	h, _ := connectorSetup(t)
	consoleAccount(t, h, "Person", "member")
	// A callback with its own query keeps it byte for byte and gains parameters after it.
	callback := "https://chatgpt.com/connector/cb?x=%7e1"
	client, _ := addConnectorClient(t, h, callback, "client_secret_post")
	b := connectorBrowser(t, h, "Person")
	request := pendingRequest(t, h, client.ID, func(q url.Values) { q.Set("redirect_uri", callback); q.Del("state") })
	t.Run("consent details preserve the registered redirect URI", func(t *testing.T) {
		w := b.consent(h, "request", request)
		if got := connectorJSON(t, w)["redirect_uri"]; w.Code != http.StatusOK || got != callback {
			t.Fatalf("consent details returned %d and redirect_uri %v, want %q", w.Code, got, callback)
		}
	})
	w := b.consent(h, "deny", request)
	if w.Code != 200 || connectorJSON(t, w)["redirect_to"] != callback+"&error=access_denied&iss="+url.QueryEscape(connectorIssuer) {
		t.Fatal("deny", w.Code, w.Body.String())
	}
	if w := b.consent(h, "approve", request); w.Code != 404 {
		t.Fatal("a denied request was approved", w.Code)
	}
	// A present but empty state is treated as absent on success, as it is on error.
	request = pendingRequest(t, h, client.ID, func(q url.Values) { q.Set("redirect_uri", callback); q.Set("state", "") })
	w = b.consent(h, "approve", request)
	approved, err := url.Parse(connectorJSON(t, w)["redirect_to"].(string))
	if err != nil || w.Code != 200 || approved.Query().Has("state") || approved.Query().Get("code") == "" {
		t.Fatal("approve without state", w.Code, w.Body.String())
	}
	w = connectorCall(h, "GET", authorizeQuery(client.ID, func(q url.Values) { q.Set("redirect_uri", callback); q.Set("state", ""); q.Del("response_type") }), "", nil)
	refused, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusFound || refused.Query().Has("state") || refused.Query().Get("error") != "invalid_request" {
		t.Fatal("refusal without state", w.Code, w.Header().Get("Location"))
	}
}

// A registered URI keeps its own query byte for byte, including one that already ends in a
// separator.
func TestConnectorCallbackURL(t *testing.T) {
	params := url.Values{"code": {"c d"}}
	for registered, want := range map[string]string{
		"https://a.example/cb":         "https://a.example/cb?code=c+d",
		"https://a.example/cb?":        "https://a.example/cb?code=c+d",
		"https://a.example/cb?x=%7e1":  "https://a.example/cb?x=%7e1&code=c+d",
		"https://a.example/cb?x=1&":    "https://a.example/cb?x=1&code=c+d",
		"https://a.example/cb?x=?":     "https://a.example/cb?x=?&code=c+d",
		"https://a.example/cb?x=a?b=c": "https://a.example/cb?x=a?b=c&code=c+d",
	} {
		if got := callbackURL(registered, params); got != want {
			t.Fatalf("%s: %s", registered, got)
		}
	}
}

func TestConnectorCredentialsAreBoundToTheCurrentPublicOrigin(t *testing.T) {
	h, _ := connectorSetup(t)
	consoleAccount(t, h, "Person", "member")
	client, secret := addConnectorClient(t, h, connectorCallback, "")
	b := connectorBrowser(t, h, "Person")
	pending := pendingRequest(t, h, client.ID, nil)
	exchange := func() url.Values {
		t.Helper()
		w := b.consent(h, "approve", pendingRequest(t, h, client.ID, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("approve at the original origin: %d", w.Code)
		}
		callback, err := url.Parse(connectorJSON(t, w)["redirect_to"].(string))
		if err != nil {
			t.Fatal("invalid callback after approval")
		}
		return url.Values{"grant_type": {"authorization_code"}, "code": {callback.Query().Get("code")},
			"code_verifier": {connectorVerifier}, "redirect_uri": {connectorCallback}, "resource": {connectorIssuer}}
	}
	header := basicAuth(client.ID, secret)
	w := connectorCall(h, "POST", "/mcp/token", exchange().Encode(), header)
	if w.Code != http.StatusOK {
		t.Fatalf("exchange at the original origin: %d", w.Code)
	}
	tokens := connectorJSON(t, w)
	code := exchange()

	const nextOrigin = "https://other.example"
	next := New(h.store, "test-secret", nil)
	next.console = h.console
	if err := next.SetPublicURL(nextOrigin); err != nil {
		t.Fatal(err)
	}
	if err := next.EnableConnectors(); err != nil {
		t.Fatal(err)
	}
	atNextOrigin := func(method, path, body string, headers http.Header, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, nextOrigin+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header = headers.Clone()
		r.Header.Set("X-Forwarded-Proto", "https")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		next.ServeHTTP(w, r)
		return w
	}
	session := atNextOrigin("GET", "/v1/ui/session", "", http.Header{}, b.cookie)
	if session.Code != http.StatusOK {
		t.Fatalf("the console session did not survive changing the origin: %d", session.Code)
	}
	for _, action := range []string{"request", "approve", "deny"} {
		w := atNextOrigin("POST", "/v1/ui/connector/"+action, `{"request":"`+pending+`"}`,
			http.Header{"Origin": {nextOrigin}, "X-Iris-Csrf": {b.csrf}}, b.cookie)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s accepted a request signed for the former origin: %d", action, w.Code)
		}
	}
	w = atNextOrigin("POST", "/mcp/token", code.Encode(), header, nil)
	if w.Code != http.StatusBadRequest || connectorJSON(t, w)["error"] != "invalid_target" {
		t.Errorf("code for the former origin: %d", w.Code)
	}
	for _, resource := range []string{connectorIssuer, nextOrigin + "/mcp", "absent"} {
		refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens["refresh_token"].(string)}, "resource": {resource}}
		if resource == "absent" {
			refresh.Del("resource")
		}
		w = atNextOrigin("POST", "/mcp/token", refresh.Encode(), header, nil)
		if w.Code != http.StatusBadRequest || connectorJSON(t, w)["error"] != "invalid_target" {
			t.Errorf("refresh for resource %s: %d", resource, w.Code)
		}
	}
	access := tokens["access_token"].(string)
	if _, err := next.store.AuthenticateConnectorToken(t.Context(), access, next.connectorIssuer()); err == nil {
		t.Fatal("the access token authenticated on the new origin")
	}
	if _, err := next.store.CallAuthorized(t.Context(), store.ConnectorPrincipalFor(access, next.connectorIssuer()), "ui_overview", store.Request{}); err == nil {
		t.Fatal("the connector performed an operation on the new origin")
	}
	if _, err := h.store.AuthenticateConnectorToken(t.Context(), access, connectorIssuer); err != nil {
		t.Fatalf("the resource mismatch changed the old grant: %v", err)
	}
}

func TestConnectorRejectedTrafficNeverReachesTheWriter(t *testing.T) {
	h, _ := connectorSetup(t)
	h.Limits.AddressPerMinute = 6
	writes := 0
	ctx := store.WithLockObserver(t.Context(), func(_, _ time.Duration) { writes++ })
	call := func(method, path, body, authorization string, status int, code string) {
		t.Helper()
		r := httptest.NewRequest(method, connectorOrigin+path, strings.NewReader(body)).WithContext(ctx)
		r.Header.Set("Authorization", authorization)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status || code != "" && connectorJSON(t, w)["error"] != code {
			t.Errorf("%s %s: status %d, want %d %s", method, path, w.Code, status, code)
		}
	}
	call("GET", "/mcp/authorize", "", "Bearer unknown", 400, "invalid_request")
	call("POST", "/mcp/token", "", "Bearer unknown", 401, "invalid_client")
	call("POST", "/mcp/revoke", "token=unknown&client_id=unknown&client_secret=synthetic", "", 401, "invalid_client")
	call("POST", "/mcp", "", "Bearer unknown", 401, "invalid_token")
	call("GET", "/.well-known/oauth-protected-resource", "", "Bearer unknown", 200, "")
	call("GET", "/mcp/authorize", "", "Bearer test-secret", 400, "invalid_request")
	call("POST", "/mcp/token", "", "Bearer unknown", 429, "temporarily_unavailable")
	call("POST", "/mcp/revoke", "", "Bearer test-secret", 429, "temporarily_unavailable")
	call("POST", "/mcp", "", "Bearer unknown", 429, "temporarily_unavailable")
	call("GET", "/", "", "", 200, "")
	if writes != 0 {
		t.Fatalf("connector traffic entered the writer %d times", writes)
	}
}

func TestConnectorAuthorizeRefusals(t *testing.T) {
	h, file := connectorSetup(t)
	client, _ := addConnectorClient(t, h, connectorCallback, "")
	// Without a known client and its exact redirect URI the hub answers itself and never redirects.
	for name, target := range map[string]string{
		"malformed":         "/mcp/authorize?client_id=%zz",
		"no client":         authorizeQuery(client.ID, func(q url.Values) { q.Del("client_id") }),
		"repeated redirect": authorizeQuery(client.ID, func(q url.Values) { q.Add("redirect_uri", connectorCallback) }),
		"unknown client":    authorizeQuery("cc_unknown", nil),
		"other redirect":    authorizeQuery(client.ID, func(q url.Values) { q.Set("redirect_uri", connectorCallback+"/") }),
	} {
		w := connectorCall(h, "GET", target, "", nil)
		if w.Code != 400 || w.Header().Get("Location") != "" || connectorJSON(t, w)["error"] == "" {
			t.Fatalf("%s: %d %q", name, w.Code, w.Header().Get("Location"))
		}
	}
	// Every other error goes to the callback with error, state and iss.
	for _, tc := range []struct {
		code   string
		change func(url.Values)
	}{
		{"invalid_request", func(q url.Values) { q.Add("state", "again") }},
		{"invalid_request", func(q url.Values) { q.Del("response_type") }},
		{"unsupported_response_type", func(q url.Values) { q.Set("response_type", "token") }},
		{"invalid_request", func(q url.Values) { q.Set("code_challenge_method", "plain") }},
		{"invalid_scope", func(q url.Values) { q.Set("scope", "iris.admin") }},
		// This hub does not let connectors send or run console mutations, so no grant may hold them (ADR 045, ADR 053).
		{"invalid_scope", func(q url.Values) { q.Set("scope", "iris.read iris.send") }},
		{"invalid_scope", func(q url.Values) { q.Set("scope", "iris.send") }},
		{"invalid_scope", func(q url.Values) { q.Set("scope", "iris.read iris.mark_read") }},
		{"invalid_scope", func(q url.Values) { q.Set("scope", "iris.read iris.operate") }},
		{"invalid_scope", func(q url.Values) { q.Set("scope", "iris.read iris.access") }},
		{"invalid_target", func(q url.Values) { q.Set("resource", connectorOrigin) }},
	} {
		w := connectorCall(h, "GET", authorizeQuery(client.ID, tc.change), "", nil)
		location, _ := url.Parse(w.Header().Get("Location"))
		q := location.Query()
		if w.Code != http.StatusFound || !strings.HasPrefix(location.String(), connectorCallback+"?") || q.Get("error") != tc.code ||
			q.Get("state") != "opaque state" || q.Get("iss") != connectorIssuer {
			t.Fatalf("%s: %d %s", tc.code, w.Code, location)
		}
	}
	// Asking, by GET or HEAD and however often, stores nothing a person could later decide or
	// that could fill the database: every request lives only in its signed value.
	for _, method := range []string{"GET", "HEAD"} {
		for range 50 {
			w := connectorCall(h, method, authorizeQuery(client.ID, nil), "", nil)
			if w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), connectorOrigin+"/#/connect?request=") {
				t.Fatal(method, w.Code, w.Header().Get("Location"))
			}
		}
	}
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	var stored int
	err = db.QueryRow("SELECT (SELECT COUNT(*) FROM ConnectorRequestUsed)+(SELECT COUNT(*) FROM ConnectorGrant)+(SELECT COUNT(*) FROM ConnectorCode)").Scan(&stored)
	_ = db.Close()
	if err != nil || stored != 0 {
		t.Fatal("authorization requests were stored", stored, err)
	}
	// A storage failure after the client is known is still reported to the callback.
	consoleDB(t, file, "DROP TABLE ConnectorKey")
	w := connectorCall(h, "GET", authorizeQuery(client.ID, nil), "", nil)
	if location, _ := url.Parse(w.Header().Get("Location")); w.Code != http.StatusFound || location.Query().Get("error") != "server_error" {
		t.Fatal("storage failure", w.Code, w.Header().Get("Location"))
	}
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	w = connectorCall(h, "GET", authorizeQuery(client.ID, nil), "", nil)
	if w.Code != 500 || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), "closed") {
		t.Fatal("closed store", w.Code, w.Body.String())
	}
}

type betweenReadsContext struct {
	context.Context
	reads    int
	onSecond func()
}

func (c *betweenReadsContext) Done() <-chan struct{} {
	c.reads++
	if c.reads == 2 {
		c.onSecond()
	}
	return nil
}

// Removing a client (or its redirect URI) between CheckConnectorRedirect and
// RequestConnectorAuthorization still returns 400 without redirecting (#864, point 53).
func TestConnectorAuthorizeRemovedBetweenChecksReturns400(t *testing.T) {
	h, _ := connectorSetup(t)
	client, _ := addConnectorClient(t, h, connectorCallback, "")
	r := httptest.NewRequest("GET", "http://iris.example"+authorizeQuery(client.ID, nil), nil)
	r = r.WithContext(&betweenReadsContext{
		Context: context.Background(),
		onSecond: func() {
			if err := h.store.RemoveConnectorClient(context.Background(), client.ID); err != nil {
				t.Errorf("remove client: %v", err)
			}
		},
	})
	w := httptest.NewRecorder()
	h.connectorAuthorize(deadlineRecorder{w}, r)
	if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" || connectorJSON(t, w)["error"] != "invalid_client" {
		t.Fatalf("removed between checks: %d %q %s", w.Code, w.Header().Get("Location"), w.Body.String())
	}
}

// Every redirect fits the header a proxy passes on. Gemini's state was measured at 1079
// characters, and the largest accepted one, 4096 bytes, reaches the consent page too.
func TestConnectorAuthorizeRedirectsFitAProxyHeader(t *testing.T) {
	h, _ := connectorSetup(t)
	long := "https://assistant.example/cb?x=" + strings.Repeat("x", 2048-len("https://assistant.example/cb?x="))
	consent, callback := connectorOrigin+"/#/connect?request=", connectorCallback+"?"
	for name, tc := range map[string]struct {
		redirect, state, prefix string
		noType, keepsState      bool
	}{
		"Gemini's state":            {redirect: connectorCallback, state: strings.Repeat("s", 1079), prefix: consent},
		"largest state":             {redirect: connectorCallback, state: strings.Repeat("s", 4096), prefix: consent},
		"state too long":            {redirect: connectorCallback, state: strings.Repeat("s", 4097), prefix: callback, keepsState: true},
		"too long together":         {redirect: long, state: strings.Repeat("s", 4096), prefix: long + "&", keepsState: true},
		"state too long to return":  {redirect: connectorCallback, state: strings.Repeat("é", 2048), prefix: callback, noType: true},
		"far too long to return":    {redirect: connectorCallback, state: strings.Repeat("s", 100_000), prefix: callback},
		"too long together to keep": {redirect: long, state: strings.Repeat("é", 2048), prefix: long + "&"},
	} {
		client, _ := addConnectorClient(t, h, tc.redirect, "")
		w := connectorCall(h, "GET", authorizeQuery(client.ID, func(q url.Values) {
			q.Set("redirect_uri", tc.redirect)
			q.Set("state", tc.state)
			if tc.noType {
				q.Del("response_type")
			}
		}), "", nil)
		location := w.Header().Get("Location")
		if w.Code != http.StatusFound || !strings.HasPrefix(location, tc.prefix) || len("Location: ")+len(location) > 8190 {
			t.Fatalf("%s: %d, %d bytes", name, w.Code, len(location))
		}
		if tc.prefix == consent {
			continue
		}
		parsed, err := url.Parse(location)
		if err != nil {
			t.Fatal(name, err)
		}
		q := parsed.Query()
		if q.Get("error") != "invalid_request" || q.Get("iss") != connectorIssuer || q.Has("state") != tc.keepsState || (tc.keepsState && q.Get("state") != tc.state) {
			t.Fatalf("%s: error %q, state kept %v", name, q.Get("error"), q.Has("state"))
		}
	}
}

func TestConnectorTokenRequestShape(t *testing.T) {
	h, _ := connectorSetup(t)
	client, secret := addConnectorClient(t, h, connectorCallback, "")
	b := connectorBrowser(t, h, consoleAccount(t, h, "Person", "member").Username)
	grant := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"unknown"}, "resource": {connectorIssuer}}
	withBasic := func(extra http.Header) http.Header {
		header := basicAuth(client.ID, secret)
		for k, v := range extra {
			header[k] = v
		}
		return header
	}
	for name, tc := range map[string]struct {
		path, body string
		header     http.Header
		cookie     bool
		status     int
		code       string
	}{
		"console cookie":     {"/mcp/token", grant.Encode() + "&client_id=" + client.ID + "&client_secret=" + secret, formHeader(), true, 400, "invalid_request"},
		"console and basic":  {"/mcp/token", grant.Encode(), withBasic(nil), true, 400, "invalid_request"},
		"JSON body":          {"/mcp/token", `{"grant_type":"refresh_token"}`, withBasic(http.Header{"Content-Type": {"application/json"}}), false, 400, "invalid_request"},
		"query string":       {"/mcp/token?code=x", grant.Encode(), withBasic(nil), false, 400, "invalid_request"},
		"malformed form":     {"/mcp/token", "grant_type=%zz", withBasic(nil), false, 400, "invalid_request"},
		"repeated parameter": {"/mcp/token", grant.Encode() + "&resource=x", withBasic(nil), false, 400, "invalid_request"},
		"two headers":        {"/mcp/token", grant.Encode(), withBasic(http.Header{"Authorization": {"Basic a", "Basic b"}}), false, 400, "invalid_request"},
		"bearer":             {"/mcp/token", grant.Encode(), withBasic(http.Header{"Authorization": {"Bearer test-secret"}}), false, 401, "invalid_client"},
		"undecodable user":   {"/mcp/token", grant.Encode(), withBasic(http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("%zz:x"))}}), false, 401, "invalid_client"},
		"both methods":       {"/mcp/token", grant.Encode() + "&client_secret=" + secret, withBasic(nil), false, 400, "invalid_request"},
		"other client_id":    {"/mcp/token", grant.Encode() + "&client_id=cc_other", withBasic(nil), false, 400, "invalid_request"},
		"no credentials":     {"/mcp/token", grant.Encode() + "&client_id=" + client.ID, formHeader(), false, 401, "invalid_client"},
		"no grant type":      {"/mcp/token", "resource=x", withBasic(nil), false, 400, "invalid_request"},
		"password grant":     {"/mcp/token", "grant_type=password", withBasic(nil), false, 400, "unsupported_grant_type"},
		"no verifier":        {"/mcp/token", "grant_type=authorization_code&code=x&redirect_uri=y&resource=z", withBasic(nil), false, 400, "invalid_request"},
		"no resource":        {"/mcp/token", "grant_type=authorization_code&code=x&code_verifier=y", withBasic(nil), false, 400, "invalid_request"},
		"empty resource":     {"/mcp/token", "grant_type=refresh_token&refresh_token=x&resource=", withBasic(nil), false, 400, "invalid_target"},
		"unknown refresh":    {"/mcp/token", grant.Encode() + "&client_id=" + client.ID, withBasic(nil), false, 400, "invalid_grant"},
		"revoke no token":    {"/mcp/revoke", "token_type_hint=refresh_token", withBasic(nil), false, 400, "invalid_request"},
		"revoke no client":   {"/mcp/revoke", "token=x", formHeader(), false, 401, "invalid_client"},
	} {
		var cookies []*http.Cookie
		if tc.cookie {
			cookies = append(cookies, b.cookie)
		}
		w := connectorCall(h, "POST", tc.path, tc.body, tc.header, cookies...)
		if w.Code != tc.status || connectorJSON(t, w)["error"] != tc.code {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	if w := connectorCall(h, "GET", "/mcp/token", "", nil); w.Code != 404 {
		t.Fatal("a GET reached the token endpoint", w.Code)
	}
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/mcp/token", "/mcp/revoke"} {
		w := connectorCall(h, "POST", path, grant.Encode()+"&token=x", basicAuth(client.ID, secret))
		if w.Code != 500 || connectorJSON(t, w)["error"] != "server_error" || strings.Contains(w.Body.String(), "closed") {
			t.Fatal(path, w.Code, w.Body.String())
		}
	}
}

// What the hub refuses before routing a connector path is answered in the RFC 6749 5.2 shape
// its clients parse, with the hub's own status. Other paths keep the hub's error shape.
func TestConnectorPathsRefuseInTheOAuthShape(t *testing.T) {
	h, _ := connectorSetup(t)
	client, secret := addConnectorClient(t, h, connectorCallback, "")
	h.MaxRequestBytes = 64
	big := strings.Repeat("a", 65)
	w := connectorCall(h, "POST", "/mcp/token", big, basicAuth(client.ID, secret))
	if body := connectorJSON(t, w); w.Code != 413 || body["error"] != "invalid_request" || body["error_description"] == "" {
		t.Fatal("oversized", w.Code, w.Body.String())
	}
	// A body that claims no length is still bounded while it is read.
	r := httptest.NewRequest("POST", "http://iris.example/mcp/revoke", strings.NewReader(big))
	r.RemoteAddr, r.ContentLength = "127.0.0.1:1234", -1
	r.Header = basicAuth(client.ID, secret)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 413 || connectorJSON(t, w)["error"] != "invalid_request" {
		t.Fatal("unbounded body", w.Code, w.Body.String())
	}
	if w := connectorCall(h, "POST", "/v1/messages", big, nil); w.Code != 413 || connectorJSON(t, w)["error"].(map[string]any)["code"] != "too_large" {
		t.Fatal("a hub route lost its error shape", w.Code, w.Body.String())
	}

	// OAuth uses a separate window with the same configured limit as anonymous traffic.
	h.MaxRequestBytes = 0
	h.Limits.AddressPerMinute = 1
	h.rates = map[string]window{}
	form := url.Values{"token": {"x"}}.Encode()
	if w := connectorCall(h, "POST", "/mcp/revoke", form, basicAuth(client.ID, secret)); w.Code != 200 {
		t.Fatal("first revoke", w.Code, w.Body.String())
	}
	w = connectorCall(h, "POST", "/mcp/token", form, basicAuth(client.ID, secret))
	if body := connectorJSON(t, w); w.Code != 429 || body["error"] != "temporarily_unavailable" || w.Header().Get("Retry-After") == "" ||
		w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("over quota", w.Code, w.Header(), w.Body.String())
	}
	if w := connectorCall(h, "GET", "/", "", nil); w.Code != 200 {
		t.Fatal("the OAuth quota exhausted the console's quota", w.Code)
	}
	if w := connectorCall(h, "GET", "/v1/status", "", nil); w.Code != 429 || connectorJSON(t, w)["error"].(map[string]any)["code"] != "rate_limited" || w.Header().Get("Retry-After") == "" {
		t.Fatal("a hub route lost its quota shape", w.Code, w.Body.String())
	}
	// A refusal from the store that is neither a client nor a server failure is a 400.
	w = httptest.NewRecorder()
	connectorTokenError(w, &store.Error{Code: "invalid_grant", Message: "unknown"})
	if w.Code != 400 || connectorJSON(t, w)["error"] != "invalid_grant" {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestConsoleListsAndRevokesAPersonsAssistants(t *testing.T) {
	h, _, _ := connectorSendSetup(t)
	access := connectorSendToken(t, h, `,"allow_send":true`)["access_token"].(string)
	b := connectorBrowser(t, h, "Person")
	header := http.Header{"Origin": {connectorOrigin}, "X-Iris-Csrf": {b.csrf}}
	list := func() []any {
		return connectorJSON(t, connectorCall(h, "GET", "/v1/ui/connector/grants", "", nil, b.cookie))["grants"].([]any)
	}
	revoke := func(body string, header http.Header, cookie *http.Cookie) int {
		return connectorCall(h, "POST", "/v1/ui/connector/revoke", body, header, cookie).Code
	}
	grants := list()
	if len(grants) != 1 || grants[0].(map[string]any)["client_name"] == "" {
		t.Fatal(grants)
	}
	id := `{"id":"` + grants[0].(map[string]any)["id"].(string) + `"}`
	for _, c := range []struct{ code, want int }{
		{revoke(id, header, nil), http.StatusUnauthorized},
		{revoke(id, http.Header{"Origin": {connectorOrigin}}, b.cookie), http.StatusForbidden},
		{revoke(id, http.Header{"X-Iris-Csrf": {b.csrf}}, b.cookie), http.StatusForbidden},
		{revoke(`{"id":1}`, header, b.cookie), http.StatusBadRequest},
		{revoke(`{"id":"cg_unknown"}`, header, b.cookie), http.StatusNotFound},
	} {
		if c.code != c.want {
			t.Errorf("revoke answered %d, want %d", c.code, c.want)
		}
	}
	// Another site with the person's cookie and token is refused too.
	if code := revoke(id, http.Header{"Origin": {"https://elsewhere.example"}, "X-Iris-Csrf": {b.csrf}}, b.cookie); code == http.StatusOK || len(list()) != 1 {
		t.Error("another origin revoked a grant", code)
	}
	if w := connectorCall(h, "GET", "/v1/ui/connector/grants", "", nil); w.Code != http.StatusUnauthorized {
		t.Error("a visitor listed grants", w.Code)
	}
	// A session that has ended lists nothing either.
	ended := connectorBrowser(t, h, "Person")
	if w := connectorCall(h, "POST", "/v1/ui/logout", "", http.Header{"Origin": {connectorOrigin}, "X-Iris-Csrf": {ended.csrf}}, ended.cookie); w.Code != http.StatusOK {
		t.Fatal("sign-out failed", w.Code)
	}
	if w := connectorCall(h, "GET", "/v1/ui/connector/grants", "", nil, ended.cookie); w.Code != http.StatusUnauthorized {
		t.Error("an ended session listed grants", w.Code)
	}
	// Removing --connectors leaves grants valid, so a person can still end one.
	h.connectors = false
	if len(list()) != 1 {
		t.Fatal("the list hid a grant while connectors are off")
	}
	if code := revoke(id, header, b.cookie); code != http.StatusOK || len(list()) != 0 {
		t.Fatal("the grant was not revoked", code)
	}
	if h.store.ConnectorTokenCandidate(access, connectorIssuer) != "" {
		t.Fatal("the access index still admits the revoked token")
	}
	h.connectors = true
	if w := connectorCall(h, "POST", "/mcp", mcpRequest("tools/list", 1, nil), mcpHeader(access)); w.Code != http.StatusUnauthorized {
		t.Fatal("a revoked assistant still answers", w.Code)
	}
}
