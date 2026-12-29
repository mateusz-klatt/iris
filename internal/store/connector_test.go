package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
)

const (
	connectorTestResource = "https://hub.example/mcp"
	connectorTestRedirect = "https://claude.ai/api/mcp/auth_callback"
)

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
	s, clock, file := testStore(t)
	s.EnableConnectorSend()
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

// anotherAssistant is the same person with another client.
func (f *connectorFixture) anotherAssistant(t *testing.T) *connectorFixture {
	t.Helper()
	client, secret, err := f.s.AddConnectorClient(t.Context(), "Another", []string{connectorTestRedirect}, "")
	if err != nil {
		t.Fatal(err)
	}
	other := *f
	other.client, other.auth = client, ConnectorClientAuth{ID: client.ID, Secret: secret, Method: ConnectorSecretBasic}
	return &other
}

// legacyTwin is a second live grant of the same person and client, as one from before a new
// approval replaced the earlier ones can be after an upgrade.
func (f *connectorFixture) legacyTwin(t *testing.T, scope string, n byte) ConnectorTokens {
	t.Helper()
	other := f.anotherAssistant(t)
	tokens := other.tokens(t, scope, n)
	if _, err := f.s.db.Exec("UPDATE ConnectorGrant SET client_id=? WHERE client_id=?", f.client.ID, other.client.ID); err != nil {
		t.Fatal(err)
	}
	return tokens
}

// anotherPerson uses the same client.
func (f *connectorFixture) anotherPerson(t *testing.T, n byte) *connectorFixture {
	t.Helper()
	other := *f
	other.account = newSessionAccount(t, f.s, "person "+string(rune('a'+n)), "member")
	other.person = issueTestSession(t, f.s, other.account, 100+n)
	return &other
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
	approved, err := f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, f.person, f.request(t, scope, n))
	if err != nil {
		t.Fatal(err)
	}
	verifier, _ := pkcePair(n)
	return ConnectorExchange{Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: connectorTestResource}
}

func (f *connectorFixture) tokens(t *testing.T, scope string, n byte) ConnectorTokens {
	t.Helper()
	tokens, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, f.code(t, scope, n))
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
		"https://[::1/cb", "https://user@example.com/cb", "https:///cb", "https://:443/cb", long, "HTTPS://example.com/cb",
		// Go parses these and browsers do not.
		"https://\u0441laude.ai:65536/cb", "https://example.com:99999999999999999999/cb", "https://[fe80::1%25en0]/cb", "https://[::1::]/cb",
		"https://[127.0.0.1]:8443/cb", "https://127.1:8443/cb",
		// Browsers parse these and refuse to open them.
		"https://example.com:6000/cb", "https://example.com:06000/cb", "https://example.com:0/cb", "https://example.com:10080/cb",
		"https://a<b.example/cb", "https://1.2.3.256/cb", "https://example.1/cb", "https://example.0x1f/cb", "https://12345678901/cb"} {
		if validRedirectURI(uri) {
			t.Fatalf("accepted redirect URI %q", uri)
		}
	}
	for _, uri := range []string{"https://example.com", "https://example.com:8443/cb?x=1", "https://[::1]/cb", "https://[::ffff:192.0.2.1]/cb",
		"https://example.com:6001/cb", "https://example.com:65535/cb", "https://example.com:/cb", "https://192.0.2.1/cb", "https://192.0.2.1./cb", "https://1.example/cb", "https://b\u00fccher.example/cb"} {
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
		{"Claude\u202e", []string{connectorTestRedirect}, ""},
		{"Clau\u2067de", []string{connectorTestRedirect}, ""},
		{"\u200fClaude", []string{connectorTestRedirect}, ""},
		{"Claude\u061c", []string{connectorTestRedirect}, ""},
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

	// A secret is 384 random bits, and only its SHA-256 digest is stored.
	redirects := []string{"https://chatgpt.com/connector_platform_oauth_redirect", connectorTestRedirect}
	client, secret, err := s.AddConnectorClient(t.Context(), "ChatGPT", redirects, ConnectorSecretPost)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(secret)
	if !strings.HasPrefix(client.ID, "cc_") || client.AuthMethod != ConnectorSecretPost || !slices.Equal(client.RedirectURIs, redirects) || err != nil || len(raw) != 48 {
		t.Fatalf("unexpected client %+v, %d secret bytes, %v", client, len(raw), err)
	}
	var record []byte
	sum := sha256.Sum256([]byte(secret))
	if err = s.db.QueryRow("SELECT secret_digest FROM ConnectorClient WHERE id=?", client.ID).Scan(&record); err != nil || !slices.Equal(record, sum[:]) {
		t.Fatalf("the secret is not stored as its digest: %v", err)
	}
	listed, err := s.ListConnectorClients(t.Context())
	if err != nil || len(listed) != 1 || listed[0].ID != client.ID || !slices.Equal(listed[0].RedirectURIs, redirects) || listed[0].Grants != 0 {
		t.Fatalf("listed %+v, %v", listed, err)
	}
	encoded, _ := json.Marshal(listed)
	if strings.Contains(string(encoded), secret) || strings.Contains(string(encoded), base64.StdEncoding.EncodeToString(sum[:])) {
		t.Fatal("the list carries the secret or its digest")
	}
	other, again, err := s.AddConnectorClient(t.Context(), "Claude", []string{connectorTestRedirect}, "")
	if err != nil || other.AuthMethod != ConnectorSecretBasic || again == secret {
		t.Fatalf("default auth method %q, fresh secret %v, %v", other.AuthMethod, again != secret, err)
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
		{"invalid_request", func(a *ConnectorAuthorization) { a.State = strings.Repeat("s", 4097) }},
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
	in := valid
	in.Scope = "offline_access iris.send iris.read iris.read"
	// Asking writes nothing, however often it is asked: the request lives only in its value.
	before := databaseState(t, f.s)
	var request string
	for range 100 {
		var err error
		if request, err = f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, in); err != nil {
			t.Fatal(err)
		}
	}
	if databaseState(t, f.s) != before {
		t.Fatal("an authorization request wrote to the database")
	}
	consent, err := f.s.ConnectorConsentRequest(t.Context(), connectorTestResource, f.person, request)
	if err != nil || consent.ClientName != "Claude" || !slices.Equal(consent.Scopes, []string{"iris.read", "iris.send", "offline_access"}) ||
		consent.ExpiresMS != f.clock.Now().Add(ConnectorRequestLifetime).UnixMilli() {
		t.Fatalf("consent %+v, %v", consent, err)
	}
	if strings.Contains(request, f.auth.Secret) || request == f.request(t, "iris.read", 1) {
		t.Fatal("a request value carries the secret or repeats")
	}
}

// signConnectorRequest makes a value under the store's own key, as a forger who stole the
// key could. It shows what the checks after the signature refuse.
func signConnectorRequest(t *testing.T, s *Store, payload []byte) string {
	t.Helper()
	var key []byte
	if err := s.db.QueryRow("SELECT key FROM ConnectorKey").Scan(&key); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(append(payload, connectorRequestMAC(key, payload)...))
}

