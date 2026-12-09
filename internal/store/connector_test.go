package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/consoleauth"
)

const (
	connectorTestResource = "https://hub.example/mcp"
	connectorTestRedirect = "https://claude.ai/api/mcp/auth_callback"
)

// fastConnectorSecrets replaces Argon2id with a plain marker for tests that do not examine
// the stored record, so a sweep of storage faults does not spend seconds deriving keys.
func fastConnectorSecrets(t *testing.T) {
	t.Helper()
	hash, verify := connectorHash, connectorVerify
	t.Cleanup(func() { connectorHash, connectorVerify = hash, verify })
	connectorHash = func(secret string) (string, error) { return "test$" + secret, nil }
	connectorVerify = func(secret, record string) (bool, error) { return record == "test$"+secret, nil }
}

func pkcePair(n byte) (verifier, challenge string) {
	verifier = strings.Repeat(string(rune('a'+n)), 43)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

type connectorFixture struct {
	s       *Store
	clock   *fakeClock
	file    string
	account ConsoleAccount
	person  Principal
	client  ConnectorClient
	auth    ConnectorClientAuth
	repo    string
	agent   string
}

func newConnectorFixture(t *testing.T) *connectorFixture {
	t.Helper()
	fastConnectorSecrets(t)
	s, clock, file := testStore(t)
	_, registered := session(t, s, 1)
	f := &connectorFixture{s: s, clock: clock, file: file, repo: registered["repository_id"].(string), agent: registered["agent"].(map[string]any)["id"].(string)}
	f.account = newSessionAccount(t, s, "connector person", "member")
	grantNamed(t, s, f.account, f.repo, "rw")
	f.person = issueTestSession(t, s, f.account, 1)
	client, secret, err := s.AddConnectorClient(t.Context(), "Claude", []string{connectorTestRedirect}, "")
	if err != nil {
		t.Fatal(err)
	}
	f.client = client
	f.auth = ConnectorClientAuth{ID: client.ID, Secret: secret, Method: ConnectorSecretBasic}
	return f
}

func (f *connectorFixture) authorization(scope string, n byte) ConnectorAuthorization {
	_, challenge := pkcePair(n)
	return ConnectorAuthorization{ClientID: f.client.ID, RedirectURI: connectorTestRedirect, CodeChallenge: challenge, CodeChallengeMethod: "S256", State: "state-1", Scope: scope, Resource: connectorTestResource}
}

func (f *connectorFixture) request(t *testing.T, scope string, n byte) string {
	t.Helper()
	request, err := f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, f.authorization(scope, n))
	if err != nil {
		t.Fatal(err)
	}
	return request
}

// code approves a new request and returns its code with the matching exchange.
func (f *connectorFixture) code(t *testing.T, scope string, n byte) ConnectorExchange {
	t.Helper()
	approved, err := f.s.ApproveConnectorRequest(t.Context(), f.person, f.request(t, scope, n))
	if err != nil {
		t.Fatal(err)
	}
	verifier, _ := pkcePair(n)
	return ConnectorExchange{Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: connectorTestResource}
}

func (f *connectorFixture) tokens(t *testing.T, scope string, n byte) ConnectorTokens {
	t.Helper()
	tokens, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, f.code(t, scope, n))
	if err != nil {
		t.Fatal(err)
	}
	return tokens
}

func (f *connectorFixture) refresh(token string) ConnectorRefreshRequest {
	return ConnectorRefreshRequest{RefreshToken: token, Resource: connectorTestResource}
}

func connectorRows(t *testing.T, s *Store, table string) int {
	t.Helper()
	return rowCount(t, s, "SELECT COUNT(*) FROM "+table)
}

func TestConnectorClientRegistrationValidatesAndHidesTheSecret(t *testing.T) {
	s, _, _ := testStore(t)
	long := "https://example.com/" + strings.Repeat("a", maxRedirectURI)
	for _, uri := range []string{"http://example.com/cb", "https://example.com/cb#", "https://example.com/c b", "https://example.com/\x7f", "https://example.com/\xff",
		"https://[::1/cb", "https://user@example.com/cb", "https:///cb", "https://:443/cb", long, "HTTPS://example.com/cb"} {
		if validRedirectURI(uri) {
			t.Fatalf("accepted redirect URI %q", uri)
		}
	}
	for _, uri := range []string{"https://example.com", "https://example.com:8443/cb?x=1", "https://[::1]/cb"} {
		if !validRedirectURI(uri) {
			t.Fatalf("refused redirect URI %q", uri)
		}
	}
	nine := make([]string, MaxConnectorRedirects+1)
	for i := range nine {
		nine[i] = "https://example.com/" + string(rune('a'+i))
	}
	for _, bad := range []struct {
		name      string
		redirects []string
		method    string
	}{
		{"", []string{connectorTestRedirect}, ""},
		{" padded", []string{connectorTestRedirect}, ""},
		{"tab\tname", []string{connectorTestRedirect}, ""},
		{strings.Repeat("n", maxConnectorName+1), []string{connectorTestRedirect}, ""},
		{"Claude", []string{connectorTestRedirect}, "private_key_jwt"},
		{"Claude", nil, ""},
		{"Claude", nine, ""},
		{"Claude", []string{"http://example.com/cb"}, ""},
		{"Claude", []string{connectorTestRedirect, connectorTestRedirect}, ""},
	} {
		_, secret, err := s.AddConnectorClient(t.Context(), bad.name, bad.redirects, bad.method)
		consoleError(t, err, "bad_request")
		if secret != "" {
			t.Fatal("a refused client returned a secret")
		}
	}
	if connectorRows(t, s, "ConnectorClient") != 0 {
		t.Fatal("a refused client was stored")
	}

	// The real Argon2id profile stores only a record the secret verifies against.
	redirects := []string{"https://chatgpt.com/connector_platform_oauth_redirect", connectorTestRedirect}
	client, secret, err := s.AddConnectorClient(t.Context(), "ChatGPT", redirects, ConnectorSecretPost)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(client.ID, "cc_") || client.AuthMethod != ConnectorSecretPost || !slices.Equal(client.RedirectURIs, redirects) || len(secret) != 43 {
		t.Fatalf("unexpected client %+v", client)
	}
	var record string
	if err = s.db.QueryRow("SELECT secret_hash FROM ConnectorClient WHERE id=?", client.ID).Scan(&record); err != nil || consoleauth.ValidateHash(record) != nil || strings.Contains(record, secret) {
		t.Fatalf("the secret is not stored as an Argon2id record: %v", err)
	}
	if ok, err := consoleauth.VerifyPassword(secret, record); err != nil || !ok {
		t.Fatal("the record does not verify the secret", err)
	}
	listed, err := s.ListConnectorClients(t.Context())
	if err != nil || len(listed) != 1 || listed[0].ID != client.ID || !slices.Equal(listed[0].RedirectURIs, redirects) || listed[0].Grants != 0 {
		t.Fatalf("listed %+v, %v", listed, err)
	}
	raw, _ := json.Marshal(listed)
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "argon2id") {
		t.Fatal("the list carries the secret or its record")
	}
}

