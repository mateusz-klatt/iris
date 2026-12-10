package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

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
func connectorSetup(t *testing.T) (*Hub, string) {
	t.Helper()
	h, _, file := consoleSetup(t)
	if err := h.SetPublicURL(connectorOrigin); err != nil {
		t.Fatal(err)
	}
	if err := h.EnableConnectors(); err != nil {
		t.Fatal(err)
	}
	h.SetUI(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("console page")) }))
	return h, file
}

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
	h.ServeHTTP(w, r)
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
		"/.well-known/oauth-authorization-server":     server,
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
	// the console page.
	for _, path := range []string{"/.well-known/openid-configuration", "/.well-known/openid-configuration/mcp", "/mcp/.well-known/openid-configuration", "/mcp/other"} {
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

	// A navigation from the assistant's site carries its Origin and an owner bearer is only
	// logged by path: neither the Origin check nor the access log sees the request.
	w := connectorCall(h, "GET", authorizeQuery(client.ID, nil), "", http.Header{"Origin": {"https://claude.ai"}, "Authorization": {"Bearer test-secret"}})
	if w.Code != http.StatusFound || strings.Contains(logs.String(), "opaque") || strings.Contains(logs.String(), "code_challenge") || !strings.Contains(logs.String(), `path="/mcp/authorize"`) {
		t.Fatalf("authorize %d, log %q", w.Code, logs.String())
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
	identity, err := h.store.AuthenticateConnectorToken(t.Context(), tokens["access_token"].(string))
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

	// Revocation answers 200 for a token it does not know and revokes the grant of one it does.
	for _, token := range []string{"unknown", rotated["refresh_token"].(string)} {
		w := connectorCall(h, "POST", "/mcp/revoke", url.Values{"token": {token}}.Encode(), basicAuth(client.ID, secret))
		if w.Code != 200 || w.Body.String() != "{}\n" {
			t.Fatal("revoke", w.Code, w.Body.String())
		}
	}
	if _, err := h.store.AuthenticateConnectorToken(t.Context(), rotated["access_token"].(string)); err == nil {
		t.Fatal("a revoked grant still authenticates")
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
	w := b.consent(h, "deny", request)
	if w.Code != 200 || connectorJSON(t, w)["redirect_to"] != callback+"&error=access_denied&iss="+url.QueryEscape(connectorIssuer) {
		t.Fatal("deny", w.Code, w.Body.String())
	}
	if w := b.consent(h, "approve", request); w.Code != 404 {
		t.Fatal("a denied request was approved", w.Code)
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
	// A storage failure after the client is known is still reported to the callback.
	consoleDB(t, file, "CREATE TRIGGER refuse_request BEFORE INSERT ON ConnectorRequest BEGIN SELECT RAISE(ABORT, 'refused'); END")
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
		"no resource":        {"/mcp/token", "grant_type=refresh_token&refresh_token=x", withBasic(nil), false, 400, "invalid_request"},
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

func TestConnectorTokenErrorsKeepTheirStatus(t *testing.T) {
	// Busy password work is the hub's 429, as it is for console sign-in.
	w := httptest.NewRecorder()
	connectorTokenError(w, &store.Error{Code: "rate_limited", Message: "password work capacity reached; try again"})
	if w.Code != 429 || connectorJSON(t, w)["error"] != "rate_limited" {
		t.Fatal(w.Code, w.Body.String())
	}
}