func TestConnectorAuthorizationBoundsConsentLinks(t *testing.T) {
	f := newConnectorFixture(t)
	const scheme = "https://"
	var in ConnectorAuthorization
	// JSON escaping can expand printable input beyond its byte length. The largest state, 4096
	// bytes, has to survive the round trip too.
	for _, fill := range []string{"<", "&", `"`, `\`, "\u2028", "é"} {
		in = f.authorization("iris.read iris.send offline_access", 1)
		full := func(prefix string, size int) string {
			return prefix + strings.Repeat(fill, (size-len(prefix))/len(fill))
		}
		in.Resource = full(scheme, 1024) + "/mcp"
		redirect := full("https://assistant.example/cb?x=", maxRedirectURI)
		client, _, err := f.s.AddConnectorClient(t.Context(), "Long redirect", []string{redirect}, "")
		if err != nil {
			t.Fatal(err)
		}
		in.ClientID, in.RedirectURI, in.State = client.ID, redirect, full("", 4096)
		value, err := f.s.RequestConnectorAuthorization(t.Context(), in.Resource, in)
		if err != nil || len(value) > 20<<10 {
			t.Fatalf("maximum-sized consent fields of %q produced %d characters: %v", fill, len(value), err)
		}
		if _, err := f.s.ConnectorConsentRequest(t.Context(), in.Resource, f.person, value); err != nil {
			t.Fatal("consent refused a bounded link", err)
		}
		denied, err := f.s.DenyConnectorRequest(t.Context(), in.Resource, f.person, value)
		if err != nil || denied != (ConnectorRedirect{RedirectURI: redirect, State: in.State}) {
			t.Fatalf("a state of %q did not come back whole: %v", fill, err)
		}
	}
	for _, resource := range []string{
		strings.TrimSuffix(in.Resource, "/mcp") + "x/mcp",
		scheme + strings.Repeat("&", 32_768) + "/mcp",
	} {
		in.Resource = resource
		value, err := f.s.RequestConnectorAuthorization(t.Context(), resource, in)
		var domain *Error
		if value != "" || !errors.As(err, &domain) || domain.Code != "invalid_target" {
			t.Errorf("store signed an oversized resource or returned the wrong error, signed length %d", len(value))
		}
	}
}

func TestSignedConnectorRequestsExpireAndCannotBeForgedOrReplayed(t *testing.T) {
	f := newConnectorFixture(t)
	first := f.request(t, "iris.read", 1)
	f.clock.advance(ConnectorRequestLifetime - time.Millisecond)
	if _, err := f.s.ConnectorConsentRequest(t.Context(), connectorTestResource, f.person, first); err != nil {
		t.Fatal("a request expired early", err)
	}
	f.clock.advance(time.Millisecond)
	_, err := f.s.ConnectorConsentRequest(t.Context(), connectorTestResource, f.person, first)
	consoleError(t, err, "not_found")
	_, err = f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, f.person, first)
	consoleError(t, err, "not_found")

	request := f.request(t, "iris.read", 1)
	raw, _ := base64.RawURLEncoding.DecodeString(request)
	flipped := slices.Clone(raw)
	flipped[2] ^= 1
	payload := raw[:len(raw)-sha256.Size]
	var decoded connectorRequest
	if err = json.Unmarshal(payload, &decoded); err != nil || decoded.ClientID != f.client.ID || len(decoded.Nonce) != 16 {
		t.Fatalf("decoded %+v, %v", decoded, err)
	}
	// A value whose signature is valid can still name what it must not.
	widened := decoded
	widened.RedirectURI = "https://attacker.example/cb"
	widenedJSON, _ := json.Marshal(widened)
	for name, value := range map[string]string{
		"empty":            "",
		"oversized":        strings.Repeat("x", 32_769),
		"not base64":       "%%%",
		"short":            base64.RawURLEncoding.EncodeToString(raw[:sha256.Size-1]),
		"tampered":         base64.RawURLEncoding.EncodeToString(flipped),
		"unsigned":         base64.RawURLEncoding.EncodeToString(payload),
		"not json":         signConnectorRequest(t, f.s, []byte("not json")),
		"unregistered uri": signConnectorRequest(t, f.s, widenedJSON),
	} {
		_, err = f.s.ConnectorConsentRequest(t.Context(), connectorTestResource, f.person, value)
		want := "not_found"
		if name == "unregistered uri" {
			want = "invalid_redirect_uri"
		}
		consoleError(t, err, want)
		_, err = f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, f.person, value)
		consoleError(t, err, want)
	}
	if connectorRows(t, f.s, "ConnectorGrant") != 0 || connectorRows(t, f.s, "ConnectorRequestUsed") != 0 {
		t.Fatal("a refused value made a grant or used a nonce")
	}

	// A value is decided once: approving or denying it again is refused, even within its lifetime.
	if _, err = f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, f.person, request); err != nil {
		t.Fatal(err)
	}
	for _, decide := range []func(context.Context, string, Principal, string) (ConnectorRedirect, error){f.s.ApproveConnectorRequest, f.s.DenyConnectorRequest} {
		_, err = decide(t.Context(), connectorTestResource, f.person, request)
		consoleError(t, err, "not_found")
	}
	_, err = f.s.ConnectorConsentRequest(t.Context(), connectorTestResource, f.person, request)
	consoleError(t, err, "not_found")
	if connectorRows(t, f.s, "ConnectorGrant") != 1 || connectorRows(t, f.s, "ConnectorRequestUsed") != 1 {
		t.Fatal("a replayed approval made a second grant")
	}
	// The nonce is kept only while its value could still be presented.
	f.clock.advance(ConnectorRequestLifetime)
	if _, err = f.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if connectorRows(t, f.s, "ConnectorRequestUsed") != 0 {
		t.Fatal("an expired nonce was kept")
	}
}

func TestDecidedConnectorRequestStaysSpentAfterClockRollback(t *testing.T) {
	f := newConnectorFixture(t)
	request := f.request(t, ConnectorScopeRead, 1)
	if _, err := f.s.DenyConnectorRequest(t.Context(), connectorTestResource, f.person, request); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(ConnectorRequestLifetime)
	if _, err := f.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if connectorRows(t, f.s, "ConnectorRequestUsed") != 0 {
		t.Fatal("the expired nonce was not pruned")
	}
	f.clock.wall = f.clock.wall.Add(-time.Minute)
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(f.file, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if _, err = reopened.ApproveConnectorRequest(t.Context(), connectorTestResource, f.person, request); err == nil {
		t.Fatal("clock rollback reopened a decided request after nonce cleanup and restart")
	}
	consoleError(t, err, "not_found")
	f.s = reopened
	fresh := f.request(t, ConnectorScopeRead, 2)
	if _, err := reopened.ApproveConnectorRequest(t.Context(), connectorTestResource, f.person, fresh); err != nil {
		t.Fatal("a fresh request with expiry above the floor did not work", err)
	}
}

// rollBack moves the wall clock back, as a bad NTP step or a restored VM would, and
// reopens the store so only the persisted floor can remember the later time.
func (f *connectorFixture) rollBack(t *testing.T, d time.Duration) {
	t.Helper()
	f.clock.wall = f.clock.wall.Add(-d)
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(f.file, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	f.s = reopened
}

// Signing a request writes nothing, so only the start that signed it can vouch for its expiry.
func TestUndecidedConnectorRequestEndsWithTheHubThatSignedIt(t *testing.T) {
	f := newConnectorFixture(t)
	// The last connector write, if any, is long past when the link is signed.
	f.clock.advance(time.Hour)
	request := f.request(t, ConnectorScopeRead, 1)
	f.clock.advance(2 * ConnectorRequestLifetime)
	f.rollBack(t, 3*ConnectorRequestLifetime)
	person := issueTestSession(t, f.s, f.account, 2)
	_, err := f.s.ConnectorConsentRequest(t.Context(), connectorTestResource, person, request)
	consoleError(t, err, "not_found")
	_, err = f.s.DenyConnectorRequest(t.Context(), connectorTestResource, person, request)
	consoleError(t, err, "not_found")
	_, err = f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, person, request)
	consoleError(t, err, "not_found")
	if _, err = f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, person, f.request(t, ConnectorScopeRead, 2)); err != nil {
		t.Fatal("a request signed after the restart did not work", err)
	}
}

func TestExpiredConnectorAccessStaysDeadAfterClockRollback(t *testing.T) {
	f := newConnectorFixture(t)
	issued := f.tokens(t, "iris.read offline_access", 1)
	exchange := f.code(t, ConnectorScopeRead, 2)
	f.clock.advance(ConnectorAccessLifetime + time.Minute)
	// One row per table: the redeemed code goes, and the pending one stays behind.
	f.s.connectorSweepBatch, f.s.connectorSweepBatches = 1, 1
	if _, err := f.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The grant stays live through its refresh token, so its expired access digest is not pruned.
	if connectorRows(t, f.s, "ConnectorGrant") != 2 || connectorRows(t, f.s, "ConnectorCode") != 1 ||
		rowCount(t, f.s, "SELECT COUNT(*) FROM ConnectorCode WHERE digest=?", connectorDigest(exchange.Code)) != 1 {
		t.Fatal("the bounded sweep did not keep the live grant and the second code")
	}
	f.rollBack(t, ConnectorAccessLifetime)
	if f.s.ConnectorTokenCandidate(issued.AccessToken, connectorTestResource) != "" {
		t.Error("admission accepted an access token that expired before the rollback")
	}
	if _, err := f.s.AuthenticateConnectorToken(t.Context(), issued.AccessToken, connectorTestResource); err == nil {
		t.Error("clock rollback revived an expired access token")
	}
	_, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange)
	consoleError(t, err, "invalid_grant")
	if err := f.s.RevokeConnectorToken(t.Context(), f.auth, issued.AccessToken); err != nil {
		t.Fatal(err)
	}
	if rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleAction WHERE action='connector_token_revoke'") != 0 {
		t.Error("an expired access token still revoked its grant after the rollback")
	}
	// Tokens issued after the rollback count from the floor, so they are usable at once.
	fresh, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(issued.RefreshToken))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.AuthenticateConnectorToken(t.Context(), fresh.AccessToken, connectorTestResource); err != nil {
		t.Fatal("a token issued after the rollback was born expired", err)
	}
}

func TestExpiredConnectorAccessStaysDeadWhenTheClockStepsBackBetweenSweeps(t *testing.T) {
	f := newConnectorFixture(t)
	early := f.tokens(t, "iris.read offline_access", 1)
	f.clock.advance(ConnectorAccessLifetime + time.Minute)
	// No sweep runs. The wall clock steps back into the token's lifetime while the hub runs.
	f.clock.wall = f.clock.wall.Add(-10 * time.Minute)
	if f.s.ConnectorTokenCandidate(early.AccessToken, connectorTestResource) != "" {
		t.Error("admission accepted an access token after the wall clock stepped back")
	}
	if _, err := f.s.AuthenticateConnectorToken(t.Context(), early.AccessToken, connectorTestResource); err == nil {
		t.Error("a backward step of the wall clock revived an expired access token")
	}
	// A connector write persists the clock, so a restart resumes from it even if the wall
	// clock is further back still.
	later := f.anotherPerson(t, 2).tokens(t, ConnectorScopeRead, 2)
	f.rollBack(t, 5*time.Minute)
	if _, err := f.s.AuthenticateConnectorToken(t.Context(), early.AccessToken, connectorTestResource); err == nil {
		t.Error("a restart behind the last persisted write revived an expired access token")
	}
	if _, err := f.s.AuthenticateConnectorToken(t.Context(), later.AccessToken, connectorTestResource); err != nil {
		t.Fatal("the token issued at the persisted time stopped working", err)
	}
}

func TestConnectorCodeRedemptionMayOmitTheRedirectURI(t *testing.T) {
	f := newConnectorFixture(t)
	exchange := f.code(t, ConnectorScopeRead, 1)
	exchange.RedirectURI = ""
	if _, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange); err != nil {
		t.Fatal("a redemption without redirect_uri was refused", err)
	}
	mismatched := f.code(t, ConnectorScopeRead, 2)
	mismatched.RedirectURI = connectorTestRedirect + "/other"
	_, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, mismatched)
	consoleError(t, err, "invalid_grant")
}

func TestConnectorGrantCleanupResumesABoundedScan(t *testing.T) {
	f := newConnectorFixture(t)
	now := f.clock.Now().UnixMilli()
	// Four grants whose access tokens expired but whose refresh tokens live, ahead of one
	// grant with nothing left.
	for i := range 5 {
		grant := fmt.Sprintf("cg_scan%d", i)
		if _, err := f.s.db.Exec(`INSERT INTO ConnectorGrant(id,client_id,account_id,scopes,resource,created_ms,access_digest,access_scopes,access_expires_ms)
 VALUES(?,?,?,'iris.read offline_access',?,1,randomblob(32),'iris.read',?)`, grant, f.client.ID, f.account.ID, connectorTestResource, i+1); err != nil {
			t.Fatal(err)
		}
		if i < 4 {
			if _, err := f.s.db.Exec("INSERT INTO ConnectorRefresh(digest,grant_id,created_ms,expires_ms) VALUES(randomblob(32),?,1,?)", grant, now+time.Hour.Milliseconds()); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, scan := range []struct {
		sql, seek string
		args      []any
	}{
		{connectorGrantsTied, "connector_grant_expiry (<expr>=? AND rowid>?)", []any{0, 0, 2}},
		{connectorGrantsLater, "connector_grant_expiry (<expr>>? AND <expr><?)", []any{0, now, 2}},
	} {
		rows, err := f.s.db.Query("EXPLAIN QUERY PLAN "+scan.sql, scan.args...)
		if err != nil {
			t.Fatal(err)
		}
		var details []string
		for rows.Next() {
			var id, parent, reserved int
			var detail string
			if err := rows.Scan(&id, &parent, &reserved, &detail); err != nil {
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		_ = rows.Close()
		if joined := strings.Join(details, "\n"); !strings.Contains(joined, scan.seek) || strings.Contains(joined, "TEMP B-TREE") {
			t.Fatalf("the scan does not seek to %s in index order: %v", scan.seek, details)
		}
	}
	f.s.connectorSweepBatch, f.s.connectorSweepBatches = 2, 1
	stale := func() int { return rowCount(t, f.s, "SELECT COUNT(*) FROM ConnectorGrant WHERE id='cg_scan4'") }
	for run, want := range []struct {
		stale  int
		cursor int64
	}{{1, 2}, {1, 4}, {0, 0}} {
		if _, err := f.s.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
		if stale() != want.stale || f.s.connectorGrantCursor.expiresMS != want.cursor {
			t.Fatalf("run %d: stale grant present=%d, cursor at expiry %d", run, stale(), f.s.connectorGrantCursor.expiresMS)
		}
	}
	if connectorRows(t, f.s, "ConnectorGrant") != 4 {
		t.Fatal("cleanup removed a grant that still holds a refresh token")
	}
}

// Grants awaiting redemption all share expiry 0. A batch deep among them reads no more pages
// than the first one does, and successive batches examine each of them once.
func TestConnectorGrantCleanupSeeksPastTiedExpiries(t *testing.T) {
	f := newConnectorFixture(t)
	const grants = 20_000
	if _, err := f.s.db.Exec(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<?)
INSERT INTO ConnectorGrant(id,client_id,account_id,scopes,resource,created_ms)
 SELECT printf('cg_tied%06d',n),?,?,'iris.read',?,1 FROM seq`, grants, f.client.ID, f.account.ID, connectorTestResource); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec(`INSERT INTO ConnectorCode(digest,grant_id,redirect_uri,code_challenge,created_ms,expires_ms)
 SELECT randomblob(32),id,'','',1,? FROM ConnectorGrant`, f.clock.Now().Add(ConnectorCodeLifetime).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// batch cleans up one batch of two and returns the pages SQLite fetched for it.
	batch := func() int {
		t.Helper()
		var pages int
		err := f.s.transact(t.Context(), "test_write", func(tx *transaction) error {
			fetched := func() (total int, err error) {
				err = tx.conn.Raw(func(dc any) error {
					for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
						n, _, err := dc.(*keepingConn).sqliteConn.(sqlite.DBStatus).Status(op, true)
						if err != nil {
							return err
						}
						total += n
					}
					return nil
				})
				return total, err
			}
			if _, err := fetched(); err != nil { // resets the counters
				return err
			}
			if _, err := tx.sweepConnectorGrants(f.s.connectorNow(), 2); err != nil {
				return err
			}
			var err error
			pages, err = fetched()
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return pages
	}
	row := func(n int) int64 {
		t.Helper()
		var rowid int64
		if err := f.s.db.QueryRow("SELECT rowid FROM ConnectorGrant WHERE id=?", fmt.Sprintf("cg_tied%06d", n)).Scan(&rowid); err != nil {
			t.Fatal(err)
		}
		return rowid
	}
	batch() // warms the page cache and the schema
	f.s.connectorGrantCursor = connectorGrantCursor{}
	first := batch()
	if f.s.connectorGrantCursor != (connectorGrantCursor{rowid: row(2)}) {
		t.Fatalf("the first batch left the cursor at %+v", f.s.connectorGrantCursor)
	}
	f.s.connectorGrantCursor.rowid = row(grants - 4)
	if deep := batch(); deep > first+10 {
		t.Fatalf("a batch behind %d tied grants fetched %d pages, and the first one %d", grants-4, deep, first)
	}
	if f.s.connectorGrantCursor.rowid != row(grants-2) {
		t.Fatalf("a deep batch left the cursor at %+v", f.s.connectorGrantCursor)
	}
	// The last tied grants fill the batch. The next one finds nothing left and starts again.
	batch()
	batch()
	if f.s.connectorGrantCursor != (connectorGrantCursor{}) || connectorRows(t, f.s, "ConnectorGrant") != grants {
		t.Fatalf("the pass ended at %+v", f.s.connectorGrantCursor)
	}
}

func TestConnectorSuccessorStaysDeadAfterPartialSweepAndRollback(t *testing.T) {
	f := newConnectorFixture(t)
	issued := f.tokens(t, "iris.read offline_access", 1)
	successor, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(issued.RefreshToken))
	if err != nil {
		t.Fatal(err)
	}
	f.clock.advance(ConnectorRefreshLifetime)
	f.s.connectorSweepBatch, f.s.connectorSweepBatches = 1, 1
	if _, err := f.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rowCount(t, f.s, "SELECT COUNT(*) FROM ConnectorRefresh WHERE digest=?", connectorDigest(successor.RefreshToken)) != 1 ||
		rowCount(t, f.s, "SELECT COUNT(*) FROM ConnectorRefresh WHERE digest=?", connectorDigest(issued.RefreshToken)) != 0 {
		t.Fatal("the bounded sweep did not prune the spent token before its successor")
	}
	f.rollBack(t, time.Hour)
	if _, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(successor.RefreshToken)); err == nil {
		t.Fatal("clock rollback revived an expired successor whose predecessor was pruned")
	}
	if err := f.s.RevokeConnectorToken(t.Context(), f.auth, successor.RefreshToken); err != nil {
		t.Fatal(err)
	}
	clients, err := f.s.ListConnectorClients(t.Context())
	if err != nil || clients[0].Grants != 0 || rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleAction WHERE action='connector_token_revoke'") != 0 {
		t.Fatalf("the expired grant was counted or revoked as live: %+v, %v", clients, err)
	}
	if count, err := CountCopiedConnectorGrants(t.Context(), f.s.readDB, f.clock.Now()); err != nil || count != 0 {
		t.Fatalf("restore check counted %d expired grants as live after the rollback: %v", count, err)
	}
}