func TestConnectorClientDefaultsAndBusyPasswordWork(t *testing.T) {
	s, _, _ := testStore(t)
	fastConnectorSecrets(t)
	client, _, err := s.AddConnectorClient(t.Context(), "Claude", []string{connectorTestRedirect}, "")
	if err != nil || client.AuthMethod != ConnectorSecretBasic {
		t.Fatalf("default auth method %q, %v", client.AuthMethod, err)
	}
	connectorHash = func(string) (string, error) { return "", consoleauth.ErrBusy }
	_, _, err = s.AddConnectorClient(t.Context(), "Other", []string{connectorTestRedirect}, "")
	consoleError(t, err, "rate_limited")
	if connectorRows(t, s, "ConnectorClient") != 1 {
		t.Fatal("a busy registration stored a client")
	}
}

func TestConnectorAuthorizationRequestChecksEveryParameter(t *testing.T) {
	f := newConnectorFixture(t)
	valid := f.authorization("iris.read", 1)
	for _, tc := range []struct {
		code   string
		change func(*ConnectorAuthorization)
	}{
		{"invalid_client", func(a *ConnectorAuthorization) { a.ClientID = "cc_unknown" }},
		{"invalid_redirect_uri", func(a *ConnectorAuthorization) { a.RedirectURI = connectorTestRedirect + "/" }},
		{"invalid_request", func(a *ConnectorAuthorization) { a.CodeChallengeMethod = "plain" }},
		{"invalid_request", func(a *ConnectorAuthorization) { a.CodeChallenge = "short" }},
		{"invalid_request", func(a *ConnectorAuthorization) { a.State = "line\nbreak" }},
		{"invalid_scope", func(a *ConnectorAuthorization) { a.Scope = "" }},
		{"invalid_scope", func(a *ConnectorAuthorization) { a.Scope = "iris.read  iris.send" }},
		{"invalid_scope", func(a *ConnectorAuthorization) { a.Scope = "iris.read iris.admin" }},
		{"invalid_scope", func(a *ConnectorAuthorization) { a.Scope = "iris.send offline_access" }},
		{"invalid_target", func(a *ConnectorAuthorization) { a.Resource = connectorTestResource + "/" }},
		{"invalid_target", func(a *ConnectorAuthorization) { a.Resource = "" }},
	} {
		in := valid
		tc.change(&in)
		_, err := f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, in)
		consoleError(t, err, tc.code)
		// The redirect check alone refuses only what makes the redirect URI untrusted.
		err = f.s.CheckConnectorRedirect(t.Context(), in.ClientID, in.RedirectURI)
		if tc.code == "invalid_client" || tc.code == "invalid_redirect_uri" {
			consoleError(t, err, tc.code)
		} else if err != nil {
			t.Fatalf("%s: the redirect check refused a registered redirect: %v", tc.code, err)
		}
	}
	if connectorRows(t, f.s, "ConnectorRequest") != 0 {
		t.Fatal("a refused request was stored")
	}
	in := valid
	in.Scope = "offline_access iris.send iris.read iris.read"
	request, err := f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, in)
	if err != nil {
		t.Fatal(err)
	}
	consent, err := f.s.ConnectorConsentRequest(t.Context(), f.person, request)
	if err != nil || consent.ClientName != "Claude" || !slices.Equal(consent.Scopes, []string{"iris.read", "iris.send", "offline_access"}) ||
		consent.ExpiresMS != f.clock.Now().Add(ConnectorRequestLifetime).UnixMilli() {
		t.Fatalf("consent %+v, %v", consent, err)
	}
	var stored []byte
	if err = f.s.db.QueryRow("SELECT digest FROM ConnectorRequest").Scan(&stored); err != nil || !slices.Equal(stored, connectorDigest(request)) {
		t.Fatal("the request is not stored by its digest", err)
	}
}

func TestConnectorPendingRequestsExpireAndAreBounded(t *testing.T) {
	f := newConnectorFixture(t)
	first := f.request(t, "iris.read", 1)
	f.clock.advance(ConnectorRequestLifetime - time.Millisecond)
	if _, err := f.s.ConnectorConsentRequest(t.Context(), f.person, first); err != nil {
		t.Fatal("a request expired early", err)
	}
	f.clock.advance(time.Millisecond)
	_, err := f.s.ConnectorConsentRequest(t.Context(), f.person, first)
	consoleError(t, err, "not_found")
	_, err = f.s.ApproveConnectorRequest(t.Context(), f.person, first)
	consoleError(t, err, "not_found")
	// A full client refuses the next request and keeps every pending one, so a flood cannot
	// push out the request a person is about to approve.
	var requests []string
	for range MaxConnectorRequests {
		f.clock.advance(time.Millisecond)
		requests = append(requests, f.request(t, "iris.read", 1))
	}
	_, err = f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, f.authorization("iris.read", 1))
	consoleError(t, err, "temporarily_unavailable")
	if connectorRows(t, f.s, "ConnectorRequest") != MaxConnectorRequests {
		t.Fatalf("pending requests were not bounded: %d", connectorRows(t, f.s, "ConnectorRequest"))
	}
	if _, err = f.s.ConnectorConsentRequest(t.Context(), f.person, requests[0]); err != nil {
		t.Fatal("the oldest pending request was dropped", err)
	}
	// Another client has its own bound.
	other, _, err := f.s.AddConnectorClient(t.Context(), "Other", []string{connectorTestRedirect}, "")
	if err != nil {
		t.Fatal(err)
	}
	in := f.authorization("iris.read", 1)
	in.ClientID = other.ID
	if _, err = f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, in); err != nil {
		t.Fatal("one client's flood blocked another", err)
	}
	// Deciding a request frees its place.
	if _, err = f.s.DenyConnectorRequest(t.Context(), f.person, requests[0]); err != nil {
		t.Fatal(err)
	}
	f.request(t, "iris.read", 1)
	_, err = f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, f.authorization("iris.read", 1))
	consoleError(t, err, "temporarily_unavailable")
	// Expired requests are purged before the bound is checked.
	f.clock.advance(ConnectorRequestLifetime)
	f.request(t, "iris.read", 1)
	if connectorRows(t, f.s, "ConnectorRequest") != 1 {
		t.Fatalf("expired requests remain: %d", connectorRows(t, f.s, "ConnectorRequest"))
	}
}

