package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mateusz-klatt/iris/internal/consoleauth"
)

// The remote MCP connector acts as the console account that approved it (ADR 045). Its
// tokens, codes and pending requests are random and opaque, and only their SHA-256 digests
// are stored. A client secret is stored only as an Argon2id record, and its work runs
// outside the store lock, as console passwords do.
const (
	ConnectorAccessLifetime  = 15 * time.Minute
	ConnectorCodeLifetime    = 2 * time.Minute
	ConnectorRequestLifetime = 5 * time.Minute
	ConnectorRefreshLifetime = 90 * 24 * time.Hour
	// MaxConnectorRequests bounds one client's pending requests. A request over it is refused
	// until one expires or is decided, so a flood cannot push out a person's pending consent.
	MaxConnectorRequests = 32
	// MaxConnectorRedirects bounds one client's registered redirect URIs.
	MaxConnectorRedirects = 8

	ConnectorScopeRead    = "iris.read"
	ConnectorScopeSend    = "iris.send"
	ConnectorScopeOffline = "offline_access"

	ConnectorSecretBasic = "client_secret_basic"
	ConnectorSecretPost  = "client_secret_post"

	maxConnectorName  = 128
	maxConnectorState = 512
	maxRedirectURI    = 2048
)

// connectorScopes is every scope a connector can hold, in the order a grant lists them.
var connectorScopes = []string{ConnectorScopeRead, ConnectorScopeSend, ConnectorScopeOffline}

// Client secrets use the console's Argon2id profile. Tests replace these to reach the
// capacity refusal and the removal of a client during verification.
var (
	connectorHash   = consoleauth.CreatePassword
	connectorVerify = consoleauth.VerifyPassword
)

var (
	pkceChallenge = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	pkceVerifier  = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
)

// ConnectorClient is a pre-registered confidential client. Its secret is never part of it.
type ConnectorClient struct {
	ID           string   `json:"client_id"`
	Name         string   `json:"name"`
	AuthMethod   string   `json:"auth_method"`
	RedirectURIs []string `json:"redirect_uris"`
	CreatedMS    int64    `json:"created_ms"`
	Grants       int      `json:"grants"`
}

// ConnectorClientAuth is what the transport saw: the client's ID and secret, and how the
// secret was sent, client_secret_basic or client_secret_post.
type ConnectorClientAuth struct {
	ID, Secret, Method string
}

// ConnectorAuthorization is an authorization request as the client sent it.
type ConnectorAuthorization struct {
	ClientID, RedirectURI, CodeChallenge, CodeChallengeMethod, State, Scope, Resource string
}

// ConnectorConsent is what the console shows before a person approves a request.
type ConnectorConsent struct {
	ClientName string   `json:"client_name"`
	Scopes     []string `json:"scopes"`
	ExpiresMS  int64    `json:"expires_ms"`
}

// ConnectorRedirect is where a decided request returns the browser. Code is empty for a denial.
type ConnectorRedirect struct {
	RedirectURI string `json:"redirect_uri"`
	Code        string `json:"code,omitempty"`
	State       string `json:"state"`
}

// ConnectorExchange is a token request with grant_type=authorization_code.
type ConnectorExchange struct {
	Code, CodeVerifier, RedirectURI, Resource string
}

// ConnectorRefreshRequest is a token request with grant_type=refresh_token. An empty Scope
// asks for the grant's scopes.
type ConnectorRefreshRequest struct {
	RefreshToken, Scope, Resource string
}

// ConnectorTokens is a token response. RefreshToken is empty without offline_access.
type ConnectorTokens struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope"`
}

// ConnectorIdentity is who an access token acts as at this moment. Its credential fields
// are cleared. Every call still rechecks it in its own transaction.
type ConnectorIdentity struct {
	Principal Principal      `json:"-"`
	Account   ConsoleAccount `json:"account"`
	GrantID   string         `json:"grant_id"`
	ClientID  string         `json:"client_id"`
	Scopes    []string       `json:"scopes"`
}

// ConnectorGrant is one approval, as an operator sees it.
type ConnectorGrant struct {
	ID         string   `json:"id"`
	ClientID   string   `json:"client_id"`
	ClientName string   `json:"client_name"`
	Scopes     []string `json:"scopes"`
	Resource   string   `json:"resource"`
	CreatedMS  int64    `json:"created_ms"`
}

func connectorToken() (string, []byte) {
	var raw [32]byte
	_, _ = rand.Read(raw[:]) // crypto/rand.Read never returns an error
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	return token, connectorDigest(token)
}