func TestDefiniteConnectorRefusalsNeverWaitForTheWriter(t *testing.T) {
	f := newConnectorFixture(t)
	issued := f.tokens(t, "iris.read offline_access", 1)
	rotated, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(issued.RefreshToken))
	if err != nil {
		t.Fatal(err)
	}
	unknown := ConnectorExchange{Code: "unissued code", CodeVerifier: strings.Repeat("a", 43), RedirectURI: connectorTestRedirect, Resource: connectorTestResource}
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		before := f.s.TransactionCount()
		_, err := f.s.ExchangeConnectorCode(ctx, connectorTestResource, f.auth, unknown)
		consoleError(t, err, "invalid_grant")
		_, err = f.s.RefreshConnectorToken(ctx, connectorTestResource, f.auth, f.refresh("unissued refresh token"))
		consoleError(t, err, "invalid_grant")
		_, err = f.s.RefreshConnectorToken(ctx, connectorTestResource, f.auth, f.refresh(rotated.RefreshToken))
		var busy ConnectorRetryAfter
		if !errors.As(err, &busy) || time.Duration(busy)*time.Second != ConnectorRefreshInterval {
			t.Errorf("an early refresh waited for the writer: %v", err)
		}
		if got := f.s.TransactionCount() - before; got != 3 {
			t.Errorf("three definite refusals opened %d transactions, want three reads", got)
		}
		cancel()
	}
}