func TestOnlyASignedInPersonDecidesARequest(t *testing.T) {
	f := newConnectorFixture(t)
	request := f.request(t, "iris.read", 1)
	tokens := f.tokens(t, "iris.read", 2)
	for _, p := range []Principal{
		{},
		{Kind: OwnerPrincipal},
		ConnectorPrincipalFor(tokens.AccessToken),
		{Kind: ConsolePrincipal, SessionDigest: f.person.SessionDigest, CredentialDigest: make([]byte, 32)},
		{Kind: ConsolePrincipal, SessionDigest: make([]byte, 32)},
	} {
		_, err := f.s.ApproveConnectorRequest(t.Context(), p, request)
		consoleError(t, err, "unauthorized")
		_, err = f.s.ConnectorConsentRequest(t.Context(), p, request)
		consoleError(t, err, "unauthorized")
	}
	denied, err := f.s.DenyConnectorRequest(t.Context(), f.person, request)
	if err != nil || denied != (ConnectorRedirect{RedirectURI: connectorTestRedirect, State: "state-1"}) {
		t.Fatalf("denied %+v, %v", denied, err)
	}
	if connectorRows(t, f.s, "ConnectorGrant") != 1 || connectorRows(t, f.s, "ConnectorRequest") != 0 {
		t.Fatal("a denial made a grant or kept the request")
	}
	_, err = f.s.DenyConnectorRequest(t.Context(), f.person, request)
	consoleError(t, err, "not_found")
	if rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleAction WHERE action IN ('connector_approve','connector_deny')") != 2 {
		t.Fatal("decisions were not audited")
	}
}

func TestConnectorCodeExchangeIssuesTokensOnce(t *testing.T) {
	f := newConnectorFixture(t)
	exchange := f.code(t, "iris.read", 1)
	tokens, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
	if err != nil || tokens.TokenType != "Bearer" || tokens.ExpiresIn != 900 || tokens.Scope != "iris.read" || tokens.RefreshToken != "" || len(tokens.AccessToken) != 43 {
		t.Fatalf("tokens %+v, %v", tokens, err)
	}
	identity, err := f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken)
	if err != nil || identity.Account.ID != f.account.ID || identity.Account.PasswordHash != "" || identity.Account.LoginKey != "" ||
		identity.ClientID != f.client.ID || !slices.Equal(identity.Scopes, []string{"iris.read"}) || identity.Principal.Kind != ConnectorPrincipal {
		t.Fatalf("identity %+v, %v", identity, err)
	}
	if connectorRows(t, f.s, "ConnectorRefresh") != 0 {
		t.Fatal("a refresh token was issued without offline_access")
	}
	// A second redemption revokes everything the first one issued.
	_, err = f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
	consoleError(t, err, "invalid_grant")
	_, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken)
	consoleError(t, err, "unauthorized")
	if connectorRows(t, f.s, "ConnectorGrant") != 0 || connectorRows(t, f.s, "ConnectorCode") != 0 {
		t.Fatal("code reuse did not revoke the grant")
	}
	_, err = f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
	consoleError(t, err, "invalid_grant")
}

func TestConnectorCodeExchangeRefusalsRevokeTheGrant(t *testing.T) {
	f := newConnectorFixture(t)
	for _, tc := range []struct {
		code   string
		change func(*ConnectorExchange)
	}{
		{"invalid_grant", func(e *ConnectorExchange) { e.RedirectURI += "/" }},
		{"invalid_target", func(e *ConnectorExchange) { e.Resource += "/" }},
		{"invalid_grant", func(e *ConnectorExchange) { e.CodeVerifier, _ = pkcePair(9) }},
		{"invalid_grant", func(e *ConnectorExchange) { e.CodeVerifier = "short" }},
	} {
		exchange := f.code(t, "iris.read", 1)
		bad := exchange
		tc.change(&bad)
		_, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, bad)
		consoleError(t, err, tc.code)
		// The refusal revokes the grant at once, so nothing lingers and the code is unknown.
		if connectorRows(t, f.s, "ConnectorGrant") != 0 || connectorRows(t, f.s, "ConnectorCode") != 0 {
			t.Fatal("a refused exchange left its grant")
		}
		_, err = f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
		consoleError(t, err, "invalid_grant")
	}
	exchange := f.code(t, "iris.read", 1)
	f.clock.advance(ConnectorCodeLifetime - time.Millisecond)
	if _, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange); err != nil {
		t.Fatal("a code expired early", err)
	}
	exchange = f.code(t, "iris.read", 1)
	f.clock.advance(ConnectorCodeLifetime)
	_, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
	consoleError(t, err, "invalid_grant")
	// Another client cannot redeem the code, and its attempt does not spend it.
	other, secret, err := f.s.AddConnectorClient(t.Context(), "Other", []string{connectorTestRedirect}, "")
	if err != nil {
		t.Fatal(err)
	}
	exchange = f.code(t, "iris.read", 1)
	_, err = f.s.ExchangeConnectorCode(t.Context(), ConnectorClientAuth{ID: other.ID, Secret: secret, Method: ConnectorSecretBasic}, exchange)
	consoleError(t, err, "invalid_grant")
	if _, err = f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.ExchangeConnectorCode(t.Context(), f.auth, ConnectorExchange{Code: "unknown"})
	consoleError(t, err, "invalid_grant")
}

func TestConnectorClientAuthentication(t *testing.T) {
	f := newConnectorFixture(t)
	exchange := f.code(t, "iris.read", 1)
	for _, auth := range []ConnectorClientAuth{
		{ID: "cc_unknown", Secret: f.auth.Secret, Method: ConnectorSecretBasic},
		{ID: f.client.ID, Secret: f.auth.Secret, Method: ConnectorSecretPost},
		{ID: f.client.ID, Secret: "wrong", Method: ConnectorSecretBasic},
	} {
		_, err := f.s.ExchangeConnectorCode(t.Context(), auth, exchange)
		consoleError(t, err, "invalid_client")
	}
	connectorVerify = func(string, string) (bool, error) { return false, consoleauth.ErrInvalidPassword }
	_, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
	consoleError(t, err, "invalid_client")
	connectorVerify = func(string, string) (bool, error) { return false, consoleauth.ErrBusy }
	_, err = f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
	consoleError(t, err, "rate_limited")
	// A client removed while its secret is verified is refused in the token transaction.
	connectorVerify = func(string, string) (bool, error) {
		if err := f.s.RemoveConnectorClient(context.Background(), f.client.ID); err != nil {
			t.Error(err)
		}
		return true, nil
	}
	_, err = f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
	consoleError(t, err, "invalid_client")
	// The real profile refuses a secret above its byte bound without deriving a key.
	connectorVerify = consoleauth.VerifyPassword
	if _, err := consoleauth.VerifyPassword(strings.Repeat("s", consoleauth.MaxPasswordBytes+1), consoleArgonTestHash); !errors.Is(err, consoleauth.ErrInvalidPassword) {
		t.Fatal("the password bound changed", err)
	}
}