func connectorDigest(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// connectorText is bounded UTF-8 without control characters.
func connectorText(s string, max int) bool {
	return len(s) <= max && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}

// validRedirectURI accepts an absolute https URI with a host, no userinfo and no fragment.
// The URI is stored and compared byte for byte, so nothing here normalizes it.
func validRedirectURI(raw string) bool {
	if len(raw) > maxRedirectURI || !strings.HasPrefix(raw, "https://") || strings.Contains(raw, "#") ||
		!utf8.ValidString(raw) || strings.IndexFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.User == nil && u.Hostname() != ""
}

func validateConnectorClient(name string, redirects []string, method string) error {
	if name == "" || !connectorText(name, maxConnectorName) || strings.TrimSpace(name) != name {
		return fail("bad_request", "client name must be 1-128 bytes of printable UTF-8 without surrounding spaces")
	}
	if method != ConnectorSecretBasic && method != ConnectorSecretPost {
		return fail("bad_request", "auth method must be client_secret_basic or client_secret_post")
	}
	if len(redirects) == 0 || len(redirects) > MaxConnectorRedirects {
		return fail("bad_request", "a client needs 1-8 redirect URIs")
	}
	for i, uri := range redirects {
		if !validRedirectURI(uri) {
			return fail("bad_request", "a redirect URI must be an https URI with a host, without userinfo or a fragment")
		}
		if slices.Contains(redirects[:i], uri) {
			return fail("bad_request", "a redirect URI is listed twice")
		}
	}
	return nil
}

// connectorScopeSet parses a space-delimited scope and returns it in canonical order. Only
// the three connector scopes are known, and iris.read is required.
func connectorScopeSet(raw string) (string, error) {
	seen := map[string]bool{}
	for _, scope := range strings.Split(raw, " ") {
		if !slices.Contains(connectorScopes, scope) {
			return "", fail("invalid_scope", "scope may name only iris.read, iris.send and offline_access")
		}
		seen[scope] = true
	}
	if !seen[ConnectorScopeRead] {
		return "", fail("invalid_scope", "scope must include iris.read")
	}
	var out []string
	for _, scope := range connectorScopes {
		if seen[scope] {
			out = append(out, scope)
		}
	}
	return strings.Join(out, " "), nil
}

func scopeHas(scopes, scope string) bool { return slices.Contains(strings.Split(scopes, " "), scope) }

// AddConnectorClient registers a confidential client and returns its secret, which exists
// nowhere else: only its Argon2id record is stored. An empty method is client_secret_basic.
func (s *Store) AddConnectorClient(ctx context.Context, name string, redirects []string, method string) (ConnectorClient, string, error) {
	if method == "" {
		method = ConnectorSecretBasic
	}
	if err := validateConnectorClient(name, redirects, method); err != nil {
		return ConnectorClient{}, "", err
	}
	secret, _ := connectorToken()
	hash, err := connectorHash(secret)
	if err != nil {
		return ConnectorClient{}, "", fail("rate_limited", "password work capacity reached; try again")
	}
	client := ConnectorClient{ID: id("cc_"), Name: name, AuthMethod: method, RedirectURIs: slices.Clone(redirects), Grants: 0}
	uris, _ := json.Marshal(client.RedirectURIs) // a []string of valid UTF-8 always encodes
	err = s.transact(ctx, func(t *transaction) error {
		client.CreatedMS = t.s.clock.Now().UnixMilli()
		_, err := t.execQuiet("INSERT INTO ConnectorClient(id,name,secret_hash,auth_method,redirect_uris,created_ms) VALUES(?,?,?,?,?,?)",
			client.ID, client.Name, hash, client.AuthMethod, string(uris), client.CreatedMS)
		return err
	})
	if err != nil {
		return ConnectorClient{}, "", err
	}
	return client, secret, nil
}

// ListConnectorClients lists every client with its number of grants that still hold a live
// credential. No secret is read. A row that cannot be read fails the whole list.
func (s *Store) ListConnectorClients(ctx context.Context) ([]ConnectorClient, error) {
	clients := []ConnectorClient{}
	err := s.transact(ctx, func(t *transaction) error {
		if err := t.sweepConnectors(); err != nil {
			return err
		}
		rows, err := t.rows(`SELECT c.id,c.name,c.auth_method,c.redirect_uris,c.created_ms,
 (SELECT COUNT(*) FROM ConnectorGrant g WHERE g.client_id=c.id) FROM ConnectorClient c ORDER BY c.created_ms,c.id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var c ConnectorClient
			var uris string
			rows.Scan(&c.ID, &c.Name, &c.AuthMethod, &uris, &c.CreatedMS, &c.Grants)
			if err := decodeRedirects(uris, &c); err != nil {
				return err
			}
			clients = append(clients, c)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return clients, nil
}

// decodeRedirects reads a client's stored redirect URIs. AddConnectorClient writes them, so
// a failure means the row was changed outside Iris, and nothing may treat it as empty.
func decodeRedirects(uris string, c *ConnectorClient) error {
	if err := json.Unmarshal([]byte(uris), &c.RedirectURIs); err != nil {
		return fmt.Errorf("read connector client %s redirect URIs: %w", c.ID, err)
	}
	return nil
}

// RemoveConnectorClient removes a client with its pending requests and every grant it holds.
func (s *Store) RemoveConnectorClient(ctx context.Context, clientID string) error {
	return s.transact(ctx, func(t *transaction) error {
		if err := t.revokeConnectorGrants("client_id=?", clientID); err != nil {
			return err
		}
		if _, err := t.execQuiet("DELETE FROM ConnectorRequest WHERE client_id=?", clientID); err != nil {
			return err
		}
		result, err := t.execQuiet("DELETE FROM ConnectorClient WHERE id=?", clientID)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return fail("not_found", "unknown connector client")
		}
		return nil
	})
}

// revokeConnectorGrants deletes the grants that where selects, with their codes and refresh
// tokens. A revoked credential is then unknown. Deleting the codes and refresh tokens of the
// selected grants must not change which grants where selects.
func (t *transaction) revokeConnectorGrants(where string, args ...any) error {
	grants := "SELECT id FROM ConnectorGrant WHERE " + where
	for _, query := range []string{
		"DELETE FROM ConnectorCode WHERE grant_id IN (" + grants + ")",
		"DELETE FROM ConnectorRefresh WHERE grant_id IN (" + grants + ")",
		"DELETE FROM ConnectorGrant WHERE " + where,
	} {
		if _, err := t.execQuiet(query, args...); err != nil {
			return err
		}
	}
	return nil
}

// revokeConnectorGrantAudited revokes one grant for a reason the account's audit trail keeps.
// The record names the action only, never a credential.
func (t *transaction) revokeConnectorGrantAudited(grant, account, action string) error {
	if err := t.revokeConnectorGrants("id=?", grant); err != nil {
		return err
	}
	return t.consoleAction(account, account, action)
}

// staleConnectorGrant selects a grant that holds no live credential: no unexpired access token,
// no unspent unexpired refresh token and no unused unexpired code. Nothing can use such a grant
// again. Its spent credentials are deleted with it, so they are never live and the selection
// does not change while the grant is revoked. Each ? is the current time.
const staleConnectorGrant = `COALESCE(access_expires_ms,0)<=?
 AND NOT EXISTS(SELECT 1 FROM ConnectorRefresh r WHERE r.grant_id=ConnectorGrant.id AND r.spent_ms IS NULL AND r.expires_ms>?)
 AND NOT EXISTS(SELECT 1 FROM ConnectorCode c WHERE c.grant_id=ConnectorGrant.id AND c.used_ms IS NULL AND c.expires_ms>?)`

// sweepConnectors deletes grants that hold no live credential, and expired requests, codes and
// refresh tokens, so counts of grants show only those that can still act. Each connector
// operation that writes runs it first.
func (t *transaction) sweepConnectors() error {
	now := t.s.clock.Now().UnixMilli()
	if err := t.revokeConnectorGrants(staleConnectorGrant, now, now, now); err != nil {
		return err
	}
	for _, table := range []string{"ConnectorRequest", "ConnectorCode", "ConnectorRefresh"} {
		if _, err := t.execQuiet("DELETE FROM "+table+" WHERE expires_ms<=?", now); err != nil {
			return err
		}
	}
	return nil
}

// revokeAllConnectorGrantsSQL forgets every connector credential. A restored database runs it:
// it cannot know which grants were revoked after its backup was made (D13).
const revokeAllConnectorGrantsSQL = `DELETE FROM ConnectorCode;
DELETE FROM ConnectorRefresh;
DELETE FROM ConnectorRequest;
DELETE FROM ConnectorGrant;`

func (t *transaction) connectorClient(clientID string) (ConnectorClient, error) {
	var c ConnectorClient
	var uris string
	err := t.row("SELECT id,name,auth_method,redirect_uris,created_ms FROM ConnectorClient WHERE id=?", clientID).Scan(&c.ID, &c.Name, &c.AuthMethod, &uris, &c.CreatedMS)
	if err != nil {
		return c, absent(err, "invalid_client", "unknown connector client")
	}
	return c, decodeRedirects(uris, &c)
}

// connectorRedirect is the client, if it registered this redirect URI byte for byte.
func (t *transaction) connectorRedirect(clientID, redirectURI string) (ConnectorClient, error) {
	client, err := t.connectorClient(clientID)
	if err == nil && !slices.Contains(client.RedirectURIs, redirectURI) {
		err = fail("invalid_redirect_uri", "the redirect URI is not registered for this client")
	}
	return client, err
}

// CheckConnectorRedirect reports whether a client exists and registered this redirect URI.
// Until both hold, the authorization endpoint must not send an error to the redirect URI.
func (s *Store) CheckConnectorRedirect(ctx context.Context, clientID, redirectURI string) error {
	return s.readTransact(ctx, func(t *transaction) error {
		_, err := t.connectorRedirect(clientID, redirectURI)
		return err
	})
}

// RequestConnectorAuthorization stores a valid authorization request as pending and returns
// the opaque value the console's consent page carries. resource is the hub's own resource,
// which the request must name byte for byte. The client and its redirect URI are checked
// first: a refusal of either (invalid_client, invalid_redirect_uri) must not redirect.
func (s *Store) RequestConnectorAuthorization(ctx context.Context, resource string, in ConnectorAuthorization) (string, error) {
	var token string
	err := s.transact(ctx, func(t *transaction) error {
		client, err := t.connectorRedirect(in.ClientID, in.RedirectURI)
		if err != nil {
			return err
		}
		if in.CodeChallengeMethod != "S256" || !pkceChallenge.MatchString(in.CodeChallenge) {
			return fail("invalid_request", "a PKCE S256 code challenge is required")
		}
		if !connectorText(in.State, maxConnectorState) {
			return fail("invalid_request", "state must be at most 512 bytes of printable UTF-8")
		}
		scopes, err := connectorScopeSet(in.Scope)
		if err != nil {
			return err
		}
		if in.Resource != resource {
			return fail("invalid_target", "resource must name this hub's MCP endpoint exactly")
		}
		if err = t.sweepConnectors(); err != nil {
			return err
		}
		// A full client refuses new requests rather than dropping a pending one: whoever can
		// reach the authorize endpoint could otherwise push out a person's pending consent.
		var pending int
		if err = t.row("SELECT COUNT(*) FROM ConnectorRequest WHERE client_id=?", client.ID).Scan(&pending); err != nil {
			return err
		}
		if pending >= MaxConnectorRequests {
			return fail("temporarily_unavailable", "too many authorization requests are pending for this client; try again in a few minutes")
		}
		now := t.s.clock.Now().UnixMilli()
		var digest []byte
		token, digest = connectorToken()
		_, err = t.execQuiet(`INSERT INTO ConnectorRequest(digest,client_id,redirect_uri,code_challenge,state,scopes,resource,created_ms,expires_ms)
 VALUES(?,?,?,?,?,?,?,?,?)`, digest, client.ID, in.RedirectURI, in.CodeChallenge, in.State, scopes, in.Resource, now, now+ConnectorRequestLifetime.Milliseconds())
		return err
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// connectorPerson is the console account a browser session names. Only a person approves a
// connector: a bearer, including another connector, cannot.
func (t *transaction) connectorPerson(p Principal) (ConsoleAccount, error) {
	if p.Kind != ConsolePrincipal || len(p.CredentialDigest) != 0 {
		return ConsoleAccount{}, fail("unauthorized", "a console account session is required")
	}
	session, err := t.consoleSession(p.SessionDigest)
	return session.Account, err
}

type pendingConnectorRequest struct {
	clientID, clientName, redirectURI, challenge, state, scopes, resource string
	expiresMS                                                             int64
}

func (t *transaction) pendingConnectorRequest(request string) (pendingConnectorRequest, error) {
	var r pendingConnectorRequest
	err := t.row(`SELECT r.client_id,c.name,r.redirect_uri,r.code_challenge,r.state,r.scopes,r.resource,r.expires_ms
 FROM ConnectorRequest r JOIN ConnectorClient c ON c.id=r.client_id WHERE r.digest=? AND r.expires_ms>?`,
		connectorDigest(request), t.s.clock.Now().UnixMilli()).Scan(&r.clientID, &r.clientName, &r.redirectURI, &r.challenge, &r.state, &r.scopes, &r.resource, &r.expiresMS)
	return r, absent(err, "not_found", "unknown or expired connector request")
}

// ConnectorConsentRequest shows a signed-in person what a pending request asks for.
func (s *Store) ConnectorConsentRequest(ctx context.Context, p Principal, request string) (ConnectorConsent, error) {
	var consent ConnectorConsent
	err := s.readTransact(ctx, func(t *transaction) error {
		if _, err := t.connectorPerson(p); err != nil {
			return err
		}
		r, err := t.pendingConnectorRequest(request)
		consent = ConnectorConsent{ClientName: r.clientName, Scopes: strings.Split(r.scopes, " "), ExpiresMS: r.expiresMS}
		return err
	})
	if err != nil {
		return ConnectorConsent{}, err
	}
	return consent, nil
}

// ApproveConnectorRequest makes the signed-in person's grant for a pending request and returns
// its single-use code. The request is consumed.
func (s *Store) ApproveConnectorRequest(ctx context.Context, p Principal, request string) (ConnectorRedirect, error) {
	return s.decideConnectorRequest(ctx, p, request, true)
}

// DenyConnectorRequest consumes a pending request without a grant.
func (s *Store) DenyConnectorRequest(ctx context.Context, p Principal, request string) (ConnectorRedirect, error) {
	return s.decideConnectorRequest(ctx, p, request, false)
}

func (s *Store) decideConnectorRequest(ctx context.Context, p Principal, request string, approve bool) (ConnectorRedirect, error) {
	var out ConnectorRedirect
	err := s.transact(ctx, func(t *transaction) error {
		account, err := t.connectorPerson(p)
		if err != nil {
			return err
		}
		if err = t.sweepConnectors(); err != nil {
			return err
		}
		r, err := t.pendingConnectorRequest(request)
		if err != nil {
			return err
		}
		if _, err = t.execQuiet("DELETE FROM ConnectorRequest WHERE digest=?", connectorDigest(request)); err != nil {
			return err
		}
		out = ConnectorRedirect{RedirectURI: r.redirectURI, State: r.state}
		if !approve {
			return t.consoleAction(account.ID, account.ID, "connector_deny")
		}
		now := t.s.clock.Now().UnixMilli()
		grant := id("cg_")
		if _, err = t.execQuiet("INSERT INTO ConnectorGrant(id,client_id,account_id,scopes,resource,created_ms) VALUES(?,?,?,?,?,?)",
			grant, r.clientID, account.ID, r.scopes, r.resource, now); err != nil {
			return err
		}
		code, digest := connectorToken()
		if _, err = t.execQuiet("INSERT INTO ConnectorCode(digest,grant_id,redirect_uri,code_challenge,created_ms,expires_ms) VALUES(?,?,?,?,?,?)",
			digest, grant, r.redirectURI, r.challenge, now, now+ConnectorCodeLifetime.Milliseconds()); err != nil {
			return err
		}
		out.Code = code
		return t.consoleAction(account.ID, account.ID, "connector_approve")
	})
	if err != nil {
		return ConnectorRedirect{}, err
	}
	return out, nil
}

// authenticateConnectorClient verifies a client's secret outside the store lock and returns
// the record it matched, which the token transaction rechecks.
func (s *Store) authenticateConnectorClient(ctx context.Context, auth ConnectorClientAuth) (string, error) {
	var hash, method string
	err := s.readTransact(ctx, func(t *transaction) error {
		err := t.row("SELECT secret_hash,auth_method FROM ConnectorClient WHERE id=?", auth.ID).Scan(&hash, &method)
		return absent(err, "invalid_client", "client authentication failed")
	})
	if err != nil {
		return "", err
	}
	if method != auth.Method {
		return "", fail("invalid_client", "client authentication failed")
	}
	ok, err := connectorVerify(auth.Secret, hash)
	if errors.Is(err, consoleauth.ErrBusy) {
		return "", fail("rate_limited", "password work capacity reached; try again")
	}
	if err != nil || !ok {
		return "", fail("invalid_client", "client authentication failed")
	}
	return hash, nil
}

// connectorClientCurrent refuses a client removed or replaced while its secret was verified.
func (t *transaction) connectorClientCurrent(clientID, hash string) error {
	var current bool
	if err := t.row("SELECT EXISTS(SELECT 1 FROM ConnectorClient WHERE id=? AND secret_hash=?)", clientID, hash).Scan(&current); err != nil {
		return err
	}
	if !current {
		return fail("invalid_client", "client authentication failed")
	}
	return nil
}

// connectorTokenCall authenticates the client, then runs f in a transaction. A refusal f
// returns through refuse still commits what f wrote, such as the revocation a reused
// credential causes.
func (s *Store) connectorTokenCall(ctx context.Context, auth ConnectorClientAuth, f func(t *transaction, refuse func(error)) (ConnectorTokens, error)) (ConnectorTokens, error) {
	hash, err := s.authenticateConnectorClient(ctx, auth)
	if err != nil {
		return ConnectorTokens{}, err
	}
	var out ConnectorTokens
	var refusal error
	err = s.transact(ctx, func(t *transaction) error {
		if err := t.connectorClientCurrent(auth.ID, hash); err != nil {
			return err
		}
		if err := t.sweepConnectors(); err != nil {
			return err
		}
		var err error
		out, err = f(t, func(e error) { refusal = e })
		return err
	})
	if err == nil {
		err = refusal
	}
	if err != nil {
		return ConnectorTokens{}, err
	}
	return out, nil
}

// ExchangeConnectorCode redeems a code once. A refused redemption revokes the grant, which then
// has no other credential; a second redemption of a used code revokes the grant it issued. An
// expired code is unknown, used or not, so its replay revokes nothing. RFC 6749 makes that
// revocation a SHOULD, and the code lives two minutes.
func (s *Store) ExchangeConnectorCode(ctx context.Context, auth ConnectorClientAuth, in ConnectorExchange) (ConnectorTokens, error) {
	return s.connectorTokenCall(ctx, auth, func(t *transaction, refuse func(error)) (ConnectorTokens, error) {
		digest := connectorDigest(in.Code)
		now := t.s.clock.Now().UnixMilli()
		var grant, account, redirect, challenge, client, scopes, resource string
		var used sql.NullInt64
		err := t.row(`SELECT c.grant_id,g.account_id,c.redirect_uri,c.code_challenge,c.used_ms,g.client_id,g.scopes,g.resource
 FROM ConnectorCode c JOIN ConnectorGrant g ON g.id=c.grant_id WHERE c.digest=? AND c.expires_ms>?`, digest, now).Scan(&grant, &account, &redirect, &challenge, &used, &client, &scopes, &resource)
		if err != nil {
			return ConnectorTokens{}, absent(err, "invalid_grant", "unknown or expired authorization code")
		}
		if client != auth.ID {
			return ConnectorTokens{}, fail("invalid_grant", "the authorization code was issued to another client")
		}
		if used.Valid {
			refuse(fail("invalid_grant", "the authorization code was already used; its grant is revoked"))
			return ConnectorTokens{}, t.revokeConnectorGrantAudited(grant, account, "connector_code_reuse")
		}
		var refusal error
		switch {
		case in.RedirectURI != redirect:
			refusal = fail("invalid_grant", "the redirect URI does not match the authorization request")
		case in.Resource != resource:
			refusal = fail("invalid_target", "resource must name this hub's MCP endpoint exactly")
		case !pkceVerifier.MatchString(in.CodeVerifier) || !pkceMatches(in.CodeVerifier, challenge):
			refusal = fail("invalid_grant", "the PKCE code verifier does not match")
		}
		if refusal != nil {
			// The code is spent and the grant has nothing else, so neither may linger.
			refuse(refusal)
			return ConnectorTokens{}, t.revokeConnectorGrants("id=?", grant)
		}
		if _, err = t.execQuiet("UPDATE ConnectorCode SET used_ms=? WHERE digest=?", now, digest); err != nil {
			return ConnectorTokens{}, err
		}
		return t.issueConnectorTokens(grant, scopes, scopes, now, now+ConnectorRefreshLifetime.Milliseconds())
	})
}

func pkceMatches(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

// RefreshConnectorToken rotates a refresh token. Its successor expires when it would have, so
// a chain of refreshes never outlives the first token. Using a spent token revokes the grant,
// even when it is the same client retrying after it lost the response. An expired token is
// unknown.
func (s *Store) RefreshConnectorToken(ctx context.Context, auth ConnectorClientAuth, in ConnectorRefreshRequest) (ConnectorTokens, error) {
	return s.connectorTokenCall(ctx, auth, func(t *transaction, refuse func(error)) (ConnectorTokens, error) {
		digest := connectorDigest(in.RefreshToken)
		now := t.s.clock.Now().UnixMilli()
		var grant, account, client, scopes, resource string
		var expires int64
		var spent sql.NullInt64
		err := t.row(`SELECT r.grant_id,g.account_id,r.expires_ms,r.spent_ms,g.client_id,g.scopes,g.resource
 FROM ConnectorRefresh r JOIN ConnectorGrant g ON g.id=r.grant_id WHERE r.digest=? AND r.expires_ms>?`, digest, now).Scan(&grant, &account, &expires, &spent, &client, &scopes, &resource)
		if err != nil {
			return ConnectorTokens{}, absent(err, "invalid_grant", "unknown or expired refresh token")
		}
		if client != auth.ID {
			return ConnectorTokens{}, fail("invalid_grant", "the refresh token was issued to another client")
		}
		if spent.Valid {
			refuse(fail("invalid_grant", "the refresh token was already used; its grant is revoked"))
			return ConnectorTokens{}, t.revokeConnectorGrantAudited(grant, account, "connector_refresh_reuse")
		}
		if in.Resource != resource {
			return ConnectorTokens{}, fail("invalid_target", "resource must name this hub's MCP endpoint exactly")
		}
		access := scopes
		if in.Scope != "" {
			if access, err = connectorScopeSet(in.Scope); err != nil {
				return ConnectorTokens{}, err
			}
			for _, scope := range strings.Split(access, " ") {
				if !scopeHas(scopes, scope) {
					return ConnectorTokens{}, fail("invalid_scope", "a refresh cannot add a scope the grant does not hold")
				}
			}
		}
		if _, err = t.execQuiet("UPDATE ConnectorRefresh SET spent_ms=? WHERE digest=?", now, digest); err != nil {
			return ConnectorTokens{}, err
		}
		return t.issueConnectorTokens(grant, scopes, access, now, expires)
	})
}

// issueConnectorTokens replaces the grant's access token and, when the grant holds
// offline_access, adds a refresh token that expires at refreshExpires.
func (t *transaction) issueConnectorTokens(grant, scopes, access string, now, refreshExpires int64) (ConnectorTokens, error) {
	token, digest := connectorToken()
	out := ConnectorTokens{AccessToken: token, TokenType: "Bearer", ExpiresIn: int64(ConnectorAccessLifetime / time.Second), Scope: access}
	if _, err := t.execQuiet("UPDATE ConnectorGrant SET access_digest=?,access_scopes=?,access_expires_ms=? WHERE id=?",
		digest, access, now+ConnectorAccessLifetime.Milliseconds(), grant); err != nil {
		return ConnectorTokens{}, err
	}
	if !scopeHas(scopes, ConnectorScopeOffline) {
		return out, nil
	}
	refresh, refreshDigest := connectorToken()
	if _, err := t.execQuiet("INSERT INTO ConnectorRefresh(digest,grant_id,created_ms,expires_ms) VALUES(?,?,?,?)", refreshDigest, grant, now, refreshExpires); err != nil {
		return ConnectorTokens{}, err
	}
	out.RefreshToken = refresh
	return out, nil
}

// RevokeConnectorToken revokes the grant that an access or refresh token of this client
// belongs to (RFC 7009). A token that is unknown, or another client's, changes nothing and
// is not an error.
func (s *Store) RevokeConnectorToken(ctx context.Context, auth ConnectorClientAuth, token string) error {
	_, err := s.connectorTokenCall(ctx, auth, func(t *transaction, _ func(error)) (ConnectorTokens, error) {
		digest := connectorDigest(token)
		var grant, account string
		err := t.row(`SELECT id,account_id FROM ConnectorGrant WHERE client_id=? AND (access_digest=?
 OR id IN (SELECT grant_id FROM ConnectorRefresh WHERE digest=?))`, auth.ID, digest, digest).Scan(&grant, &account)
		if errors.Is(err, sql.ErrNoRows) {
			return ConnectorTokens{}, nil
		}
		if err != nil {
			return ConnectorTokens{}, err
		}
		return ConnectorTokens{}, t.revokeConnectorGrantAudited(grant, account, "connector_token_revoke")
	})
	return err
}

type connectorAccess struct {
	grant, client, scopes string
	account               ConsoleAccount
}

// connectorAccess resolves an access token to its grant and account as they are now. An
// expired token, a revoked grant and a disabled account are all unauthorized.
func (t *transaction) connectorAccess(digest []byte) (connectorAccess, error) {
	var a connectorAccess
	var account string
	err := t.row(`SELECT g.id,g.client_id,g.access_scopes,g.account_id FROM ConnectorGrant g JOIN ConsoleAccount a ON a.id=g.account_id
 WHERE g.access_digest=? AND g.access_expires_ms>? AND a.disabled=0 AND a.role IN ('operator','member')`,
		digest, t.s.clock.Now().UnixMilli()).Scan(&a.grant, &a.client, &a.scopes, &account)
	if err != nil {
		return a, absent(err, "unauthorized", "the connector access token is not valid")
	}
	a.account, err = t.consoleAccount("id", account)
	return a, err
}

// ConnectorPrincipalFor is the principal an access token presents. It proves nothing by
// itself: every authorized call resolves it again in its own transaction.
func ConnectorPrincipalFor(token string) Principal {
	return Principal{Kind: ConnectorPrincipal, CredentialDigest: connectorDigest(token)}
}

// AuthenticateConnectorToken reports who an access token acts as now.
func (s *Store) AuthenticateConnectorToken(ctx context.Context, token string) (ConnectorIdentity, error) {
	p := ConnectorPrincipalFor(token)
	var identity ConnectorIdentity
	err := s.readTransact(ctx, func(t *transaction) error {
		a, err := t.connectorAccess(p.CredentialDigest)
		a.account.PasswordHash, a.account.LoginKey = "", ""
		identity = ConnectorIdentity{Principal: p, Account: a.account, GrantID: a.grant, ClientID: a.client, Scopes: strings.Split(a.scopes, " ")}
		return err
	})
	if err != nil {
		return ConnectorIdentity{}, err
	}
	return identity, nil
}

// connectorOperation is the console operation matrix a connector's scopes allow.
func connectorOperation(scopes, operation string) bool {
	switch operation {
	case "ui_overview", "ui_threads", "ui_thread", "ui_message_search":
		return scopeHas(scopes, ConnectorScopeRead)
	case "ui_messages":
		return scopeHas(scopes, ConnectorScopeSend)
	}
	return false
}

func (t *transaction) authorizeConnector(p Principal, operation string, r Request) error {
	if len(p.SessionDigest) != 0 || len(p.CredentialDigest) != sha256.Size {
		return fail("unauthorized", "a connector access token is required")
	}
	a, err := t.connectorAccess(p.CredentialDigest)
	if err != nil {
		return err
	}
	if !connectorOperation(a.scopes, operation) {
		return fail("insufficient_scope", "the connector's scopes do not allow this")
	}
	return t.authorizeConsoleAccount(a.account, operation, r)
}

// ListConnectorGrants is an operator's view of one account's grants that can still act.
func (s *Store) ListConnectorGrants(ctx context.Context, p Principal, accountID string) ([]ConnectorGrant, error) {
	grants := []ConnectorGrant{}
	err := s.transact(ctx, func(t *transaction) error {
		if err := t.authorize(p, "ui_accounts", Request{}); err != nil {
			return err
		}
		if err := t.sweepConnectors(); err != nil {
			return err
		}
		rows, err := t.rows(`SELECT g.id,g.client_id,c.name,g.scopes,g.resource,g.created_ms FROM ConnectorGrant g
 JOIN ConnectorClient c ON c.id=g.client_id WHERE g.account_id=? ORDER BY g.created_ms,g.id`, accountID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var g ConnectorGrant
			var scopes string
			rows.Scan(&g.ID, &g.ClientID, &g.ClientName, &scopes, &g.Resource, &g.CreatedMS)
			g.Scopes = strings.Split(scopes, " ")
			grants = append(grants, g)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return grants, nil
}

// RevokeConnectorGrant lets an operator revoke one grant.
func (s *Store) RevokeConnectorGrant(ctx context.Context, p Principal, grantID string) error {
	return s.transact(ctx, func(t *transaction) error {
		if err := t.authorize(p, "ui_access", Request{}); err != nil {
			return err
		}
		var account string
		if err := t.row("SELECT account_id FROM ConnectorGrant WHERE id=?", grantID).Scan(&account); err != nil {
			return missing(err, "unknown connector grant")
		}
		if err := t.revokeConnectorGrants("id=?", grantID); err != nil {
			return err
		}
		return t.consoleAction(t.console.ID, account, "connector_revoke")
	})
}