func TestConnectorSweepDrainsABacklogInShortTransactions(t *testing.T) {
	f := newConnectorFixture(t)
	expired := func(n int) {
		t.Helper()
		if _, err := f.s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO ConnectorRequestUsed SELECT randomblob(16),? FROM n`, n, f.clock.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	// The default run drains far more than one batch.
	expired(3*connectorSweepBatch + 1)
	if _, err := f.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := connectorRows(t, f.s, "ConnectorRequestUsed"); n != 0 {
		t.Fatalf("the sweep left %d expired rows of a backlog", n)
	}
	// Each batch is its own transaction, and a run stops at its cap.
	f.s.connectorSweepBatch, f.s.connectorSweepBatches = 4, 3
	expired(20)
	before := f.s.TransactionCount()
	if _, err := f.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.s.TransactionCount() - before; got != 5+3 {
		t.Errorf("a capped catch-up opened %d transactions, want five for the other history and three batches", got)
	}
	if n := connectorRows(t, f.s, "ConnectorRequestUsed"); n != 8 {
		t.Errorf("a capped catch-up left %d rows, want 8", n)
	}
	// Without a backlog, one batch ends the run.
	f.s.connectorSweepBatches = 10
	before = f.s.TransactionCount()
	if _, err := f.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.s.TransactionCount() - before; got != 5+3 || connectorRows(t, f.s, "ConnectorRequestUsed") != 0 {
		t.Errorf("draining 8 rows in batches of 4 opened %d transactions", got)
	}
}

func TestConnectorAdmissionKeepsOnlyTheConfiguredAudience(t *testing.T) {
	f := newConnectorFixture(t)
	current := f.tokens(t, ConnectorScopeRead, 1)
	const formerResource = "https://old-hub.example/mcp"
	other := f.anotherPerson(t, 2)
	authorization := other.authorization(ConnectorScopeRead, 2)
	authorization.Resource = formerResource
	request, err := f.s.RequestConnectorAuthorization(t.Context(), formerResource, authorization)
	if err != nil {
		t.Fatal(err)
	}
	approved, err := f.s.ApproveConnectorRequest(t.Context(), formerResource, other.person, request)
	if err != nil {
		t.Fatal(err)
	}
	verifier, _ := pkcePair(2)
	former, err := f.s.ExchangeConnectorCode(t.Context(), formerResource, other.auth, ConnectorExchange{Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: formerResource})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.s.connectorAccessByDigest) != 2 {
		t.Fatal("the index did not hold both audiences before the change")
	}
	f.s.RetainConnectorAccess(connectorTestResource)
	want := [sha256.Size]byte(connectorDigest(current.AccessToken))
	candidate, ok := f.s.connectorAccessByDigest[want]
	if len(f.s.connectorAccessByDigest) != 1 || len(f.s.connectorAccessByGrant) != 1 || !ok || f.s.connectorAccessByGrant[candidate.grantID] != want {
		t.Fatalf("the index kept another audience: %d digests, %d grants", len(f.s.connectorAccessByDigest), len(f.s.connectorAccessByGrant))
	}
	if f.s.ConnectorTokenCandidate(former.AccessToken, formerResource) != "" || f.s.ConnectorTokenCandidate(current.AccessToken, connectorTestResource) == "" {
		t.Fatal("admission did not follow the configured audience")
	}
}

func TestConnectorTokenTrafficBoundsHistoryAndWriterUse(t *testing.T) {
	f := newConnectorFixture(t)
	issued := f.tokens(t, "iris.read offline_access", 1)
	rotated, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(issued.RefreshToken))
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(rotated.RefreshToken))
	var busy ConnectorRetryAfter
	if !errors.As(err, &busy) || time.Duration(busy)*time.Second != ConnectorRefreshInterval || !strings.Contains(err.Error(), "retry later") {
		t.Error("an immediate second refresh did not report the retry interval")
	}
	if n := connectorRows(t, f.s, "ConnectorRefresh"); n != 2 {
		t.Errorf("immediate refresh left %d rows, want two", n)
	}
	const expired = 257
	if _, err := f.s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO ConnectorRequestUsed SELECT randomblob(16),? FROM n`, expired, f.clock.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	before := f.s.TransactionCount()
	if err := f.s.RevokeConnectorToken(t.Context(), f.auth, "unissued token"); err != nil {
		t.Fatal(err)
	}
	if got := f.s.TransactionCount() - before; got != 1 {
		t.Errorf("unknown revoke opened %d transactions, want one read", got)
	}
	countExpired := func() int {
		return rowCount(t, f.s, "SELECT COUNT(*) FROM ConnectorRequestUsed WHERE expires_ms<=?", f.clock.Now().UnixMilli())
	}
	if got := countExpired(); got != expired {
		t.Errorf("request path pruned expired rows, leaving %d", got)
	}
	if _, err := f.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := countExpired(); got != 0 {
		t.Errorf("background sweep left %d expired rows, want its batches to drain them", got)
	}
}

func TestConnectorWriterAdmissionBoundsEachAuthenticatedClient(t *testing.T) {
	f := newConnectorFixture(t)
	codes := []ConnectorExchange{f.code(t, ConnectorScopeRead, 1), f.anotherPerson(t, 2).code(t, ConnectorScopeRead, 2), f.anotherPerson(t, 3).code(t, ConnectorScopeRead, 3)}
	f.s.mu.Lock()
	unlock := sync.OnceFunc(f.s.mu.Unlock)
	defer unlock()
	queued := make(chan struct{}, 2)
	done := make(chan error, 2)
	for _, code := range codes[:2] {
		go func() {
			ctx := withLockObserver(t.Context(), lockObserver{beforeLock: func() { queued <- struct{}{} }, afterUnlock: func(time.Duration, time.Duration) {}})
			_, err := f.s.ExchangeConnectorCode(ctx, connectorTestResource, f.auth, code)
			done <- err
		}()
	}
	for range 2 {
		select {
		case <-queued:
		case <-time.After(3 * time.Second):
			t.Fatal("an admitted request did not reach the writer queue")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := f.s.ExchangeConnectorCode(ctx, connectorTestResource, f.auth, codes[2])
	var busy ConnectorRetryAfter
	if !errors.As(err, &busy) || busy != 1 {
		t.Errorf("the third request did not get a retry after one second: %v", err)
	}
	if err := f.s.RevokeConnectorToken(ctx, f.auth, "unissued token"); err != nil {
		t.Error("unknown revocation had to wait for the writer", err)
	}
	unlock()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal("admitted exchange failed", err)
		}
	}
	if _, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, codes[2]); err != nil {
		t.Fatal("the refusal consumed the code or held admission open", err)
	}
}

func TestConnectorRevocationRechecksTokenBeforeWriting(t *testing.T) {
	f := newConnectorFixture(t)
	issued := f.tokens(t, ConnectorScopeRead, 1)
	var other error
	ctx := withLockObserver(t.Context(), lockObserver{
		beforeLock:  func() { other = f.s.RevokeConnectorToken(t.Context(), f.auth, issued.AccessToken) },
		afterUnlock: func(time.Duration, time.Duration) {},
	})
	err := f.s.RevokeConnectorToken(ctx, f.auth, issued.AccessToken)
	if err != nil || other != nil || rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleAction WHERE action='connector_token_revoke'") != 1 {
		t.Errorf("racing revocation did not succeed with one audit action: %v, %v", err, other)
	}
}