func TestConnectorRefreshRotatesAndDetectsReuse(t *testing.T) {
	f := newConnectorFixture(t)
	first := f.tokens(t, "iris.read iris.send offline_access", 1)
	if first.RefreshToken == "" || first.Scope != "iris.read iris.send offline_access" {
		t.Fatalf("no refresh token with offline_access: %+v", first)
	}
	var issuedExpiry int64
	if err := f.s.db.QueryRow("SELECT expires_ms FROM ConnectorRefresh").Scan(&issuedExpiry); err != nil || issuedExpiry != f.clock.Now().Add(ConnectorRefreshLifetime).UnixMilli() {
		t.Fatalf("refresh expiry %d, %v", issuedExpiry, err)
	}
	f.clock.advance(time.Hour)
	narrowed := f.refresh(first.RefreshToken)
	narrowed.Scope = "iris.read"
	second, err := f.s.RefreshConnectorToken(t.Context(), f.auth, narrowed)
	if err != nil || second.Scope != "iris.read" || second.RefreshToken == "" || second.RefreshToken == first.RefreshToken || second.AccessToken == first.AccessToken {
		t.Fatalf("rotation %+v, %v", second, err)
	}
	// The successor keeps its predecessor's expiry, and the old access token is gone.
	var successorExpiry int64
	if err = f.s.db.QueryRow("SELECT expires_ms FROM ConnectorRefresh WHERE digest=?", connectorDigest(second.RefreshToken)).Scan(&successorExpiry); err != nil || successorExpiry != issuedExpiry {
		t.Fatalf("successor expiry %d, want %d: %v", successorExpiry, issuedExpiry, err)
	}
	_, err = f.s.AuthenticateConnectorToken(t.Context(), first.AccessToken)
	consoleError(t, err, "unauthorized")
	_, err = f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(second.AccessToken), "ui_messages", Request{})
	consoleError(t, err, "insufficient_scope")
	// The grant still holds iris.send, so a later refresh can ask for it again.
	third, err := f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(second.RefreshToken))
	if err != nil || third.Scope != "iris.read iris.send offline_access" {
		t.Fatalf("full refresh %+v, %v", third, err)
	}
	// Reusing a spent refresh token revokes the grant, so the newest tokens stop too.
	_, err = f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(first.RefreshToken))
	consoleError(t, err, "invalid_grant")
	_, err = f.s.AuthenticateConnectorToken(t.Context(), third.AccessToken)
	consoleError(t, err, "unauthorized")
	_, err = f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(third.RefreshToken))
	consoleError(t, err, "invalid_grant")
	if connectorRows(t, f.s, "ConnectorGrant") != 0 || connectorRows(t, f.s, "ConnectorRefresh") != 0 {
		t.Fatal("reuse did not revoke the grant")
	}
}

func TestConnectorRefreshRefusals(t *testing.T) {
	f := newConnectorFixture(t)
	tokens := f.tokens(t, "iris.read offline_access", 1)
	for _, tc := range []struct {
		code   string
		change func(*ConnectorRefreshRequest)
	}{
		{"invalid_target", func(r *ConnectorRefreshRequest) { r.Resource = "" }},
		{"invalid_target", func(r *ConnectorRefreshRequest) { r.Resource = connectorTestResource + "/" }},
		{"invalid_scope", func(r *ConnectorRefreshRequest) { r.Scope = "iris.read iris.send" }},
		{"invalid_scope", func(r *ConnectorRefreshRequest) { r.Scope = "offline_access" }},
		{"invalid_grant", func(r *ConnectorRefreshRequest) { r.RefreshToken = "unknown" }},
	} {
		in := f.refresh(tokens.RefreshToken)
		tc.change(&in)
		_, err := f.s.RefreshConnectorToken(t.Context(), f.auth, in)
		consoleError(t, err, tc.code)
	}
	// None of those refusals spent the token, and another client cannot use it.
	other, secret, err := f.s.AddConnectorClient(t.Context(), "Other", []string{connectorTestRedirect}, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.s.RefreshConnectorToken(t.Context(), ConnectorClientAuth{ID: other.ID, Secret: secret, Method: ConnectorSecretBasic}, f.refresh(tokens.RefreshToken))
	consoleError(t, err, "invalid_grant")
	f.clock.advance(ConnectorRefreshLifetime - time.Millisecond)
	next, err := f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(tokens.RefreshToken))
	if err != nil {
		t.Fatal("a refresh token expired early", err)
	}
	f.clock.advance(time.Millisecond)
	_, err = f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(next.RefreshToken))
	consoleError(t, err, "invalid_grant")
	// A later refresh clears the expired rows. The browser session has long expired too.
	f.person = issueTestSession(t, f.s, f.account, 2)
	f.tokens(t, "iris.read offline_access", 2)
	if connectorRows(t, f.s, "ConnectorRefresh") != 1 {
		t.Fatalf("expired refresh tokens remain: %d", connectorRows(t, f.s, "ConnectorRefresh"))
	}
}

func TestConnectorRevocation(t *testing.T) {
	f := newConnectorFixture(t)
	byAccess := f.tokens(t, "iris.read", 1)
	byRefresh := f.tokens(t, "iris.read offline_access", 2)
	other, secret, err := f.s.AddConnectorClient(t.Context(), "Other", []string{connectorTestRedirect}, "")
	if err != nil {
		t.Fatal(err)
	}
	otherAuth := ConnectorClientAuth{ID: other.ID, Secret: secret, Method: ConnectorSecretBasic}
	for _, token := range []string{"unknown", byAccess.AccessToken, byRefresh.RefreshToken} {
		if err = f.s.RevokeConnectorToken(t.Context(), otherAuth, token); err != nil {
			t.Fatal(err)
		}
	}
	if connectorRows(t, f.s, "ConnectorGrant") != 2 {
		t.Fatal("another client revoked a grant")
	}
	if err = f.s.RevokeConnectorToken(t.Context(), f.auth, byAccess.AccessToken); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.AuthenticateConnectorToken(t.Context(), byAccess.AccessToken)
	consoleError(t, err, "unauthorized")
	if err = f.s.RevokeConnectorToken(t.Context(), f.auth, byRefresh.RefreshToken); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.AuthenticateConnectorToken(t.Context(), byRefresh.AccessToken)
	consoleError(t, err, "unauthorized")
	_, err = f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(byRefresh.RefreshToken))
	consoleError(t, err, "invalid_grant")
	if connectorRows(t, f.s, "ConnectorGrant") != 0 {
		t.Fatal("revocation left a grant")
	}
	err = f.s.RevokeConnectorToken(t.Context(), ConnectorClientAuth{ID: f.client.ID, Secret: "wrong", Method: ConnectorSecretBasic}, "x")
	consoleError(t, err, "invalid_client")
}

