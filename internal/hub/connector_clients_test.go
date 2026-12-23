package hub

import (
	"bytes"
	"database/sql"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/consoleauth"
	"github.com/mateusz-klatt/iris/internal/store"
)

const (
	ownClientsPath = "/v1/ui/connector/clients"
	ownRemovePath  = "/v1/ui/connector/clients/remove"
)

// post sends a console request with this browser's session.
func (b consoleBrowser) post(h *Hub, path, body string) *httptest.ResponseRecorder {
	return connectorCall(h, "POST", path, body, http.Header{"Origin": {connectorOrigin}, "X-Iris-Csrf": {b.csrf}}, b.cookie)
}

// addClientBody is what the console's form sends for an assistant.
func addClientBody(password string) string {
	return `{"name":"My assistant","redirect_uri":"` + connectorCallback + `","auth_method":"client_secret_post","current_password":"` + password + `"}`
}

// consoleCount reads one number from the hub's database file.
func consoleCount(t *testing.T, file, query string, args ...any) int {
	t.Helper()
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err = db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ownClients is the signed-in person's own list.
func (b consoleBrowser) ownClients(t *testing.T, h *Hub) []any {
	t.Helper()
	w := connectorCall(h, "GET", ownClientsPath, "", nil, b.cookie)
	if w.Code != 200 {
		t.Fatal("the person's list is refused", w.Code, w.Body.String())
	}
	clients, ok := connectorJSON(t, w)["clients"].([]any)
	if !ok {
		t.Fatalf("the list is not an array: %s", w.Body.String())
	}
	return clients
}

// A person registers an assistant in the console, connects it, and removes it. The secret is in one
// answer and nowhere else.
func TestAPersonConnectsAnAssistantTheyRegistered(t *testing.T) {
	h, file := connectorSetup(t, (*Hub).EnableConnectorSelfRegister)
	var logged bytes.Buffer
	h.Log, h.AccessLog = log.New(&logged, "", 0), true
	account := consoleAccount(t, h, "Person", "member")
	b := connectorBrowser(t, h, "Person")

	session := connectorJSON(t, connectorCall(h, "GET", "/v1/ui/session", "", nil, b.cookie))
	if session["connector_self_register"] != true || session["connector_mcp_url"] != connectorIssuer {
		t.Fatalf("the session offers %v at %v", session["connector_self_register"], session["connector_mcp_url"])
	}
	if clients := b.ownClients(t, h); len(clients) != 0 {
		t.Fatalf("a new account already has %v", clients)
	}

	w := b.post(h, ownClientsPath, addClientBody(consoleTestPassword))
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("registration", w.Code, w.Header(), w.Body.String())
	}
	created := connectorJSON(t, w)
	client, secret := created["client"].(map[string]any), created["client_secret"].(string)
	id := client["client_id"].(string)
	want := map[string]any{"client_id": id, "owner_account_id": account.ID, "name": "My assistant", "auth_method": store.ConnectorSecretPost,
		"redirect_uris": []any{connectorCallback}, "created_ms": client["created_ms"], "grants": float64(0)}
	if !reflect.DeepEqual(client, want) || len(secret) < 40 {
		t.Fatalf("registered %v with a secret of %d bytes, want %v", client, len(secret), want)
	}

	// The assistant connects with these credentials, exactly as with a client from the owner.
	w = b.consent(h, "approve", pendingRequest(t, h, id, nil))
	if w.Code != 200 {
		t.Fatal("approval", w.Code, w.Body.String())
	}
	redirect, err := url.Parse(connectorJSON(t, w)["redirect_to"].(string))
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {redirect.Query().Get("code")}, "redirect_uri": {connectorCallback},
		"code_verifier": {connectorVerifier}, "resource": {connectorIssuer}, "client_id": {id}, "client_secret": {secret}}
	w = connectorCall(h, "POST", "/mcp/token", form.Encode(), formHeader())
	if w.Code != 200 {
		t.Fatal("token exchange", w.Code, w.Body.String())
	}
	access := connectorJSON(t, w)["access_token"].(string)
	if identity, err := h.store.AuthenticateConnectorToken(t.Context(), access, connectorIssuer); err != nil || identity.Account.ID != account.ID {
		t.Fatalf("the assistant acts as %+v: %v", identity, err)
	}

	want["grants"] = float64(1)
	list := connectorCall(h, "GET", ownClientsPath, "", nil, b.cookie)
	if clients := connectorJSON(t, list)["clients"]; !reflect.DeepEqual(clients, []any{want}) {
		t.Fatalf("the person lists %v, want %v", clients, want)
	}
	w = b.post(h, ownRemovePath, `{"id":"`+id+`"}`)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "{}" {
		t.Fatal("removal", w.Code, w.Body.String())
	}
	if clients := b.ownClients(t, h); len(clients) != 0 {
		t.Fatalf("the removed client is still listed: %v", clients)
	}
	if _, err = h.store.AuthenticateConnectorToken(t.Context(), access, connectorIssuer); err == nil {
		t.Fatal("the removed assistant is still connected")
	}

	if n := consoleCount(t, file, "SELECT COUNT(*) FROM ConsoleAction WHERE action LIKE 'connector_client_%' AND actor_account_id=target_account_id"); n != 2 {
		t.Fatalf("%d of the two actions are audited", n)
	}
	for name, text := range map[string]string{"the list": list.Body.String(), "the log": logged.String()} {
		if text == "" || strings.Contains(text, secret) || strings.Contains(text, consoleTestPassword) {
			t.Errorf("%s is empty or contains a credential", name)
		}
	}
}