func TestOnlyASignedInPersonDecidesARequest(t *testing.T) {
	f := newConnectorFixture(t)
	request := f.request(t, "iris.read", 1)
	tokens := f.tokens(t, "iris.read", 2)
	for _, p := range []Principal{
		{},
		{Kind: OwnerPrincipal},
		ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource),
		{Kind: ConsolePrincipal, SessionDigest: f.person.SessionDigest, CredentialDigest: make([]byte, 32)},
		{Kind: ConsolePrincipal, SessionDigest: make([]byte, 32)},
	} {
		_, err := f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, p, request)
		consoleError(t, err, "unauthorized")
		_, err = f.s.ConnectorConsentRequest(t.Context(), connectorTestResource, p, request)
		consoleError(t, err, "unauthorized")
	}
	denied, err := f.s.DenyConnectorRequest(t.Context(), connectorTestResource, f.person, request)
	if err != nil || denied != (ConnectorRedirect{RedirectURI: connectorTestRedirect, State: "state-1"}) {
		t.Fatalf("denied %+v, %v", denied, err)
	}
	if connectorRows(t, f.s, "ConnectorGrant") != 1 || connectorRows(t, f.s, "ConnectorRequestUsed") != 2 {
		t.Fatal("a denial made a grant or did not spend the request")
	}
	_, err = f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, f.person, request)
	consoleError(t, err, "not_found")
	_, err = f.s.DenyConnectorRequest(t.Context(), connectorTestResource, f.person, request)
	consoleError(t, err, "not_found")
	if rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleAction WHERE action IN ('connector_approve','connector_deny')") != 2 {
		t.Fatal("decisions were not audited")
	}
}

func TestConnectorCodeExchangeIssuesTokensOnce(t *testing.T) {
	f := newConnectorFixture(t)
	exchange := f.code(t, "iris.read", 1)
	tokens, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange)
	if err != nil || tokens.TokenType != "Bearer" || tokens.ExpiresIn != 900 || tokens.Scope != "iris.read" || tokens.RefreshToken != "" || len(tokens.AccessToken) != 43 {
		t.Fatalf("tokens %+v, %v", tokens, err)
	}
	identity, err := f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
	if err != nil || identity.Account.ID != f.account.ID || identity.Account.PasswordHash != "" || identity.Account.LoginKey != "" ||
		identity.ClientID != f.client.ID || !slices.Equal(identity.Scopes, []string{"iris.read"}) || identity.Principal.Kind != ConnectorPrincipal {
		t.Fatalf("identity %+v, %v", identity, err)
	}
	if connectorRows(t, f.s, "ConnectorRefresh") != 0 {
		t.Fatal("a refresh token was issued without offline_access")
	}
	// A second redemption revokes everything the first one issued.
	_, err = f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange)
	consoleError(t, err, "invalid_grant")
	_, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
	consoleError(t, err, "unauthorized")
	if connectorRows(t, f.s, "ConnectorGrant") != 0 || connectorRows(t, f.s, "ConnectorCode") != 0 {
		t.Fatal("code reuse did not revoke the grant")
	}
	_, err = f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange)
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
		_, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, bad)
		consoleError(t, err, tc.code)
		// The refusal revokes the grant at once, so nothing lingers and the code is unknown.
		if connectorRows(t, f.s, "ConnectorGrant") != 0 || connectorRows(t, f.s, "ConnectorCode") != 0 {
			t.Fatal("a refused exchange left its grant")
		}
		_, err = f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange)
		consoleError(t, err, "invalid_grant")
	}
	exchange := f.code(t, "iris.read", 1)
	f.clock.advance(ConnectorCodeLifetime - time.Millisecond)
	if _, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange); err != nil {
		t.Fatal("a code expired early", err)
	}
	exchange = f.code(t, "iris.read", 1)
	f.clock.advance(ConnectorCodeLifetime)
	_, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange)
	consoleError(t, err, "invalid_grant")
	// Another client cannot redeem the code, and its attempt does not spend it.
	other, secret, err := f.s.AddConnectorClient(t.Context(), "Other", []string{connectorTestRedirect}, "")
	if err != nil {
		t.Fatal(err)
	}
	exchange = f.code(t, "iris.read", 1)
	_, err = f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, ConnectorClientAuth{ID: other.ID, Secret: secret, Method: ConnectorSecretBasic}, exchange)
	consoleError(t, err, "invalid_grant")
	if _, err = f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, ConnectorExchange{Code: "unknown"})
	consoleError(t, err, "invalid_grant")
}

func TestConnectorClientAuthentication(t *testing.T) {
	f := newConnectorFixture(t)
	exchange := f.code(t, "iris.read", 1)
	for _, auth := range []ConnectorClientAuth{
		{ID: "cc_unknown", Secret: f.auth.Secret, Method: ConnectorSecretBasic},
		{ID: f.client.ID, Secret: f.auth.Secret, Method: ConnectorSecretPost},
		{ID: f.client.ID, Secret: "wrong", Method: ConnectorSecretBasic},
		{ID: f.client.ID, Secret: f.auth.Secret[:len(f.auth.Secret)-1], Method: ConnectorSecretBasic},
		{ID: f.client.ID, Secret: "", Method: ConnectorSecretBasic},
		// An unknown client is compared against a digest no secret has, and a method no
		// request can name.
		{ID: "cc_unknown", Secret: "", Method: ""},
		{ID: f.client.ID, Secret: f.auth.Secret, Method: ""},
	} {
		_, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, auth, exchange)
		consoleError(t, err, "invalid_client")
		err = f.s.RevokeConnectorToken(t.Context(), auth, exchange.Code)
		consoleError(t, err, "invalid_client")
	}
	// The refusals spent nothing: the code still redeems.
	if _, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange); err != nil {
		t.Fatal(err)
	}
	// A removed client's secret no longer authenticates.
	if err := f.s.RemoveConnectorClient(t.Context(), f.client.ID); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh("any"))
	consoleError(t, err, "invalid_client")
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
	second, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, narrowed)
	if err != nil || second.Scope != "iris.read" || second.RefreshToken == "" || second.RefreshToken == first.RefreshToken || second.AccessToken == first.AccessToken {
		t.Fatalf("rotation %+v, %v", second, err)
	}
	// The successor keeps its predecessor's expiry, and the old access token is gone.
	var successorExpiry int64
	if err = f.s.db.QueryRow("SELECT expires_ms FROM ConnectorRefresh WHERE digest=?", connectorDigest(second.RefreshToken)).Scan(&successorExpiry); err != nil || successorExpiry != issuedExpiry {
		t.Fatalf("successor expiry %d, want %d: %v", successorExpiry, issuedExpiry, err)
	}
	_, err = f.s.AuthenticateConnectorToken(t.Context(), first.AccessToken, connectorTestResource)
	consoleError(t, err, "unauthorized")
	_, err = f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(second.AccessToken, connectorTestResource), "ui_messages", Request{})
	consoleError(t, err, "insufficient_scope")
	// The grant still holds iris.send, so a later refresh can ask for it again.
	f.clock.advance(ConnectorRefreshInterval)
	third, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(second.RefreshToken))
	if err != nil || third.Scope != "iris.read iris.send offline_access" {
		t.Fatalf("full refresh %+v, %v", third, err)
	}
	// Reusing a spent refresh token revokes the grant, so the newest tokens stop too.
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(first.RefreshToken))
	consoleError(t, err, "invalid_grant")
	_, err = f.s.AuthenticateConnectorToken(t.Context(), third.AccessToken, connectorTestResource)
	consoleError(t, err, "unauthorized")
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(third.RefreshToken))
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
		{"invalid_target", func(r *ConnectorRefreshRequest) { r.Resource = connectorTestResource + "/" }},
		{"invalid_scope", func(r *ConnectorRefreshRequest) { r.Scope = "iris.read iris.send" }},
		{"invalid_scope", func(r *ConnectorRefreshRequest) { r.Scope = "offline_access" }},
		{"invalid_grant", func(r *ConnectorRefreshRequest) { r.RefreshToken = "unknown" }},
	} {
		in := f.refresh(tokens.RefreshToken)
		tc.change(&in)
		_, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, in)
		consoleError(t, err, tc.code)
	}
	// None of those refusals spent the token, and another client cannot use it.
	other, secret, err := f.s.AddConnectorClient(t.Context(), "Other", []string{connectorTestRedirect}, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, ConnectorClientAuth{ID: other.ID, Secret: secret, Method: ConnectorSecretBasic}, f.refresh(tokens.RefreshToken))
	consoleError(t, err, "invalid_grant")
	f.clock.advance(ConnectorRefreshLifetime - time.Millisecond)
	next, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken))
	if err != nil {
		t.Fatal("a refresh token expired early", err)
	}
	f.clock.advance(time.Millisecond)
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(next.RefreshToken))
	consoleError(t, err, "invalid_grant")
	// Retention clears expired credentials while preserving those subsequently issued.
	f.anotherPerson(t, 2).tokens(t, "iris.read offline_access", 2)
	if _, err := f.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if connectorRows(t, f.s, "ConnectorRefresh") != 1 {
		t.Fatalf("expired refresh tokens remain: %d", connectorRows(t, f.s, "ConnectorRefresh"))
	}
}