func TestConnectorPrincipalUsesTheConsoleMatrixWithinItsScopes(t *testing.T) {
	f := newConnectorFixture(t)
	read := f.tokens(t, "iris.read", 1)
	send := f.tokens(t, "iris.read iris.send", 2)
	reader := ConnectorPrincipalFor(read.AccessToken)
	for _, operation := range []string{"ui_overview", "ui_threads"} {
		if _, err := f.s.CallAuthorized(t.Context(), reader, operation, Request{}); err != nil {
			t.Fatal(operation, err)
		}
	}
	if _, err := f.s.CallAuthorized(t.Context(), reader, "ui_message_search", Request{Q: "nothing"}); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"ui_messages", "ui_receipts", "ui_deliveries", "ui_events", "ui_read", "ui_accounts", "messages", "claim"} {
		_, err := f.s.CallAuthorized(t.Context(), reader, operation, Request{})
		consoleError(t, err, "insufficient_scope")
	}
	_, err := f.s.CallConsole(t.Context(), reader, "ui_overview", Request{})
	consoleError(t, err, "forbidden")
	sent, err := f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(send.AccessToken), "ui_messages", Request{RepositoryID: f.repo, Key: "connector-send", To: []string{f.agent}, Body: "from the person"})
	if err != nil || sent["sender_account_id"] != f.account.ID {
		t.Fatalf("send %v, %v", sent, err)
	}
	// A read-only connector opens the thread it is shown, with its message and author.
	thread, err := f.s.CallAuthorized(t.Context(), reader, "ui_thread", Request{Key: sent["thread_id"].(string), RepositoryID: f.repo})
	if err != nil {
		t.Fatal(err)
	}
	if messages, _ := thread["messages"].([]map[string]any); len(messages) != 1 || messages[0]["body"] != "from the person" || messages[0]["sender_account_id"] != f.account.ID {
		t.Fatalf("thread %v", thread)
	}
	// The account's own repository grants still decide what a connector can reach.
	_, err = f.s.CallAuthorized(t.Context(), reader, "ui_threads", Request{RepositoryID: "rp_unknown"})
	consoleError(t, err, "not_found")
	_, err = f.s.CallAuthorized(t.Context(), reader, "ui_thread", Request{Key: sent["thread_id"].(string), RepositoryID: "rp_unknown"})
	consoleError(t, err, "not_found")
	for _, p := range []Principal{
		{Kind: ConnectorPrincipal},
		{Kind: ConnectorPrincipal, CredentialDigest: reader.CredentialDigest, SessionDigest: f.person.SessionDigest},
		ConnectorPrincipalFor("unknown"),
	} {
		_, err = f.s.CallAuthorized(t.Context(), p, "ui_overview", Request{})
		consoleError(t, err, "unauthorized")
	}
	f.clock.advance(ConnectorAccessLifetime - time.Millisecond)
	if _, err = f.s.CallAuthorized(t.Context(), reader, "ui_overview", Request{}); err != nil {
		t.Fatal("an access token expired early", err)
	}
	f.clock.advance(time.Millisecond)
	_, err = f.s.CallAuthorized(t.Context(), reader, "ui_overview", Request{})
	consoleError(t, err, "unauthorized")
}

func TestDisablingAnAccountRevokesItsConnectors(t *testing.T) {
	f := newConnectorFixture(t)
	tokens := f.tokens(t, "iris.read offline_access", 1)
	other := newSessionAccount(t, f.s, "other person", "member")
	otherTokens, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, func() ConnectorExchange {
		p := issueTestSession(t, f.s, other, 2)
		approved, err := f.s.ApproveConnectorRequest(t.Context(), p, f.request(t, "iris.read", 3))
		if err != nil {
			t.Fatal(err)
		}
		verifier, _ := pkcePair(3)
		return ConnectorExchange{Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: connectorTestResource}
	}())
	if err != nil {
		t.Fatal(err)
	}
	// A role change alone keeps the grant; the live check follows the account.
	current, _ := f.s.GetConsoleAccount(t.Context(), f.account.ID)
	if _, err = f.s.ReplaceConsoleAccess(t.Context(), f.account.ID, current.EditRevision, "member", false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(tokens.AccessToken), "ui_overview", Request{}); err != nil {
		t.Fatal(err)
	}
	// A disabled account stops even before its grants are revoked.
	if _, err = f.s.db.Exec("UPDATE ConsoleAccount SET disabled=1 WHERE id=?", f.account.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(tokens.AccessToken), "ui_overview", Request{})
	consoleError(t, err, "unauthorized")
	if _, err = f.s.db.Exec("UPDATE ConsoleAccount SET disabled=0 WHERE id=?", f.account.ID); err != nil {
		t.Fatal(err)
	}
	current, _ = f.s.GetConsoleAccount(t.Context(), f.account.ID)
	if _, err = f.s.ReplaceConsoleAccess(t.Context(), f.account.ID, current.EditRevision, "member", true, nil); err != nil {
		t.Fatal(err)
	}
	current, _ = f.s.GetConsoleAccount(t.Context(), f.account.ID)
	if _, err = f.s.ReplaceConsoleAccess(t.Context(), f.account.ID, current.EditRevision, "member", false, nil); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken)
	consoleError(t, err, "unauthorized")
	_, err = f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(tokens.RefreshToken))
	consoleError(t, err, "invalid_grant")
	if _, err = f.s.AuthenticateConnectorToken(t.Context(), otherTokens.AccessToken); err != nil {
		t.Fatal("another account's grant was revoked", err)
	}
}