// Registration is off unless the hub's owner turned it on. What a person already has, they can
// always see and remove.
func TestSelfRegistrationNeedsItsSwitch(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		connectors, selfRegister bool
	}{
		{"both", true, true}, {"no self-registration", true, false}, {"no connectors", false, true}, {"neither", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := consoleSetup(t)
			if err := h.SetPublicURL(connectorOrigin); err != nil {
				t.Fatal(err)
			}
			if tc.connectors {
				if err := h.EnableConnectors(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.selfRegister {
				h.EnableConnectorSelfRegister()
			}
			account := consoleAccount(t, h, "Person", "member")
			b := connectorBrowser(t, h, "Person")
			kept, _, err := h.store.AddOwnConnectorClient(t.Context(), store.Principal{Kind: store.ConsolePrincipal, SessionDigest: h.console.mac("session", b.cookie.Value)},
				account, "Earlier", connectorCallback, store.ConnectorSecretBasic)
			if err != nil {
				t.Fatal(err)
			}
			verifies := 0
			h.console.verify = func(string, string) (bool, error) { verifies++; return true, nil }

			on := tc.connectors && tc.selfRegister
			session := connectorJSON(t, connectorCall(h, "GET", "/v1/ui/session", "", nil, b.cookie))
			address, known := session["connector_mcp_url"]
			if session["connector_self_register"] != on || known != tc.connectors || (known && address != connectorIssuer) {
				t.Fatalf("the session offers %v at %v", session["connector_self_register"], address)
			}
			w := b.post(h, ownClientsPath, addClientBody(consoleTestPassword))
			if on != (w.Code == 200) || (!on && (w.Code != 404 || verifies != 0)) {
				t.Fatal("registration", w.Code, w.Body.String(), verifies)
			}
			if clients := b.ownClients(t, h); len(clients) != map[bool]int{false: 1, true: 2}[on] {
				t.Fatalf("the person lists %v", clients)
			}
			if w = b.post(h, ownRemovePath, `{"id":"`+kept.ID+`"}`); w.Code != 200 {
				t.Fatal("removal", w.Code, w.Body.String())
			}
			if w = b.post(h, ownRemovePath, `{"id":"`+kept.ID+`"}`); w.Code != 404 {
				t.Fatal("a second removal", w.Code, w.Body.String())
			}
		})
	}
}