func TestConnectorRevocation(t *testing.T) {
	f := newConnectorFixture(t)
	byAccess := f.tokens(t, "iris.read", 1)
	byRefresh := f.anotherPerson(t, 2).tokens(t, "iris.read offline_access", 2)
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
	_, err = f.s.AuthenticateConnectorToken(t.Context(), byAccess.AccessToken, connectorTestResource)
	consoleError(t, err, "unauthorized")
	if err = f.s.RevokeConnectorToken(t.Context(), f.auth, byRefresh.RefreshToken); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.AuthenticateConnectorToken(t.Context(), byRefresh.AccessToken, connectorTestResource)
	consoleError(t, err, "unauthorized")
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(byRefresh.RefreshToken))
	consoleError(t, err, "invalid_grant")
	if connectorRows(t, f.s, "ConnectorGrant") != 0 {
		t.Fatal("revocation left a grant")
	}
	err = f.s.RevokeConnectorToken(t.Context(), ConnectorClientAuth{ID: f.client.ID, Secret: "wrong", Method: ConnectorSecretBasic}, "x")
	consoleError(t, err, "invalid_client")
}

func TestRevokingReplacedAccessTokenRevokesItsSuccessorsUntilExpiry(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := map[bool]string{false: "unexpired", true: "expired"}[expired]
		t.Run(name, func(t *testing.T) {
			f := newConnectorFixture(t)
			old := f.tokens(t, "iris.read offline_access", 1)
			f.clock.advance(time.Minute)
			next, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(old.RefreshToken))
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.s.AuthenticateConnectorToken(t.Context(), old.AccessToken, connectorTestResource)
			consoleError(t, err, "unauthorized")
			if expired {
				f.clock.advance(ConnectorAccessLifetime - time.Minute)
			}
			if _, err = f.s.AuthenticateConnectorToken(t.Context(), next.AccessToken, connectorTestResource); err != nil {
				t.Fatalf("the successor cannot authenticate: %v", err)
			}
			if err := f.s.RevokeConnectorToken(t.Context(), f.auth, old.AccessToken); err != nil {
				t.Fatal(err)
			}
			if expired {
				if _, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(next.RefreshToken)); err != nil {
					t.Fatalf("revoking an expired predecessor revoked the live grant: %v", err)
				}
			} else {
				f.revoked(t, next)
				if connectorRows(t, f.s, "ConnectorAccessHistory") != 0 {
					t.Fatal("revocation retained access history")
				}
			}
		})
	}
}

func TestConnectorPrincipalUsesTheConsoleMatrixWithinItsScopes(t *testing.T) {
	f := newConnectorFixture(t)
	read := f.tokens(t, "iris.read", 1)
	send := f.anotherAssistant(t).tokens(t, "iris.read iris.send", 2)
	reader := ConnectorPrincipalFor(read.AccessToken, connectorTestResource)
	for _, operation := range []string{"ui_overview", "ui_deliveries", "ui_threads"} {
		if _, err := f.s.CallAuthorized(t.Context(), reader, operation, Request{}); err != nil {
			t.Fatal(operation, err)
		}
	}
	if _, err := f.s.CallAuthorized(t.Context(), reader, "ui_message_search", Request{Q: "nothing"}); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"ui_messages", "ui_events", "ui_read", "ui_read_to_you", "ui_doctor_get", "ui_revoke", "ui_presence", "ui_accounts", "ui_access", "messages", "claim"} {
		_, err := f.s.CallAuthorized(t.Context(), reader, operation, Request{})
		consoleError(t, err, "insufficient_scope")
	}
	_, err := f.s.CallConsole(t.Context(), reader, "ui_overview", Request{})
	consoleError(t, err, "forbidden")
	sent, err := f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(send.AccessToken, connectorTestResource), "ui_messages", Request{RepositoryID: f.repo, Key: "connector-send", To: []string{f.agent}, Body: "from the person"})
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
	receipts, err := f.s.CallAuthorized(t.Context(), reader, "ui_receipts", Request{Key: sent["message_id"].(string), RepositoryID: f.repo})
	if err != nil {
		t.Fatal(err)
	}
	if recs, _ := receipts["recipients"].([]map[string]any); len(recs) != 1 || recs[0]["state"] != "pending" || recs[0]["at"] != nil || receipts["sender_account_id"] != f.account.ID {
		t.Fatalf("receipts %v", receipts)
	}
	// The account's own repository grants still decide what a connector can reach.
	_, err = f.s.CallAuthorized(t.Context(), reader, "ui_threads", Request{RepositoryID: "rp_unknown"})
	consoleError(t, err, "not_found")
	_, err = f.s.CallAuthorized(t.Context(), reader, "ui_thread", Request{Key: sent["thread_id"].(string), RepositoryID: "rp_unknown"})
	consoleError(t, err, "not_found")
	_, err = f.s.CallAuthorized(t.Context(), reader, "ui_receipts", Request{Key: sent["message_id"].(string), RepositoryID: "rp_unknown"})
	consoleError(t, err, "not_found")
	for _, p := range []Principal{
		{Kind: ConnectorPrincipal},
		{Kind: ConnectorPrincipal, CredentialDigest: reader.CredentialDigest, SessionDigest: f.person.SessionDigest},
		ConnectorPrincipalFor("unknown", connectorTestResource),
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
	otherTokens, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, func() ConnectorExchange {
		p := issueTestSession(t, f.s, other, 2)
		approved, err := f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, p, f.request(t, "iris.read", 3))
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
	if _, err = f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource), "ui_overview", Request{}); err != nil {
		t.Fatal(err)
	}
	// A disabled account stops even before its grants are revoked.
	if _, err = f.s.db.Exec("UPDATE ConsoleAccount SET disabled=1 WHERE id=?", f.account.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource), "ui_overview", Request{})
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
	_, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
	consoleError(t, err, "unauthorized")
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken))
	consoleError(t, err, "invalid_grant")
	if _, err = f.s.AuthenticateConnectorToken(t.Context(), otherTokens.AccessToken, connectorTestResource); err != nil {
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
	_, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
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
	request := f.request(t, "iris.read", 3)
	listed, err := f.s.ListConnectorClients(t.Context())
	if err != nil || len(listed) != 1 || listed[0].Grants != 2 {
		t.Fatalf("listed %+v, %v", listed, err)
	}
	if err = f.s.RemoveConnectorClient(t.Context(), f.client.ID); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"ConnectorClient", "ConnectorGrant", "ConnectorCode", "ConnectorRefresh"} {
		if connectorRows(t, f.s, table) != 0 {
			t.Fatalf("%s kept rows of a removed client", table)
		}
	}
	// A request signed for the client before its removal is refused.
	_, err = f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, f.person, request)
	consoleError(t, err, "invalid_client")
	_, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
	consoleError(t, err, "unauthorized")
	err = f.s.RemoveConnectorClient(t.Context(), f.client.ID)
	consoleError(t, err, "not_found")
}

// A restored copy cannot know which grants were revoked after its backup, so a marked start
// and a prepared copy forget every connector credential while the clients stay registered.
func TestARestoreRevokesEveryConnectorGrant(t *testing.T) {
	f := newConnectorFixture(t)
	tokens := f.tokens(t, "iris.read offline_access", 1)
	tokens, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken))
	if err != nil {
		t.Fatal(err)
	}
	if connectorRows(t, f.s, "ConnectorAccessHistory") != 1 {
		t.Fatal("the backup fixture must include a replaced token")
	}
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
	_, err = restored.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
	consoleError(t, err, "unauthorized")
	for _, table := range []string{"ConnectorGrant", "ConnectorRequestUsed", "ConnectorCode", "ConnectorRefresh", "ConnectorAccessHistory"} {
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
	var grants, clients, keys, history int
	if err = db.QueryRow("SELECT (SELECT COUNT(*) FROM ConnectorGrant),(SELECT COUNT(*) FROM ConnectorClient),(SELECT COUNT(*) FROM ConnectorKey),(SELECT COUNT(*) FROM ConnectorAccessHistory)").Scan(&grants, &clients, &keys, &history); err != nil || grants != 0 || clients != 1 || keys != 0 || history != 0 {
		t.Fatalf("prepared copy: %d grants, %d clients, %d keys, %d replaced tokens, %v", grants, clients, keys, history, err)
	}
}