func TestOperatorsListAndRevokeAnAccountsGrants(t *testing.T) {
	f := newConnectorFixture(t)
	tokens := f.tokens(t, "iris.read", 1)
	operator := newSessionAccount(t, f.s, "operator", "operator")
	op := issueTestSession(t, f.s, operator, 9)
	grants, err := f.s.ListConnectorGrants(t.Context(), op, f.account.ID)
	if err != nil || len(grants) != 1 || grants[0].ClientName != "Claude" || grants[0].ClientID != f.client.ID ||
		!slices.Equal(grants[0].Scopes, []string{"iris.read"}) || grants[0].Resource != connectorTestResource {
		t.Fatalf("grants %+v, %v", grants, err)
	}
	_, err = f.s.ListConnectorGrants(t.Context(), f.person, f.account.ID)
	consoleError(t, err, "forbidden")
	err = f.s.RevokeConnectorGrant(t.Context(), f.person, grants[0].ID)
	consoleError(t, err, "forbidden")
	err = f.s.RevokeConnectorGrant(t.Context(), op, "cg_unknown")
	consoleError(t, err, "not_found")
	if err = f.s.RevokeConnectorGrant(t.Context(), op, grants[0].ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken)
	consoleError(t, err, "unauthorized")
	if rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleAction WHERE action='connector_revoke' AND actor_account_id='"+operator.ID+"' AND target_account_id='"+f.account.ID+"'") != 1 {
		t.Fatal("the revocation was not audited")
	}
	grants, err = f.s.ListConnectorGrants(t.Context(), op, f.account.ID)
	if err != nil || len(grants) != 0 {
		t.Fatalf("grants after revocation %+v, %v", grants, err)
	}
}

func TestRemovingAClientRevokesItsGrantsAndRequests(t *testing.T) {
	f := newConnectorFixture(t)
	tokens := f.tokens(t, "iris.read offline_access", 1)
	f.code(t, "iris.read", 2)
	f.request(t, "iris.read", 3)
	listed, err := f.s.ListConnectorClients(t.Context())
	if err != nil || len(listed) != 1 || listed[0].Grants != 2 {
		t.Fatalf("listed %+v, %v", listed, err)
	}
	if err = f.s.RemoveConnectorClient(t.Context(), f.client.ID); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"ConnectorClient", "ConnectorGrant", "ConnectorRequest", "ConnectorCode", "ConnectorRefresh"} {
		if connectorRows(t, f.s, table) != 0 {
			t.Fatalf("%s kept rows of a removed client", table)
		}
	}
	_, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken)
	consoleError(t, err, "unauthorized")
	err = f.s.RemoveConnectorClient(t.Context(), f.client.ID)
	consoleError(t, err, "not_found")
}

// A restored copy cannot know which grants were revoked after its backup, so a marked start
// and a prepared copy forget every connector credential while the clients stay registered.
func TestARestoreRevokesEveryConnectorGrant(t *testing.T) {
	f := newConnectorFixture(t)
	tokens := f.tokens(t, "iris.read offline_access", 1)
	f.code(t, "iris.read", 2)
	f.request(t, "iris.read", 3)
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	f.s.lock = nil
	prepared := f.file + ".prepared"
	copyFile(t, f.file, prepared)
	if err := MarkRestored(t.Context(), f.file, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	restored, err := Open(f.file, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.Close() }()
	if !restored.Restored() {
		t.Fatal("the marker was not consumed")
	}
	_, err = restored.AuthenticateConnectorToken(t.Context(), tokens.AccessToken)
	consoleError(t, err, "unauthorized")
	for _, table := range []string{"ConnectorGrant", "ConnectorRequest", "ConnectorCode", "ConnectorRefresh"} {
		if connectorRows(t, restored, table) != 0 {
			t.Fatalf("a restore kept %s rows", table)
		}
	}
	if connectorRows(t, restored, "ConnectorClient") != 1 {
		t.Fatal("a restore removed the registered client")
	}
	if err = MarkRestoredWithHostTokens(t.Context(), prepared, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", prepared)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var grants, clients int
	if err = db.QueryRow("SELECT (SELECT COUNT(*) FROM ConnectorGrant),(SELECT COUNT(*) FROM ConnectorClient)").Scan(&grants, &clients); err != nil || grants != 0 || clients != 1 {
		t.Fatalf("prepared copy: %d grants, %d clients, %v", grants, clients, err)
	}
}

func TestConnectorScopeHelpers(t *testing.T) {
	for _, tc := range []struct {
		scopes, operation string
		allowed           bool
	}{
		{"iris.read", "ui_overview", true},
		{"iris.read", "ui_thread", true},
		{"iris.read", "ui_messages", false},
		{"iris.read iris.send", "ui_messages", true},
		{"iris.send", "ui_threads", false},
		{"iris.read iris.send offline_access", "ui_profile", false},
	} {
		if connectorOperation(tc.scopes, tc.operation) != tc.allowed {
			t.Fatalf("%s with %q: want %v", tc.operation, tc.scopes, tc.allowed)
		}
	}
	if got, err := connectorScopeSet("offline_access iris.read"); err != nil || got != "iris.read offline_access" {
		t.Fatalf("canonical scope %q, %v", got, err)
	}
}

// sweepConnectorFaults runs invoke once on a fresh fixture to learn its storage boundaries,
// then fails each boundary in turn on a fresh fixture of its own. The token operations verify
// a client in one transaction and write in another, so every boundary of both is reached.
// Each failure must surface as the storage fault and leave the database as it was. The last
// fixture then retries without a fault and returns that result.
func sweepConnectorFaults(t *testing.T, setup func(t *testing.T) (*connectorFixture, func() error)) error {
	t.Helper()
	f, invoke := setup(t)
	fault := installFaultDriver(t, f.s, f.file)
	if err := invoke(); err != nil && !errors.As(err, new(*Error)) {
		t.Fatal("the unfaulted run failed", err)
	}
	trace := append([]string(nil), fault.trace...)
	for i := range trace {
		f, invoke = setup(t)
		fault = installFaultDriver(t, f.s, f.file)
		before := databaseState(t, f.s)
		fault.count, fault.at, fault.trace = 0, i+1, nil
		err := invoke()
		fault.at = 0
		if !errors.Is(err, errStorageFault) {
			t.Fatalf("boundary %d (%s) lost storage error: %v", i+1, trace[i], err)
		}
		if databaseState(t, f.s) != before {
			t.Fatalf("boundary %d (%s) committed partial state", i+1, trace[i])
		}
	}
	return invoke()
}

// A storage failure at any boundary of a connector operation leaves no partial credential,
// and the retry succeeds.
func TestConnectorStorageFailuresRollBackAndRetry(t *testing.T) {
	for _, operation := range []string{"add", "list", "remove", "request", "consent", "approve", "deny", "exchange", "exchange-offline", "refresh",
		"revoke", "revoke-unknown", "authenticate", "call", "list-grants", "revoke-grant", "disable"} {
		t.Run(operation, func(t *testing.T) {
			err := sweepConnectorFaults(t, func(t *testing.T) (*connectorFixture, func() error) {
				f := newConnectorFixture(t)
				operator := newSessionAccount(t, f.s, "operator", "operator")
				op := issueTestSession(t, f.s, operator, 9)
				tokens := f.tokens(t, "iris.read offline_access", 1)
				exchange := f.code(t, "iris.read", 2)
				offline := f.code(t, "iris.read offline_access", 3)
				request := f.request(t, "iris.read", 4)
				grants, err := f.s.ListConnectorGrants(t.Context(), op, f.account.ID)
				if err != nil {
					t.Fatal(err)
				}
				current, err := f.s.GetConsoleAccount(t.Context(), f.account.ID)
				if err != nil {
					t.Fatal(err)
				}
				return f, func() error {
					var err error
					switch operation {
					case "add":
						_, _, err = f.s.AddConnectorClient(t.Context(), "Added", []string{connectorTestRedirect}, "")
					case "list":
						_, err = f.s.ListConnectorClients(t.Context())
					case "remove":
						err = f.s.RemoveConnectorClient(t.Context(), f.client.ID)
					case "request":
						_, err = f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, f.authorization("iris.read", 5))
					case "consent":
						_, err = f.s.ConnectorConsentRequest(t.Context(), f.person, request)
					case "approve":
						_, err = f.s.ApproveConnectorRequest(t.Context(), f.person, request)
					case "deny":
						_, err = f.s.DenyConnectorRequest(t.Context(), f.person, request)
					case "exchange":
						_, err = f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
					case "exchange-offline":
						_, err = f.s.ExchangeConnectorCode(t.Context(), f.auth, offline)
					case "refresh":
						_, err = f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(tokens.RefreshToken))
					case "revoke":
						err = f.s.RevokeConnectorToken(t.Context(), f.auth, tokens.RefreshToken)
					case "revoke-unknown":
						err = f.s.RevokeConnectorToken(t.Context(), f.auth, "unknown")
					case "authenticate":
						_, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken)
					case "call":
						_, err = f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(tokens.AccessToken), "ui_overview", Request{})
					case "list-grants":
						_, err = f.s.ListConnectorGrants(t.Context(), op, f.account.ID)
					case "revoke-grant":
						err = f.s.RevokeConnectorGrant(t.Context(), op, grants[0].ID)
					case "disable":
						_, err = f.s.ReplaceConsoleAccess(t.Context(), f.account.ID, current.EditRevision, "member", true, nil)
					}
					return err
				}
			})
			if err != nil {
				t.Fatal("retry failed", err)
			}
		})
	}
}