// Every refusal leaves the person signed in, except where the session itself has ended, and
// registers nothing.
func TestRegisteringAnAssistantAsksForTheCurrentPassword(t *testing.T) {
	password := addClientBody(consoleTestPassword)
	for _, tc := range []struct {
		name, body    string
		prepare       func(t *testing.T, h *Hub, file string, account store.ConsoleAccount)
		status        int
		code          string
		details       map[string]any
		verifies      int
		attempts      int
		signedOut     bool
		retryAfter    string
		mustRetry     bool
		alreadyStored int
	}{
		{name: "wrong password", body: addClientBody("wrong"), status: 401, code: "unauthorized", verifies: 1, attempts: 1},
		{name: "no password", body: addClientBody(""), status: 401, code: "unauthorized", verifies: 1, attempts: 1},
		{name: "a password field this form does not have", body: strings.Replace(password, "current_password", "password", 1), status: 400, code: "bad_request"},
		{name: "an unknown field", body: strings.Replace(password, `{"name"`, `{"owner_account_id":"ca_other","name"`, 1), status: 400, code: "bad_request"},
		// A mistake in the form costs no attempt, even with a wrong password.
		{name: "name", body: strings.Replace(addClientBody("wrong"), "My assistant", " ", 1), status: 400, code: "bad_request", details: map[string]any{"field": "name"}},
		{name: "callback", body: strings.Replace(addClientBody("wrong"), "https://", "http://", 1), status: 400, code: "bad_request", details: map[string]any{"field": "redirect_uri"}},
		{name: "method", body: strings.Replace(addClientBody("wrong"), "client_secret_post", "none", 1), status: 400, code: "bad_request", details: map[string]any{"field": "auth_method"}},
		{name: "method left out", body: strings.Replace(addClientBody("wrong"), `"auth_method":"client_secret_post",`, "", 1), status: 400, code: "bad_request", details: map[string]any{"field": "auth_method"}},
		{name: "busy", body: password, status: 429, code: "rate_limited", verifies: 1, attempts: 1, retryAfter: "1", mustRetry: true,
			prepare: func(_ *testing.T, h *Hub, _ string, _ store.ConsoleAccount) {
				verify := h.console.verify
				h.console.verify = func(password, record string) (bool, error) {
					_, _ = verify(password, record)
					return false, consoleauth.ErrBusy
				}
			}},
		{name: "too many attempts", body: password, status: 429, code: "rate_limited", mustRetry: true,
			prepare: func(t *testing.T, h *Hub, _ string, account store.ConsoleAccount) {
				// Signing in was the first attempt.
				for range 4 {
					if !h.console.passwordRate(httptest.NewRecorder(), h.now(), account.Username) {
						t.Fatal("the limit is lower than this test expects")
					}
				}
			}},
		{name: "a change in between ends the session", body: password, status: 401, code: "unauthorized", verifies: 1, attempts: 1, signedOut: true,
			prepare: func(t *testing.T, h *Hub, file string, account store.ConsoleAccount) {
				verify := h.console.verify
				h.console.verify = func(password, record string) (bool, error) {
					good, err := verify(password, record)
					consoleDB(t, file, "UPDATE ConsoleAccount SET auth_version=auth_version+1 WHERE id=?", account.ID)
					return good, err
				}
			}},
		{name: "the session has ended", body: password, status: 401, code: "unauthorized", signedOut: true,
			prepare: func(t *testing.T, _ *Hub, file string, _ store.ConsoleAccount) {
				consoleDB(t, file, "DELETE FROM ConsoleSession")
			}},
		{name: "ten clients", body: password, status: 409, code: "conflict", details: map[string]any{"limit": "connector_client_limit"}, verifies: 1, attempts: 1,
			alreadyStored: store.MaxOwnConnectorClients,
			prepare: func(t *testing.T, _ *Hub, file string, account store.ConsoleAccount) {
				for i := range store.MaxOwnConnectorClients {
					consoleDB(t, file, `INSERT INTO ConnectorClient(id,name,auth_method,secret_digest,redirect_uris,created_ms,owner_account_id)
 VALUES(?,'Earlier','client_secret_basic',randomblob(32),'["https://example.com/cb"]',1,?)`, "cc_"+strconv.Itoa(i), account.ID)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, file := connectorSetup(t, (*Hub).EnableConnectorSelfRegister)
			account := consoleAccount(t, h, "Person", "member")
			b := connectorBrowser(t, h, "Person")
			verifies, verify := 0, h.console.verify
			h.console.verify = func(password, record string) (bool, error) { verifies++; return verify(password, record) }
			if tc.prepare != nil {
				tc.prepare(t, h, file, account)
			}
			before := h.console.aggregate.count
			w := b.post(h, ownClientsPath, tc.body)
			refusal := connectorJSON(t, w)["error"].(map[string]any)
			details := tc.details
			if details == nil {
				details = map[string]any{}
			}
			if w.Code != tc.status || refusal["code"] != tc.code || !reflect.DeepEqual(refusal["details"], details) {
				t.Fatalf("answered %d %v, want %d %s %v", w.Code, refusal, tc.status, tc.code, details)
			}
			if strings.Contains(w.Body.String(), "client_secret\"") || strings.Contains(w.Body.String(), consoleTestPassword) {
				t.Fatal("a refusal carries a credential")
			}
			if verifies != tc.verifies || h.console.aggregate.count-before != tc.attempts {
				t.Fatalf("%d password checks and %d attempts, want %d and %d", verifies, h.console.aggregate.count-before, tc.verifies, tc.attempts)
			}
			if retry := w.Header().Get("Retry-After"); (retry != "") != tc.mustRetry || (tc.retryAfter != "" && retry != tc.retryAfter) {
				t.Fatalf("Retry-After %q", retry)
			}
			if stored := consoleCount(t, file, "SELECT COUNT(*) FROM ConnectorClient"); stored != tc.alreadyStored {
				t.Fatalf("%d clients are stored, want %d", stored, tc.alreadyStored)
			}
			if code := connectorCall(h, "GET", "/v1/ui/session", "", nil, b.cookie).Code; (code == 401) != tc.signedOut {
				t.Fatalf("the session answers %d afterwards", code)
			}
		})
	}
}

// The routes take a session, its CSRF token and this origin, and never a machine's bearer. Another
// person's client is as unknown as an invented one.
func TestOwnClientRoutesKeepTheConsoleBoundaries(t *testing.T) {
	h, file := connectorSetup(t, (*Hub).EnableConnectorSelfRegister)
	consoleAccount(t, h, "Person", "member")
	consoleAccount(t, h, "Other", "operator")
	b, other := connectorBrowser(t, h, "Person"), connectorBrowser(t, h, "Other")
	w := b.post(h, ownClientsPath, addClientBody(consoleTestPassword))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	id := connectorJSON(t, w)["client"].(map[string]any)["client_id"].(string)
	shared, _, err := h.store.AddConnectorClient(t.Context(), "Shared", []string{connectorCallback}, "")
	if err != nil {
		t.Fatal(err)
	}
	valid := http.Header{"Origin": {connectorOrigin}, "X-Iris-Csrf": {b.csrf}}
	with := func(name string, values ...string) http.Header {
		header := valid.Clone()
		header[name] = values
		return header
	}
	bearer := []string{"Bearer test-secret"}
	for _, route := range []struct{ method, path, body string }{
		{"GET", ownClientsPath, ""},
		{"POST", ownClientsPath, addClientBody(consoleTestPassword)},
		{"POST", ownRemovePath, `{"id":"` + id + `"}`},
	} {
		for name, try := range map[string]struct {
			header http.Header
			cookie *http.Cookie
			status int
		}{
			"no session":              {valid, nil, 401},
			"a bearer":                {with("Authorization", bearer...), nil, 403},
			"a bearer with a session": {with("Authorization", bearer...), b.cookie, 403},
			"another session's token": {with("X-Iris-Csrf", other.csrf), b.cookie, map[string]int{"GET": 401, "POST": 403}[route.method]},
		} {
			if w := connectorCall(h, route.method, route.path, route.body, try.header, try.cookie); w.Code != try.status {
				t.Errorf("%s %s with %s: %d %s, want %d", route.method, route.path, name, w.Code, w.Body.String(), try.status)
			}
		}
		if route.method == "GET" {
			continue
		}
		for name, try := range map[string]struct {
			header http.Header
			status int
		}{
			"no token": {with("X-Iris-Csrf"), 403}, "no origin": {with("Origin"), 403}, "another origin": {with("Origin", "https://assistant.example"), 401},
		} {
			if w := connectorCall(h, route.method, route.path, route.body, try.header, b.cookie); w.Code != try.status {
				t.Errorf("%s %s with %s: %d %s, want %d", route.method, route.path, name, w.Code, w.Body.String(), try.status)
			}
		}
	}

	if clients := other.ownClients(t, h); len(clients) != 0 {
		t.Fatalf("another person lists %v", clients)
	}
	unknown := other.post(h, ownRemovePath, `{"id":"cc_invented"}`)
	for _, taken := range []string{id, shared.ID} {
		if w := other.post(h, ownRemovePath, `{"id":"`+taken+`"}`); w.Code != 404 || w.Body.String() != unknown.Body.String() {
			t.Errorf("removing a client of someone else: %d %s, an invented one: %s", w.Code, w.Body.String(), unknown.Body.String())
		}
	}
	if w := other.post(h, ownRemovePath, `{"id":"`+id+`","force":true}`); w.Code != 400 {
		t.Fatal("an unknown field", w.Code, w.Body.String())
	}
	if stored := consoleCount(t, file, "SELECT COUNT(*) FROM ConnectorClient"); stored != 2 {
		t.Fatalf("%d clients are stored after the refusals", stored)
	}

	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, w := range []*httptest.ResponseRecorder{
		connectorCall(h, "GET", ownClientsPath, "", nil, b.cookie), b.post(h, ownRemovePath, `{"id":"`+id+`"}`), b.post(h, ownClientsPath, addClientBody(consoleTestPassword)),
	} {
		if w.Code != 400 || strings.Contains(w.Body.String(), "clients") {
			t.Fatal("a storage failure answered", w.Code, w.Body.String())
		}
	}
}