// Every start keeps the request signing key and ends the undecided requests of the last one. A
// restore replaces the key, so nothing signed before the backup can be decided on the copy.
func TestTheRequestSigningKeyOutlivesRestartsButNotARestore(t *testing.T) {
	f := newConnectorFixture(t)
	key := func(s *Store) []byte {
		t.Helper()
		var key []byte
		if err := s.db.QueryRow("SELECT key FROM ConnectorKey WHERE id=1").Scan(&key); err != nil || len(key) != sha256.Size {
			t.Fatalf("key of %d bytes, %v", len(key), err)
		}
		return key
	}
	first := key(f.s)
	request := f.request(t, "iris.read", 1)
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	f.s.lock = nil
	reopened, err := Open(f.file, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(key(reopened), first) {
		t.Fatal("a restart replaced the key")
	}
	_, err = reopened.ConnectorConsentRequest(t.Context(), connectorTestResource, f.person, request)
	consoleError(t, err, "not_found")
	if err = reopened.Close(); err != nil {
		t.Fatal(err)
	}
	reopened.lock = nil
	if err = MarkRestored(t.Context(), f.file, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	restored, err := Open(f.file, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.Close() }()
	if slices.Equal(key(restored), first) {
		t.Fatal("a restore kept the key")
	}
	person := issueTestSession(t, restored, f.account, 2)
	_, err = restored.ApproveConnectorRequest(t.Context(), connectorTestResource, person, request)
	consoleError(t, err, "not_found")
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
		beforeAdmission := maps.Clone(f.s.connectorAccessByDigest)
		fault.count, fault.at, fault.trace = 0, i+1, nil
		err := invoke()
		fault.at = 0
		if !errors.Is(err, errStorageFault) {
			t.Fatalf("boundary %d (%s) lost storage error: %v", i+1, trace[i], err)
		}
		if databaseState(t, f.s) != before {
			t.Fatalf("boundary %d (%s) committed partial state", i+1, trace[i])
		}
		if !maps.Equal(f.s.connectorAccessByDigest, beforeAdmission) {
			t.Fatalf("boundary %d (%s) published an uncommitted admission change", i+1, trace[i])
		}
	}
	return invoke()
}

func TestConnectorAdmissionLoadFailurePreservesIssuedCredentials(t *testing.T) {
	f := newConnectorFixture(t)
	token := f.tokens(t, ConnectorScopeRead, 0).AccessToken
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	trace := &storageFault{discover: true}
	if s, err := openDatabase(f.file, f.clock, registerFaultDriver(trace)); !errors.Is(err, errStorageFault) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatal("could not trace the admission load before startup commits", err)
	}
	load := slices.IndexFunc(trace.trace, func(q string) bool {
		return strings.HasPrefix(q, "SELECT g.id,g.access_digest,g.resource,g.access_expires_ms FROM ConnectorGrant")
	})
	if load < 0 {
		t.Fatal("startup did not read persisted connector digests")
	}
	fault := &storageFault{at: load + 1}
	if s, err := openDatabase(f.file, f.clock, registerFaultDriver(fault)); !errors.Is(err, errStorageFault) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatal("startup did not surface the admission load failure", err)
	}
	reopened, err := Open(f.file, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if reopened.ConnectorTokenCandidate(token, connectorTestResource) == "" || reopened.ConnectorTokenCandidate(token, connectorTestResource+"/other") != "" {
		t.Fatal("restart did not preserve the issued bearer and its audience")
	}
	f.clock.advance(ConnectorAccessLifetime)
	if reopened.ConnectorTokenCandidate(token, connectorTestResource) != "" {
		t.Fatal("an expired access token still qualifies for lookup")
	}
}

// A storage failure at any boundary of a connector operation leaves no partial credential,
// and the retry succeeds.
func TestConnectorStorageFailuresRollBackAndRetry(t *testing.T) {
	for _, operation := range []string{"add", "add-own", "list", "list-own-clients", "remove", "remove-own", "request", "consent", "approve", "deny", "exchange", "exchange-offline", "refresh",
		"revoke", "revoke-unknown", "authenticate", "call", "list-grants", "revoke-grant", "list-own", "revoke-own", "disable", "sweep"} {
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
				current := f.current(t)
				own := f.personal(t)
				own.code(t, "iris.read", 6)
				if operation == "sweep" {
					// The redeemed codes expire, so the connector batch has rows to remove. The sweep
					// saves its clocks in an earlier transaction, which is no partial state. Saved
					// here, they do not change again.
					f.clock.advance(ConnectorCodeLifetime)
					if err := f.s.SaveClocks(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				return f, func() error {
					var err error
					switch operation {
					case "add":
						_, _, err = f.s.AddConnectorClient(t.Context(), "Added", []string{connectorTestRedirect}, "")
					case "add-own":
						_, _, err = f.s.AddOwnConnectorClient(t.Context(), f.person, current, "Added", connectorTestRedirect, ConnectorSecretBasic)
					case "list":
						_, err = f.s.ListConnectorClients(t.Context())
					case "list-own-clients":
						_, err = f.s.OwnConnectorClients(t.Context(), f.person)
					case "remove":
						err = f.s.RemoveConnectorClient(t.Context(), f.client.ID)
					case "remove-own":
						err = f.s.RemoveOwnConnectorClient(t.Context(), f.person, own.client.ID)
					case "request":
						_, err = f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, f.authorization("iris.read", 5))
					case "consent":
						_, err = f.s.ConnectorConsentRequest(t.Context(), connectorTestResource, f.person, request)
					case "approve":
						_, err = f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, f.person, request)
					case "deny":
						_, err = f.s.DenyConnectorRequest(t.Context(), connectorTestResource, f.person, request)
					case "exchange":
						_, err = f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange)
					case "exchange-offline":
						_, err = f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, offline)
					case "refresh":
						_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken))
					case "revoke":
						err = f.s.RevokeConnectorToken(t.Context(), f.auth, tokens.RefreshToken)
					case "revoke-unknown":
						err = f.s.RevokeConnectorToken(t.Context(), f.auth, "unknown")
					case "authenticate":
						_, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
					case "call":
						_, err = f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource), "ui_overview", Request{})
					case "list-grants":
						_, err = f.s.ListConnectorGrants(t.Context(), op, f.account.ID)
					case "revoke-grant":
						err = f.s.RevokeConnectorGrant(t.Context(), op, grants[0].ID)
					case "list-own":
						_, err = f.s.OwnConnectorGrants(t.Context(), f.person)
					case "revoke-own":
						err = f.s.RevokeOwnConnectorGrant(t.Context(), f.person, grants[0].ID)
					case "disable":
						_, err = f.s.ReplaceConsoleAccess(t.Context(), f.account.ID, current.EditRevision, "member", true, nil)
					case "sweep":
						_, err = f.s.Sweep(t.Context())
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
				other := f.anotherPerson(t, 2)
				exchange := other.code(t, "iris.read", 2)
				if _, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange); err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken)); err != nil {
					t.Fatal(err)
				}
				// Each person also has a newer approval of the same client, not yet redeemed.
				f.code(t, "iris.read", 3)
				other.code(t, "iris.read", 4)
				return f, func() error {
					if operation == "code" {
						_, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange)
						return err
					}
					_, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken))
					return err
				}
			})
			consoleError(t, err, "invalid_grant")
			if connectorRows(t, last.s, "ConnectorGrant") != 3 {
				t.Fatal("reuse did not revoke exactly its own grant")
			}
		})
	}
}

// tokensFor has the person p signs in as approve a new request, and redeems its code.
func (f *connectorFixture) tokensFor(t *testing.T, p Principal, scope string, n byte) ConnectorTokens {
	t.Helper()
	approved, err := f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, p, f.request(t, scope, n))
	if err != nil {
		t.Fatal(err)
	}
	verifier, _ := pkcePair(n)
	tokens, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, ConnectorExchange{Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: connectorTestResource})
	if err != nil {
		t.Fatal(err)
	}
	return tokens
}

func (f *connectorFixture) revoked(t *testing.T, tokens ConnectorTokens) {
	t.Helper()
	_, err := f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
	consoleError(t, err, "unauthorized")
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken))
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
		if _, err := f.s.AuthenticateConnectorToken(t.Context(), otherTokens.AccessToken, connectorTestResource); err != nil {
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
	if _, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange)
	consoleError(t, err, "invalid_grant")
	tokens := f.tokens(t, "iris.read offline_access", 2)
	if _, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken)); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken))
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
	if err != nil || len(grants) != 0 || count() != 0 || connectorRows(t, f.s, "ConnectorCode") != 1 {
		t.Fatalf("listing counted or pruned an expired code's grant: %+v, %v", grants, err)
	}
	// A used code replayed after it expired is unknown and revokes nothing.
	exchange := f.code(t, "iris.read", 2)
	tokens, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange)
	if err != nil {
		t.Fatal(err)
	}
	f.clock.advance(ConnectorCodeLifetime)
	_, err = f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, exchange)
	consoleError(t, err, "invalid_grant")
	if _, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource); err != nil || count() != 1 {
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
	if _, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(offline.RefreshToken)); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(ConnectorRefreshLifetime)
	if count() != 0 {
		t.Fatal("the list counted a grant with only expired tokens")
	}
	if _, err := f.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if connectorRows(t, f.s, "ConnectorRefresh") != 0 || connectorRows(t, f.s, "ConnectorCode") != 0 || connectorRows(t, f.s, "ConnectorGrant") != 0 {
		t.Fatal("retention kept expired credentials or their empty grants")
	}
}