// A refusal that revokes a grant commits the revocation, and a storage failure commits none of it.
func TestConnectorReuseRevocationIsAtomic(t *testing.T) {
	for _, operation := range []string{"code", "refresh"} {
		t.Run(operation, func(t *testing.T) {
			var last *connectorFixture
			err := sweepConnectorFaults(t, func(t *testing.T) (*connectorFixture, func() error) {
				f := newConnectorFixture(t)
				last = f
				tokens := f.tokens(t, "iris.read offline_access", 1)
				exchange := f.code(t, "iris.read", 2)
				if _, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange); err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(tokens.RefreshToken)); err != nil {
					t.Fatal(err)
				}
				return f, func() error {
					if operation == "code" {
						_, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
						return err
					}
					_, err := f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(tokens.RefreshToken))
					return err
				}
			})
			consoleError(t, err, "invalid_grant")
			if connectorRows(t, last.s, "ConnectorGrant") != 1 {
				t.Fatal("reuse did not revoke exactly its own grant")
			}
		})
	}
}

// tokensFor has the person p signs in as approve a new request, and redeems its code.
func (f *connectorFixture) tokensFor(t *testing.T, p Principal, scope string, n byte) ConnectorTokens {
	t.Helper()
	approved, err := f.s.ApproveConnectorRequest(t.Context(), p, f.request(t, scope, n))
	if err != nil {
		t.Fatal(err)
	}
	verifier, _ := pkcePair(n)
	tokens, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, ConnectorExchange{Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: connectorTestResource})
	if err != nil {
		t.Fatal(err)
	}
	return tokens
}

func (f *connectorFixture) revoked(t *testing.T, tokens ConnectorTokens) {
	t.Helper()
	_, err := f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken)
	consoleError(t, err, "unauthorized")
	_, err = f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(tokens.RefreshToken))
	consoleError(t, err, "invalid_grant")
}