func TestCountCopiedConnectorGrantsWithoutChangingSnapshot(t *testing.T) {
	f := newConnectorFixture(t)
	f.tokens(t, "iris.read", 1)
	f.anotherAssistant(t).tokens(t, "iris.read offline_access", 2)
	f.code(t, "iris.read", 3)
	before := databaseState(t, f.s)
	snapshotTime := f.clock.Now()
	for _, step := range []struct {
		elapsed time.Duration
		want    int
	}{
		{0, 3},
		{ConnectorCodeLifetime, 2},
		{ConnectorAccessLifetime, 1},
		{ConnectorRefreshLifetime, 0},
	} {
		count, err := CountCopiedConnectorGrants(t.Context(), f.s.readDB, snapshotTime.Add(step.elapsed))
		if err != nil || count != step.want {
			t.Errorf("after %v the untouched snapshot has %d live grants, want %d: %v", step.elapsed, count, step.want, err)
		}
	}
	if databaseState(t, f.s) != before {
		t.Fatal("reading grant exposure changed the snapshot")
	}
}

// A copy from a hub at schema 39 has no connector clock floor, and its grants are kept.
func TestCountCopiedConnectorGrantsFromSchema39(t *testing.T) {
	f := newConnectorFixture(t)
	f.tokens(t, "iris.read", 1)
	f.legacyTwin(t, "iris.read offline_access", 2)
	if _, err := f.s.db.Exec(removeConnectorOwnerSchema + removeConnectorSenderSchema + `DROP TABLE ConnectorRequestExpiry;
DROP INDEX connector_refresh_grant_spent;
DROP INDEX connector_grant_expiry;
PRAGMA user_version=39;` + removePersonDeliverySchema); err != nil {
		t.Fatal(err)
	}
	for elapsed, want := range map[time.Duration]int{0: 2, ConnectorAccessLifetime: 1, ConnectorRefreshLifetime: 0} {
		count, err := CountCopiedConnectorGrants(t.Context(), f.s.readDB, f.clock.Now().Add(elapsed))
		if err != nil || count != want {
			t.Errorf("after %v the schema 39 snapshot has %d live grants, want %d: %v", elapsed, count, want, err)
		}
	}
}

// A clock set back does not make an access token live again in the count: another grant's later
// token proves that its time has passed, and migration 040 starts the hub's clock there.
func TestCountCopiedConnectorGrantsFromSchema39OnAClockSetBack(t *testing.T) {
	f := newConnectorFixture(t)
	f.tokens(t, "iris.read", 1)
	issued := f.clock.Now()
	f.clock.advance(ConnectorAccessLifetime + time.Minute)
	f.legacyTwin(t, "iris.read", 2)
	if _, err := f.s.db.Exec(removeConnectorOwnerSchema + removeConnectorSenderSchema + `DROP TABLE ConnectorRequestExpiry;
DROP INDEX connector_refresh_grant_spent;
DROP INDEX connector_grant_expiry;
PRAGMA user_version=39;` + removePersonDeliverySchema); err != nil {
		t.Fatal(err)
	}
	if count, err := CountCopiedConnectorGrants(t.Context(), f.s.readDB, issued); err != nil || count != 1 {
		t.Fatalf("on the clock set back the snapshot has %d live grants, want only the later one: %v", count, err)
	}
}

// A hub that registered a callback no browser can open, before registration refused it, does not
// ask a person to approve it.
func TestConnectorRefusesAStoredRedirectNoBrowserCanOpen(t *testing.T) {
	f := newConnectorFixture(t)
	for _, unusable := range []string{"https://example.com:65536/cb", "https://example.com:6000/cb", "https://[127.0.0.1]:8443/cb", "https://127.1:8443/cb"} {
		if _, err := f.s.db.Exec("UPDATE ConnectorClient SET redirect_uris=json_array(?)", unusable); err != nil {
			t.Fatal(err)
		}
		consoleError(t, f.s.CheckConnectorRedirect(t.Context(), f.auth.ID, unusable), "invalid_redirect_uri")
	}
}

// A row the lists cannot read fails the whole call: it is never shown as empty or skipped.
func TestConnectorListsRefuseRowsTheyCannotRead(t *testing.T) {
	f := newConnectorFixture(t)
	f.tokens(t, "iris.read", 1)
	f.personal(t)
	operator := newSessionAccount(t, f.s, "operator", "operator")
	op := issueTestSession(t, f.s, operator, 9)
	refuse := func() {
		t.Helper()
		if clients, err := f.s.ListConnectorClients(t.Context()); err == nil || clients != nil {
			t.Fatalf("an unreadable client listed as %+v, %v", clients, err)
		}
		if clients, err := f.s.OwnConnectorClients(t.Context(), f.person); err == nil || clients != nil {
			t.Fatalf("a person's unreadable client listed as %+v, %v", clients, err)
		}
	}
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
	refuse()
	// An authorization request fails as a storage error, not as an OAuth refusal a client sees.
	_, err := f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, f.authorization("iris.read", 2))
	if err == nil || errors.As(err, new(*Error)) {
		t.Fatalf("an unreadable client gave %v", err)
	}
	corrupt("UPDATE ConnectorClient SET redirect_uris='[]',created_ms='later'")
	refuse()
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
			results[i], errs[i] = f.s.RefreshConnectorToken(context.Background(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken))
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

func TestConnectorApprovalReplacesThePersonsEarlierOnesForThatClient(t *testing.T) {
	f := newConnectorFixture(t)
	earlier := f.tokens(t, connectorSendScopes+" offline_access", 1)
	otherClient := f.anotherAssistant(t).tokens(t, "iris.read", 2)
	otherPerson := f.anotherPerson(t, 3).tokens(t, "iris.read", 3)
	works := func(tokens ConnectorTokens) bool {
		_, err := f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
		return err == nil
	}
	// Approving is not enough: the client may never come back for its code.
	older := f.code(t, "iris.read", 4)
	newer := f.code(t, "iris.read", 5)
	if !works(earlier) {
		t.Fatal("an approval the client has not redeemed ended its connection")
	}
	replaced, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, older)
	if err != nil {
		t.Fatal(err)
	}
	f.revoked(t, earlier)
	_, err = f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(earlier.AccessToken, connectorTestResource), "ui_messages", f.mail("x"))
	consoleError(t, err, "unauthorized")
	if !works(replaced) || !works(otherClient) || !works(otherPerson) {
		t.Fatal("the approval ended a connection that is not its own")
	}
	// The newer approval was still there to redeem, and replaces this one.
	latest, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, newer)
	if err != nil {
		t.Fatal(err)
	}
	if works(replaced) || !works(latest) {
		t.Fatal("the latest approval is not the one that holds")
	}
}

func TestAPersonListsAndRevokesOnlyTheirOwnConnections(t *testing.T) {
	f := newConnectorFixture(t)
	mine := f.tokens(t, "iris.read offline_access", 1)
	other := f.anotherPerson(t, 2)
	theirs := other.tokens(t, "iris.read", 2)
	grants, err := f.s.OwnConnectorGrants(t.Context(), f.person)
	if err != nil || len(grants) != 1 || grants[0].ClientName != "Claude" || !slices.Equal(grants[0].Scopes, []string{"iris.read", "offline_access"}) {
		t.Fatal(grants, err)
	}
	consoleError(t, f.s.RevokeOwnConnectorGrant(t.Context(), other.person, grants[0].ID), "not_found")
	// An assistant cannot list or end connections for the person it acts as.
	connector := ConnectorPrincipalFor(mine.AccessToken, connectorTestResource)
	_, err = f.s.OwnConnectorGrants(t.Context(), connector)
	consoleError(t, err, "unauthorized")
	consoleError(t, f.s.RevokeOwnConnectorGrant(t.Context(), connector, grants[0].ID), "unauthorized")
	f.clock.advance(time.Minute)
	if err := f.s.RevokeOwnConnectorGrant(t.Context(), f.person, grants[0].ID); err != nil {
		t.Fatal(err)
	}
	// Like every connector write, it persists the clock a restart resumes from.
	if rowCount(t, f.s, "SELECT COUNT(*) FROM ConnectorRequestExpiry WHERE floor_ms>=?", f.clock.Now().UnixMilli()) != 1 {
		t.Fatal("the revocation did not persist the connector clock")
	}
	f.revoked(t, mine)
	if _, err := f.s.AuthenticateConnectorToken(t.Context(), theirs.AccessToken, connectorTestResource); err != nil {
		t.Fatal("revoking ended another person's connection", err)
	}
	if grants, err := f.s.OwnConnectorGrants(t.Context(), f.person); err != nil || len(grants) != 0 {
		t.Fatal(grants, err)
	}
	if rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleAction WHERE action='connector_revoke' AND actor_account_id=?1 AND target_account_id=?1", f.account.ID) != 1 {
		t.Fatal("the revocation is not in the audit trail")
	}
}