func (f *connectorFixture) current(t *testing.T) ConsoleAccount {
	t.Helper()
	account, err := f.s.GetConsoleAccount(t.Context(), f.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	return account
}

// A new password, an owner recovery and an owner activation each end what the old browser
// authority approved, in the same transaction that ends its sessions.
func TestPasswordChangeRecoveryAndActivationRevokeConnectors(t *testing.T) {
	f := newConnectorFixture(t)
	other := newSessionAccount(t, f.s, "other person", "member")
	otherTokens := f.tokensFor(t, issueTestSession(t, f.s, other, 2), "iris.read offline_access", 2)
	otherAlive := func(when string) {
		t.Helper()
		if _, err := f.s.AuthenticateConnectorToken(t.Context(), otherTokens.AccessToken); err != nil {
			t.Fatalf("%s revoked another account's grant: %v", when, err)
		}
	}

	tokens := f.tokens(t, "iris.read offline_access", 1)
	if err := f.s.ChangeConsolePassword(t.Context(), f.person, f.current(t), consoleOtherArgonTestHash); err != nil {
		t.Fatal(err)
	}
	f.revoked(t, tokens)
	otherAlive("a password change")

	f.person = issueTestSession(t, f.s, f.current(t), 3)
	tokens = f.tokens(t, "iris.read offline_access", 4)
	if _, err := f.s.RecoverConsoleOperator(t.Context(), f.current(t), consoleArgonTestHash); err != nil {
		t.Fatal(err)
	}
	f.revoked(t, tokens)
	otherAlive("an owner recovery")

	// The recovered account is an enabled operator, so the owner can activate the console with it.
	f.person = issueTestSession(t, f.s, f.current(t), 5)
	tokens = f.tokens(t, "iris.read offline_access", 6)
	if _, err := f.s.PrepareConsoleActivation(t.Context(), f.current(t)); err != nil {
		t.Fatal(err)
	}
	f.revoked(t, tokens)
	f.revoked(t, otherTokens)
	if connectorRows(t, f.s, "ConnectorGrant") != 0 || connectorRows(t, f.s, "ConnectorClient") != 1 {
		t.Fatal("activation kept a grant or removed a client")
	}
}

// Code reuse, refresh-token reuse and an RFC 7009 revocation each leave one audit record of
// the account the grant acted as. The record holds no credential: only the action's name.
func TestConnectorReuseAndRevocationAreAudited(t *testing.T) {
	f := newConnectorFixture(t)
	exchange := f.code(t, "iris.read", 1)
	if _, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
	consoleError(t, err, "invalid_grant")
	tokens := f.tokens(t, "iris.read offline_access", 2)
	if _, err = f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(tokens.RefreshToken)); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(tokens.RefreshToken))
	consoleError(t, err, "invalid_grant")
	revoking := f.tokens(t, "iris.read", 3)
	if err = f.s.RevokeConnectorToken(t.Context(), f.auth, revoking.AccessToken); err != nil {
		t.Fatal(err)
	}
	// Revoking a token that names nothing records nothing.
	if err = f.s.RevokeConnectorToken(t.Context(), f.auth, revoking.AccessToken); err != nil {
		t.Fatal(err)
	}
	rows, err := f.s.db.Query(`SELECT actor_kind,actor_account_id,target_account_id,action,outcome FROM ConsoleAction
 WHERE action LIKE 'connector_%' AND action<>'connector_approve' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var kind, actor, target, action, outcome string
		if err = rows.Scan(&kind, &actor, &target, &action, &outcome); err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.Join([]string{kind, actor, target, action, outcome}, " "))
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	prefix := "account " + f.account.ID + " " + f.account.ID + " "
	want := []string{prefix + "connector_code_reuse accepted", prefix + "connector_refresh_reuse accepted", prefix + "connector_token_revoke accepted"}
	if !slices.Equal(got, want) {
		t.Fatalf("audit %q, want %q", got, want)
	}
}

// A grant that no credential can use again is deleted, so the client list, an operator's grant
// list and the restore check count only grants that can still act.
func TestConnectorGrantsWithoutALiveCredentialAreSwept(t *testing.T) {
	f := newConnectorFixture(t)
	count := func() int {
		t.Helper()
		listed, err := f.s.ListConnectorClients(t.Context())
		if err != nil || len(listed) != 1 {
			t.Fatalf("listed %+v, %v", listed, err)
		}
		return listed[0].Grants
	}
	// A code nobody redeemed keeps its grant only while the code lives.
	f.code(t, "iris.read", 1)
	if count() != 1 {
		t.Fatal("a pending code's grant was not counted")
	}
	f.clock.advance(ConnectorCodeLifetime)
	operator := newSessionAccount(t, f.s, "operator", "operator")
	grants, err := f.s.ListConnectorGrants(t.Context(), issueTestSession(t, f.s, operator, 9), f.account.ID)
	if err != nil || len(grants) != 0 || count() != 0 || connectorRows(t, f.s, "ConnectorCode") != 0 {
		t.Fatalf("an unredeemed expired code left its grant: %+v, %v", grants, err)
	}
	// A used code replayed after it expired is unknown and revokes nothing.
	exchange := f.code(t, "iris.read", 2)
	tokens, err := f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
	if err != nil {
		t.Fatal(err)
	}
	f.clock.advance(ConnectorCodeLifetime)
	_, err = f.s.ExchangeConnectorCode(t.Context(), f.auth, exchange)
	consoleError(t, err, "invalid_grant")
	if _, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken); err != nil || count() != 1 {
		t.Fatal("an expired code's replay revoked its grant", err)
	}
	// Without offline_access the grant ends with its access token.
	f.clock.advance(ConnectorAccessLifetime - ConnectorCodeLifetime)
	if count() != 0 {
		t.Fatal("a grant without a live credential was counted")
	}
	// A refresh token keeps its grant after the access token expires, until it expires too.
	offline := f.tokens(t, "iris.read offline_access", 3)
	f.clock.advance(ConnectorAccessLifetime)
	if count() != 1 {
		t.Fatal("a grant with a live refresh token was swept")
	}
	if _, err = f.s.RefreshConnectorToken(t.Context(), f.auth, f.refresh(offline.RefreshToken)); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(ConnectorRefreshLifetime)
	if count() != 0 || connectorRows(t, f.s, "ConnectorRefresh") != 0 {
		t.Fatal("an expired refresh token kept its grant")
	}
}

// A row the lists cannot read fails the whole call: it is never shown as empty or skipped.
func TestConnectorListsRefuseRowsTheyCannotRead(t *testing.T) {
	f := newConnectorFixture(t)
	f.tokens(t, "iris.read", 1)
	operator := newSessionAccount(t, f.s, "operator", "operator")
	op := issueTestSession(t, f.s, operator, 9)
	corrupt := func(query string) {
		t.Helper()
		if _, err := f.s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	corrupt("UPDATE ConnectorGrant SET created_ms='later'")
	if grants, err := f.s.ListConnectorGrants(t.Context(), op, f.account.ID); err == nil || grants != nil {
		t.Fatalf("an unreadable grant listed as %+v, %v", grants, err)
	}
	corrupt("UPDATE ConnectorGrant SET created_ms=1")
	corrupt("UPDATE ConnectorClient SET redirect_uris='not json'")
	if clients, err := f.s.ListConnectorClients(t.Context()); err == nil || clients != nil {
		t.Fatalf("an unreadable client listed as %+v, %v", clients, err)
	}
	// An authorization request fails as a storage error, not as an OAuth refusal a client sees.
	_, err := f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, f.authorization("iris.read", 2))
	if err == nil || errors.As(err, new(*Error)) {
		t.Fatalf("an unreadable client gave %v", err)
	}
	corrupt("UPDATE ConnectorClient SET redirect_uris='[]',created_ms='later'")
	if clients, err := f.s.ListConnectorClients(t.Context()); err == nil || clients != nil {
		t.Fatalf("an unreadable client listed as %+v, %v", clients, err)
	}
}

// Two refreshes with one token race. The store serializes them: one rotates, and the other
// sees a spent token and revokes the grant, so even the winner's new tokens stop. A client
// that lost the first response and retried is treated the same way.
func TestParallelRefreshesWithOneTokenRevokeTheGrant(t *testing.T) {
	f := newConnectorFixture(t)
	tokens := f.tokens(t, "iris.read offline_access", 1)
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]ConnectorTokens, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() {
			<-start
			results[i], errs[i] = f.s.RefreshConnectorToken(context.Background(), f.auth, f.refresh(tokens.RefreshToken))
		})
	}
	close(start)
	wg.Wait()
	winner := slices.IndexFunc(errs, func(err error) bool { return err == nil })
	if winner < 0 {
		t.Fatalf("no refresh succeeded: %v", errs)
	}
	consoleError(t, errs[1-winner], "invalid_grant")
	f.revoked(t, results[winner])
	if connectorRows(t, f.s, "ConnectorGrant") != 0 || connectorRows(t, f.s, "ConnectorRefresh") != 0 {
		t.Fatal("a raced refresh left the grant")
	}
}
