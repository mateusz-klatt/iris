package store

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The remote MCP connector acts as the console account that approved it (ADR 045). Its
// client secrets, tokens and codes are random and opaque, and only their SHA-256 digests are
// stored. A secret of 384 random bits cannot be guessed, so a slow hash would add nothing but
// work that anyone could make the hub do. An authorization request is not stored at all: the
// hub signs it, and the console sends the signed value back.
const (
	ConnectorAccessLifetime  = 15 * time.Minute
	ConnectorCodeLifetime    = 2 * time.Minute
	ConnectorRequestLifetime = 5 * time.Minute
	ConnectorRefreshLifetime = 90 * 24 * time.Hour
	// ConnectorRefreshInterval bounds the number of spent tokens a grant can retain: at most
	// 25,920 spent refresh tokens over a 90-day chain, and at most three superseded access
	// digests, because each lives 15 minutes. It is a third of the access lifetime, so a client
	// that refreshes ahead of expiry is not refused.
	ConnectorRefreshInterval = 5 * time.Minute
	// MaxConnectorRedirects bounds one client's registered redirect URIs.
	MaxConnectorRedirects = 8
	// MaxOwnConnectorClients bounds the clients one person registers for themselves (ADR 050).
	MaxOwnConnectorClients = 10
	// ConnectorResourcePath identifies the issuer and protected resource on the public origin.
	ConnectorResourcePath = "/mcp"
	// MaxConnectorOriginBytes bounds both the configured public URL and its normalized origin.
	MaxConnectorOriginBytes = 1024

	ConnectorScopeRead           = "iris.read"
	ConnectorScopeSend           = "iris.send"
	ConnectorScopePeople         = "iris.people"
	ConnectorScopeMarkRead       = "iris.mark_read"
	ConnectorScopeOperate        = "iris.operate"
	ConnectorScopeAccess         = "iris.access"
	ConnectorScopeHandoffsRead   = "iris.handoffs.read"
	ConnectorScopeHandoffsUpdate = "iris.handoffs.update"
	ConnectorScopeOffline        = "offline_access"

	ConnectorSecretBasic = "client_secret_basic"
	ConnectorSecretPost  = "client_secret_post"

	maxConnectorName = 128
	// Gemini was seen to send 1,079 characters of state, and is reported to send 1,400.
	maxConnectorState = 4096
	maxRedirectURI    = 2048
	// Matches the console's connect hash limit. A signed request is encoded without HTML
	// escaping, so JSON at most doubles the bounded resource, redirect and state, and the
	// base64 value stays under 20 KiB.
	maxConnectorRequest = 32_768
)

// connectorScopes is every scope a connector can hold, in the order a grant lists them.
var connectorScopes = []string{
	ConnectorScopeRead,
	ConnectorScopeSend,
	ConnectorScopePeople,
	ConnectorScopeMarkRead,
	ConnectorScopeOperate,
	ConnectorScopeAccess,
	ConnectorScopeHandoffsRead,
	ConnectorScopeHandoffsUpdate,
	ConnectorScopeOffline,
}

var (
	pkceChallenge = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	pkceVerifier  = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
)

// ConnectorClient is a registered confidential client. Its secret is never part of it. A client
// without an OwnerAccountID is shared: the hub's owner registered it, and every person can approve
// it. Any other client is personal: a person registered it, and only their account can use it
// (ADR 050).
type ConnectorClient struct {
	ID             string   `json:"client_id"`
	OwnerAccountID string   `json:"owner_account_id,omitempty"`
	Name           string   `json:"name"`
	AuthMethod     string   `json:"auth_method"`
	RedirectURIs   []string `json:"redirect_uris"`
	CreatedMS      int64    `json:"created_ms"`
	Grants         int      `json:"grants"`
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

// ConnectorConsent describes a pending request and its registered redirect URI.
type ConnectorConsent struct {
	ClientName  string   `json:"client_name"`
	Scopes      []string `json:"scopes"`
	ExpiresMS   int64    `json:"expires_ms"`
	RedirectURI string   `json:"redirect_uri"`
}

// ConnectorRedirect is where a decided request returns the browser. Code is empty for a denial.
type ConnectorRedirect struct {
	RedirectURI string `json:"redirect_uri"`
	Code        string `json:"code,omitempty"`
	State       string `json:"state"`
}

// ConnectorExchange is a token request with grant_type=authorization_code. An empty RedirectURI
// is absent, as OAuth 2.1 allows: the code stays bound to the redirect URI it was issued for.
// A present one must match that URI byte for byte.
type ConnectorExchange struct {
	Code, CodeVerifier, RedirectURI, Resource string
}

// ConnectorRefreshRequest is a token request with grant_type=refresh_token. An empty Scope
// asks for the grant's scopes. An empty Resource is absent: the refresh stays bound to the
// resource the grant was made for.
type ConnectorRefreshRequest struct {
	RefreshToken, Scope, Resource string
}

// ConnectorRetryAfter carries the number of seconds before retrying a refused token request.
type ConnectorRetryAfter int

func (e ConnectorRetryAfter) Error() string { return "connector quota exceeded; retry later" }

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

// connectorNow is the connector clock in milliseconds: the later of the wall clock and the last
// connector time plus the monotonic time elapsed since. It never goes back while the hub runs,
// whatever the wall clock does. Expiry checks, issue times and spent times all use it.
func (s *Store) connectorNow() int64 {
	s.connectorClockMu.Lock()
	defer s.connectorClockMu.Unlock()
	tick := s.clock.Tick()
	now := max(s.clock.Now().UnixMilli(), s.connectorClockMS+tick-s.connectorClockTick)
	s.connectorClockMS, s.connectorClockTick = now, tick
	return now
}

func (t *transaction) connectorNow() int64 { return t.s.connectorNow() }

// persistConnectorClock records the connector clock as the persisted floor that the next start
// resumes from, and returns it. Connector writes and cleanup batches call it.
func (t *transaction) persistConnectorClock() (int64, error) {
	now := t.connectorNow()
	_, err := t.execQuiet("UPDATE ConnectorRequestExpiry SET floor_ms=? WHERE id=1 AND floor_ms<?", now, now)
	return now, err
}

func connectorToken() (string, []byte) { return connectorRandom(32) }

// connectorSecret is a client secret: 384 random bits, stored only as its SHA-256 digest.
func connectorSecret() (string, []byte) { return connectorRandom(48) }

func connectorRandom(n int) (string, []byte) {
	raw := make([]byte, n)
	_, _ = rand.Read(raw) // crypto/rand.Read never returns an error
	token := base64.RawURLEncoding.EncodeToString(raw)
	return token, connectorDigest(token)
}

// newConnectorKey is the key that signs authorization requests. Go's crypto/rand makes it:
// SQLite's randomblob is not seeded from a secure source on every platform.
func newConnectorKey() []byte {
	key := make([]byte, sha256.Size)
	_, _ = rand.Read(key) // crypto/rand.Read never returns an error
	return key
}

func connectorDigest(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// connectorText is bounded UTF-8 without control characters.
func connectorText(s string, max int) bool {
	return len(s) <= max && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}

// validRedirectURI accepts an absolute HTTPS URI with a host and port a browser can parse, no
// userinfo, no fragment and no query keys reserved for OAuth responses.
// The URI is stored and compared byte for byte, so nothing here normalizes it.
func validRedirectURI(raw string) bool {
	if len(raw) > maxRedirectURI || !strings.HasPrefix(raw, "https://") || strings.Contains(raw, "#") ||
		!utf8.ValidString(raw) || strings.IndexFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || !browserAuthority(u) {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	return err == nil && !query.Has("state") && !query.Has("iss") && !query.Has("code") &&
		!query.Has("error") && !query.Has("error_description") && !query.Has("error_uri")
}

// browserBlockedPorts are the bad ports of the Fetch Standard. A browser parses a URL with one and
// then refuses to open it. https://fetch.spec.whatwg.org/#port-blocking
var browserBlockedPorts = []uint64{
	0, 1, 7, 9, 11, 13, 15, 17, 19, 20, 21, 22, 23, 25, 37, 42, 43, 53, 69, 77, 79, 87, 95, 101, 102, 103,
	104, 109, 110, 111, 113, 115, 117, 119, 123, 135, 137, 139, 143, 161, 179, 389, 427, 465, 512, 513, 514,
	515, 526, 530, 531, 532, 540, 548, 554, 556, 563, 587, 601, 636, 989, 990, 993, 995, 1719, 1720, 1723,
	2049, 3659, 4045, 4190, 5060, 5061, 6000, 6566, 6665, 6666, 6667, 6668, 6669, 6679, 6697, 10080,
}

// browserAuthority refuses a host or port that net/url accepts and browsers do not open: after
// approval such a callback could not take the answer. A host whose last label is a number is
// an IPv4 address to a browser, and only the dotted form with four decimal numbers is accepted. The
// rules for internationalized names are left to the browser, whose consent page turns Approve off
// when it cannot parse the callback.
func browserAuthority(u *url.URL) bool {
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || slices.Contains(browserBlockedPorts, n) {
			return false
		}
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		// net/url has already refused an IPv4 address in brackets.
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Zone() == ""
	}
	if host == "" || strings.ContainsAny(host, "%:<>[]") {
		return false
	}
	host = strings.TrimSuffix(host, ".")
	if numericHost.MatchString(host) {
		_, err := netip.ParseAddr(host)
		return err == nil
	}
	return true
}

// numericHost matches a host whose last label browsers read as a number, decimal or hexadecimal.
var numericHost = regexp.MustCompile(`(^|\.)([0-9]+|0[xX][0-9a-fA-F]*)$`)

// ValidateConnectorClient checks what a new client is registered with. The details of a refusal
// name the field at fault, so that a form can mark it.
func ValidateConnectorClient(name string, redirects []string, method string) error {
	refuse := func(field, message string) error {
		return &Error{Code: "bad_request", Message: message, Details: map[string]any{"field": field}}
	}
	directs := func(r rune) bool { return unicode.Is(unicode.Bidi_Control, r) }
	// The console shows the name inside a sentence about the person, so a direction control in it
	// could reorder that sentence. The console isolates the name too, for names stored before this.
	if name == "" || !connectorText(name, maxConnectorName) || strings.TrimSpace(name) != name || strings.IndexFunc(name, directs) >= 0 {
		return refuse("name", "client name must be 1-128 bytes of printable UTF-8 without direction controls or surrounding spaces")
	}
	if method != ConnectorSecretBasic && method != ConnectorSecretPost {
		return refuse("auth_method", "auth method must be client_secret_basic or client_secret_post")
	}
	if len(redirects) == 0 || len(redirects) > MaxConnectorRedirects {
		return refuse("redirect_uri", "a client needs 1-8 redirect URIs")
	}
	for i, uri := range redirects {
		if !validRedirectURI(uri) {
			return refuse("redirect_uri", "a redirect URI must be an HTTPS URI with a host and port a browser accepts and no userinfo, fragment or reserved OAuth query keys")
		}
		// Any person may choose this URI, and `iris connector client list` writes it to the terminal
		// of the hub's owner, which could obey a control character in it.
		if strings.IndexFunc(uri, func(r rune) bool { return unicode.IsControl(r) || directs(r) }) >= 0 {
			return refuse("redirect_uri", "a redirect URI must not contain control or direction characters")
		}
		if slices.Contains(redirects[:i], uri) {
			return refuse("redirect_uri", "a redirect URI is listed twice")
		}
	}
	return nil
}

// connectorScopeSet parses a space-delimited scope and returns it in canonical order. Only
// the connector scopes are known, iris.read is required, and iris.people, which adds people to
// the recipients of a send, comes only with iris.send. Handoff updates require handoff reads.
func connectorScopeSet(raw string) (string, error) {
	seen := map[string]bool{}
	for _, scope := range strings.Split(raw, " ") {
		if !slices.Contains(connectorScopes, scope) {
			return "", fail("invalid_scope", "scope may name only "+strings.Join(connectorScopes, ", "))
		}
		seen[scope] = true
	}
	if !seen[ConnectorScopeRead] {
		return "", fail("invalid_scope", "scope must include iris.read")
	}
	if seen[ConnectorScopePeople] && !seen[ConnectorScopeSend] {
		return "", fail("invalid_scope", "iris.people needs iris.send")
	}
	if seen[ConnectorScopeHandoffsUpdate] && !seen[ConnectorScopeHandoffsRead] {
		return "", fail("invalid_scope", "iris.handoffs.update needs iris.handoffs.read")
	}
	var out []string
	for _, scope := range connectorScopes {
		if seen[scope] {
			out = append(out, scope)
		}
	}
	return strings.Join(out, " "), nil
}

// EnableConnectorSend lets connectors hold and use iris.send. Call it before serving. Until then a
// token carries a grant's other scopes only.
func (s *Store) EnableConnectorSend() { s.connectorSend = true }

// EnableConnectorPeople does the same for iris.people (ADR 046). It has no effect without
// EnableConnectorSend.
func (s *Store) EnableConnectorPeople() { s.connectorPeople = true }

// EnableConnectorMarkRead lets connectors hold and use iris.mark_read (ADR 053). Call before serving.
func (s *Store) EnableConnectorMarkRead() { s.connectorMarkRead = true }

// EnableConnectorOperate lets operator connectors hold and use iris.operate (ADR 053). Call before serving.
func (s *Store) EnableConnectorOperate() { s.connectorOperate = true }

// EnableConnectorAccess lets operator connectors hold and use iris.access (ADR 053). Call before serving.
func (s *Store) EnableConnectorAccess() { s.connectorAccess = true }

// EnableConnectorHandoffs lets connectors read handoffs and, with updates, record them.
// Call before serving.
func (s *Store) EnableConnectorHandoffs(updates bool) {
	s.connectorHandoffs = true
	s.connectorHandoffUpdates = updates
}

// connectorScopesNow is what is left of a grant's scopes on a hub that may not allow them all.
func (s *Store) connectorScopesNow(scopes string) string {
	var without []string
	if !s.connectorSend {
		without = append(without, ConnectorScopeSend)
	}
	if !s.connectorPeople {
		without = append(without, ConnectorScopePeople)
	}
	if !s.connectorMarkRead {
		without = append(without, ConnectorScopeMarkRead)
	}
	if !s.connectorOperate {
		without = append(without, ConnectorScopeOperate)
	}
	if !s.connectorAccess {
		without = append(without, ConnectorScopeAccess)
	}
	if !s.connectorHandoffs {
		without = append(without, ConnectorScopeHandoffsRead)
	}
	if !s.connectorHandoffUpdates {
		without = append(without, ConnectorScopeHandoffsUpdate)
	}
	return scopesWithout(scopes, without)
}

// scopesWithout drops the named scopes and capabilities that depend on them.
func scopesWithout(scopes string, without []string) string {
	return strings.Join(slices.DeleteFunc(strings.Split(scopes, " "), func(scope string) bool {
		return slices.Contains(without, scope) ||
			(scope == ConnectorScopePeople && slices.Contains(without, ConnectorScopeSend)) ||
			(scope == ConnectorScopeHandoffsUpdate && slices.Contains(without, ConnectorScopeHandoffsRead))
	}), " ")
}

func scopeHas(scopes, scope string) bool { return slices.Contains(strings.Split(scopes, " "), scope) }

// AddConnectorClient registers a shared confidential client and returns its secret, which exists
// nowhere else: only its SHA-256 digest is stored. An empty method is client_secret_basic.
func (s *Store) AddConnectorClient(ctx context.Context, name string, redirects []string, method string) (ConnectorClient, string, error) {
	if method == "" {
		method = ConnectorSecretBasic
	}
	return s.addConnectorClient(ctx, name, redirects, method, func(*transaction) (string, error) { return "", nil })
}

// AddOwnConnectorClient registers a personal client of the signed-in person and returns its secret,
// as AddConnectorClient does. before is the account whose password the transport has just verified:
// its password or access changing since then refuses the registration.
func (s *Store) AddOwnConnectorClient(ctx context.Context, p Principal, before ConsoleAccount, name, redirectURI, method string) (ConnectorClient, string, error) {
	return s.addConnectorClient(ctx, name, []string{redirectURI}, method, func(t *transaction) (string, error) {
		account, err := t.connectorPerson(p)
		if err != nil {
			return "", err
		}
		if account.ID != before.ID {
			return "", fail("forbidden", "only the current account may register its own client")
		}
		if _, err = t.consoleSnapshot(before); err != nil {
			return "", err
		}
		var registered int
		if err = t.row("SELECT COUNT(*) FROM ConnectorClient WHERE owner_account_id=?", account.ID).Scan(&registered); err != nil {
			return "", err
		}
		if registered >= MaxOwnConnectorClients {
			return "", &Error{Code: "conflict", Message: "this account has as many clients as it may register; remove one first",
				Details: map[string]any{"limit": "connector_client_limit"}}
		}
		return account.ID, t.consoleAction(account.ID, account.ID, "connector_client_add")
	})
}

// addConnectorClient registers a client for the account that owner names in the same transaction,
// or a shared one if it names none.
func (s *Store) addConnectorClient(ctx context.Context, name string, redirects []string, method string, owner func(*transaction) (string, error)) (ConnectorClient, string, error) {
	if err := ValidateConnectorClient(name, redirects, method); err != nil {
		return ConnectorClient{}, "", err
	}
	secret, digest := connectorSecret()
	client := ConnectorClient{ID: id("cc_"), Name: name, AuthMethod: method, RedirectURIs: slices.Clone(redirects)}
	uris, _ := json.Marshal(client.RedirectURIs) // a []string of valid UTF-8 always encodes
	err := s.transact(ctx, "add_connector_client", func(t *transaction) error {
		var err error
		if client.OwnerAccountID, err = owner(t); err != nil {
			return err
		}
		client.CreatedMS = t.s.clock.Now().UnixMilli()
		_, err = t.execQuiet("INSERT INTO ConnectorClient(id,name,secret_digest,auth_method,redirect_uris,created_ms,owner_account_id) VALUES(?,?,?,?,?,?,NULLIF(?,''))",
			client.ID, client.Name, digest, client.AuthMethod, string(uris), client.CreatedMS, client.OwnerAccountID)
		return err
	})
	if err != nil {
		return ConnectorClient{}, "", err
	}
	return client, secret, nil
}

// ListConnectorClients lists every client, shared and personal, for the hub's owner.
func (s *Store) ListConnectorClients(ctx context.Context) ([]ConnectorClient, error) {
	var clients []ConnectorClient
	err := s.readTransact(ctx, func(t *transaction) (err error) {
		clients, err = t.connectorClients("TRUE")
		return err
	})
	if err != nil {
		return nil, err
	}
	return clients, nil
}

// OwnConnectorClients lists the signed-in person's personal clients.
func (s *Store) OwnConnectorClients(ctx context.Context, p Principal) ([]ConnectorClient, error) {
	var clients []ConnectorClient
	err := s.readTransact(ctx, func(t *transaction) error {
		account, err := t.connectorPerson(p)
		if err != nil {
			return err
		}
		clients, err = t.connectorClients("c.owner_account_id=?2", account.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return clients, nil
}

// connectorClients lists the clients c that where selects, each with its number of grants that
// still hold a live credential. No secret is read. A row that cannot be read fails the whole
// list. The arguments of where start at ?2.
func (t *transaction) connectorClients(where string, args ...any) ([]ConnectorClient, error) {
	rows, err := t.rows(`SELECT c.id,COALESCE(c.owner_account_id,''),c.name,c.auth_method,c.redirect_uris,c.created_ms,
 (SELECT COUNT(*) FROM ConnectorGrant g WHERE g.client_id=c.id AND `+liveConnectorGrant+`)
 FROM ConnectorClient c WHERE `+where+` ORDER BY c.created_ms,c.id`, append([]any{t.connectorNow()}, args...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	clients := []ConnectorClient{}
	for rows.Next() {
		var c ConnectorClient
		var uris string
		rows.Scan(&c.ID, &c.OwnerAccountID, &c.Name, &c.AuthMethod, &uris, &c.CreatedMS, &c.Grants)
		if err := decodeRedirects(uris, &c); err != nil {
			return nil, err
		}
		clients = append(clients, c)
	}
	if err := rows.Err(); err != nil {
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

// RemoveConnectorClient removes any client, shared or personal, for the hub's owner.
func (s *Store) RemoveConnectorClient(ctx context.Context, clientID string) error {
	return s.transact(ctx, "remove_connector_client", func(t *transaction) error { return t.removeConnectorClient(clientID) })
}

// RemoveOwnConnectorClient removes one of the signed-in person's personal clients. A shared client
// and anyone else's are unknown to them.
func (s *Store) RemoveOwnConnectorClient(ctx context.Context, p Principal, clientID string) error {
	return s.transact(ctx, "remove_own_connector_client", func(t *transaction) error {
		account, err := t.connectorPerson(p)
		if err != nil {
			return err
		}
		var known bool
		if err = t.row("SELECT 1 FROM ConnectorClient WHERE id=? AND owner_account_id=?", clientID, account.ID).Scan(&known); err != nil {
			return missing(err, "unknown connector client")
		}
		if err = t.removeConnectorClient(clientID); err != nil {
			return err
		}
		return t.consoleAction(account.ID, account.ID, "connector_client_remove")
	})
}

// removeConnectorClient removes a client with every grant it holds. A signed request of the client
// is refused from then on, because each use looks the client up again.
func (t *transaction) removeConnectorClient(clientID string) error {
	// A revocation persists the connector clock like every connector write.
	if _, err := t.persistConnectorClock(); err != nil {
		return err
	}
	if err := t.revokeConnectorGrants("client_id=?", clientID); err != nil {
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
}

// revokeConnectorGrants deletes the grants that where selects, with their codes and refresh
// tokens. The foreign key also removes their replaced access tokens. Deleting the codes and
// refresh tokens of the selected grants must not change which grants where selects.
func (t *transaction) revokeConnectorGrants(where string, args ...any) error {
	grants := "SELECT id FROM ConnectorGrant WHERE " + where
	for _, query := range []string{
		"DELETE FROM ConnectorCode WHERE grant_id IN (" + grants + ")",
		"DELETE FROM ConnectorRefresh WHERE grant_id IN (" + grants + ")",
	} {
		if _, err := t.execQuiet(query, args...); err != nil {
			return err
		}
	}
	_, err := t.deleteConnectorGrants(where, args...)
	return err
}

// deleteConnectorGrants deletes the grants where selects and reports how many it deleted.
func (t *transaction) deleteConnectorGrants(where string, args ...any) (int, error) {
	rows, err := t.rows("DELETE FROM ConnectorGrant WHERE "+where+" RETURNING id", args...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	deleted := 0
	for rows.Next() {
		var grant string
		rows.Scan(&grant)
		t.setConnectorAccess(grant, nil)
		deleted++
	}
	return deleted, rows.Err()
}

// revokeConnectorGrantAudited revokes one grant for a reason the account's audit trail keeps.
// The record names the action only, never a credential.
func (t *transaction) revokeConnectorGrantAudited(grant, account, action string) error {
	if err := t.revokeConnectorGrants("id=?", grant); err != nil {
		return err
	}
	return t.consoleAction(account, account, action)
}

// CountCopiedConnectorGrants counts grants that could act after an unmarked
// snapshot starts, without migrating or scrubbing the copy. Migration 039 removes
// every grant from an older snapshot. The snapshot's connector clock floor applies, as it
// would on the hub: from schema 40 the stored one, and in schema 39 the one migration 040
// would compute. Only a snapshot from connectorOwnerVersion on can hold a personal client.
func CountCopiedConnectorGrants(ctx context.Context, db *sql.DB, now time.Time) (int, error) {
	var version, count int
	if err := db.QueryRowContext(ctx, "PRAGMA main.user_version").Scan(&version); err != nil || version < 39 {
		return 0, err
	}
	query := countLiveConnectorGrantsFromStored
	switch {
	case version == 39:
		query = countLiveConnectorGrantsFromProven
	case version >= connectorOwnerVersion:
		query += connectorGrantClientEligible
	}
	err := db.QueryRowContext(ctx, query, now.UnixMilli()).Scan(&count)
	return count, err
}

// connectorOwnerVersion is the schema that added ConnectorClient.owner_account_id (ADR 050).
const connectorOwnerVersion = 45

const (
	// liveConnectorGrant selects grants that hold a credential still live at ?1.
	liveConnectorGrant = `(g.access_expires_ms>?1
 OR EXISTS(SELECT 1 FROM ConnectorRefresh r WHERE r.grant_id=g.id AND r.spent_ms IS NULL AND r.expires_ms>?1)
 OR EXISTS(SELECT 1 FROM ConnectorCode c WHERE c.grant_id=g.id AND c.used_ms IS NULL AND c.expires_ms>?1))`

	storedConnectorFloor = `SELECT floor_ms FROM ConnectorRequestExpiry WHERE id=1`

	// provenConnectorFloor is the floor migration 040 stores when it upgrades a schema 39 copy:
	// the latest time a retained credential proves. A test compares the two row by row.
	provenConnectorFloor = `SELECT COALESCE(MAX(proven_ms),0) FROM (
 SELECT created_ms AS proven_ms FROM ConnectorGrant
 UNION ALL SELECT access_expires_ms-900000 FROM ConnectorGrant
 UNION ALL SELECT expires_ms-900000 FROM ConnectorAccessHistory
 UNION ALL SELECT created_ms FROM ConnectorCode
 UNION ALL SELECT used_ms FROM ConnectorCode
 UNION ALL SELECT created_ms FROM ConnectorRefresh
 UNION ALL SELECT spent_ms FROM ConnectorRefresh
 UNION ALL SELECT expires_ms-300000 FROM ConnectorRequestUsed)`

	// countLiveConnectorGrants follows a floor(ms) clause and counts at the later of ?1 and that
	// floor.
	countLiveConnectorGrants = `, at(ms) AS (SELECT MAX(?1,ms) FROM floor)
 SELECT COUNT(*) FROM at JOIN ConnectorGrant g JOIN ConsoleAccount a ON a.id=g.account_id
 WHERE a.disabled=0 AND a.role IN ('operator','member') AND (g.access_expires_ms>at.ms
 OR EXISTS(SELECT 1 FROM ConnectorRefresh r WHERE r.grant_id=g.id AND r.spent_ms IS NULL AND r.expires_ms>at.ms)
 OR EXISTS(SELECT 1 FROM ConnectorCode c WHERE c.grant_id=g.id AND c.used_ms IS NULL AND c.expires_ms>at.ms))`

	countLiveConnectorGrantsFromStored = "WITH floor(ms) AS (" + storedConnectorFloor + ")" + countLiveConnectorGrants
	countLiveConnectorGrantsFromProven = "WITH floor(ms) AS (" + provenConnectorFloor + ")" + countLiveConnectorGrants

	// connectorGrantClientEligible narrows a query on grants g to those whose client may act for
	// their account.
	connectorGrantClientEligible = ` AND EXISTS(SELECT 1 FROM ConnectorClient c WHERE c.id=g.client_id AND ` + connectorClientForGrantSQL + `)`
)

const (
	connectorSweepBatch = 256
	// connectorSweepBatches caps one retention run at 64 batches per table, 16,384 rows, in as
	// many short transactions. The writer is free between them.
	connectorSweepBatches = 64
)

// connectorGrantCursor orders grants as the expiry index does: by access expiry, then rowid.
type connectorGrantCursor struct{ expiresMS, rowid int64 }

// The two cleanup scans read grants in expiry-index order after the cursor and report whether
// each has no credential left. A grant that still holds a refresh token is examined once per
// pass, not on every batch. SQLite seeks to a rowid only under an equal expiry, so the grants
// tied with the cursor (those awaiting redemption all share expiry 0) and the later ones are
// separate queries. One query over both would walk every earlier tied grant in every batch.
const (
	// connectorGrantsTied reads at most ?3 grants of expiry ?1 after rowid ?2.
	connectorGrantsTied = `SELECT g.rowid,COALESCE(g.access_expires_ms,0),g.id,
 NOT EXISTS(SELECT 1 FROM ConnectorRefresh r WHERE r.grant_id=g.id)
 AND NOT EXISTS(SELECT 1 FROM ConnectorCode c WHERE c.grant_id=g.id)
 AND NOT EXISTS(SELECT 1 FROM ConnectorAccessHistory a WHERE a.grant_id=g.id)
 FROM ConnectorGrant g WHERE COALESCE(g.access_expires_ms,0)=?1 AND g.rowid>?2
 ORDER BY g.rowid LIMIT ?3`
	// connectorGrantsLater reads at most ?3 grants that expired after ?1 and by ?2.
	connectorGrantsLater = `SELECT g.rowid,COALESCE(g.access_expires_ms,0),g.id,
 NOT EXISTS(SELECT 1 FROM ConnectorRefresh r WHERE r.grant_id=g.id)
 AND NOT EXISTS(SELECT 1 FROM ConnectorCode c WHERE c.grant_id=g.id)
 AND NOT EXISTS(SELECT 1 FROM ConnectorAccessHistory a WHERE a.grant_id=g.id)
 FROM ConnectorGrant g WHERE COALESCE(g.access_expires_ms,0)>?1 AND COALESCE(g.access_expires_ms,0)<=?2
 ORDER BY COALESCE(g.access_expires_ms,0),g.rowid LIMIT ?3`
)

func expiredConnectorBatch(table string) string {
	return "DELETE FROM " + table + " WHERE rowid IN (SELECT rowid FROM " + table + " WHERE expires_ms<=? ORDER BY expires_ms LIMIT ?)"
}

// sweepConnectors runs connector cleanup in short transactions of one indexed batch per table,
// releasing the writer between them. It goes on while a batch comes back full, which signals a
// backlog, up to connectorSweepBatches transactions in one run; the next run continues.
func (s *Store) sweepConnectors(ctx context.Context) error {
	for range s.connectorSweepBatches {
		var backlog bool
		err := s.transact(ctx, "sweep_connectors", func(t *transaction) error {
			var err error
			backlog, err = t.sweepConnectorBatch()
			return err
		})
		if err != nil || !backlog {
			return err
		}
	}
	return nil
}

// sweepConnectorBatch persists the connector clock and prunes one batch per table. It reports
// whether any batch was full. A grant with remaining credentials is left for a later batch, so
// a delete cannot cascade through an arbitrarily large history. The codes that add a person's
// computer live on the same clock and go with the rest, used or not (ADR 051).
func (t *transaction) sweepConnectorBatch() (bool, error) {
	// The floor commits with the removals, so after a restart a wall-clock rollback can make
	// neither an already decided request nor a pruned chain's expired credentials usable again.
	now, err := t.persistConnectorClock()
	if err != nil {
		return false, err
	}
	batch := t.s.connectorSweepBatch
	backlog := false
	for _, table := range []string{"ConnectorRequestUsed", "ConnectorCode", "ConnectorRefresh", "ConnectorAccessHistory", "HostEnrollment"} {
		result, err := t.execQuiet(expiredConnectorBatch(table), now, batch)
		if err != nil {
			return false, err
		}
		n, _ := result.RowsAffected() // modernc's sqlite always reports it
		backlog = backlog || n == int64(batch)
	}
	scanned, err := t.sweepConnectorGrants(now, batch)
	return backlog || scanned == batch, err
}

// sweepConnectorGrants examines up to batch grants from the cursor and deletes those left with
// no credential. It reports how many it examined; fewer than batch means the pass reached the
// end, and the next one starts again from the beginning.
func (t *transaction) sweepConnectorGrants(now int64, batch int) (int, error) {
	cursor := t.s.connectorGrantCursor
	stale := []string{}
	scanned, err := t.scanConnectorGrants(&cursor, &stale, connectorGrantsTied, cursor.expiresMS, cursor.rowid, batch)
	if err == nil && scanned < batch {
		var later int
		later, err = t.scanConnectorGrants(&cursor, &stale, connectorGrantsLater, cursor.expiresMS, now, batch-scanned)
		scanned += later
	}
	if err != nil {
		return 0, err
	}
	if scanned < batch {
		cursor = connectorGrantCursor{}
	}
	t.connectorGrantCursor = &cursor
	ids, _ := json.Marshal(stale) // a []string always encodes
	_, err = t.deleteConnectorGrants("id IN (SELECT value FROM json_each(?))", string(ids))
	return scanned, err
}

// scanConnectorGrants runs one cleanup scan. It moves the cursor to the last grant it read,
// adds each grant without a credential to stale and reports how many it read.
func (t *transaction) scanConnectorGrants(cursor *connectorGrantCursor, stale *[]string, query string, args ...any) (int, error) {
	rows, err := t.rows(query, args...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	scanned := 0
	for rows.Next() {
		var grant string
		var gone bool
		rows.Scan(&cursor.rowid, &cursor.expiresMS, &grant, &gone)
		if gone {
			*stale = append(*stale, grant)
		}
		scanned++
	}
	return scanned, rows.Err()
}

// dropRestoredCredentialsSQL forgets every connector credential. A restored database runs it:
// it cannot know which grants were revoked after its backup was made (D13). It also forgets the
// request signing key, so no request signed before the backup can be decided again, and the
// next start makes a new key (ensureConnectorKeySQL). A copied enrollment code goes too, as it may
// have been used or cancelled since (ADR 051).
const dropRestoredCredentialsSQL = `DELETE FROM ConnectorCode;
DELETE FROM ConnectorRefresh;
DELETE FROM ConnectorRequestUsed;
DELETE FROM ConnectorGrant;
DELETE FROM ConnectorKey;
DELETE FROM HostEnrollment;`

// ensureConnectorKeySQL makes the request signing key if the database has none. Each start
// runs it with newConnectorKey, so the authorization endpoint itself never writes.
const ensureConnectorKeySQL = "INSERT OR IGNORE INTO ConnectorKey(id,key) VALUES(1,?)"

// connectorClient finds a client that can be used now. A personal client is unknown while its
// owner's account may not use connectors.
func (t *transaction) connectorClient(clientID string) (ConnectorClient, error) {
	var c ConnectorClient
	var uris string
	err := t.row(`SELECT c.id,COALESCE(c.owner_account_id,''),c.name,c.auth_method,c.redirect_uris,c.created_ms
 FROM ConnectorClient c LEFT JOIN ConsoleAccount a ON a.id=c.owner_account_id WHERE c.id=? AND `+connectorClientUsableSQL, clientID).
		Scan(&c.ID, &c.OwnerAccountID, &c.Name, &c.AuthMethod, &uris, &c.CreatedMS)
	if err != nil {
		return c, absent(err, "invalid_client", "unknown connector client")
	}
	return c, decodeRedirects(uris, &c)
}

// connectorRedirect is the client, if it registered this redirect URI byte for byte.
func (t *transaction) connectorRedirect(clientID, redirectURI string) (ConnectorClient, error) {
	client, err := t.connectorClient(clientID)
	if err == nil && (!slices.Contains(client.RedirectURIs, redirectURI) || !validRedirectURI(redirectURI)) {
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

// connectorRequest is an authorization request as the hub signed it. Its JSON names are short
// because the signed value travels in a URL. Boot is the hub start that signed it. Signing
// writes nothing, so the persisted clock floor can be far behind ExpiresMS, and a restart with
// the wall clock set back could not otherwise tell that the request has expired.
type connectorRequest struct {
	ClientID    string `json:"c"`
	RedirectURI string `json:"r"`
	Challenge   string `json:"p"`
	Scopes      string `json:"s"`
	Resource    string `json:"a"`
	State       string `json:"t"`
	ExpiresMS   int64  `json:"e"`
	Nonce       []byte `json:"n"`
	Boot        []byte `json:"b"`
}

// connectorRequestMAC authenticates a request's JSON under the hub's key. The label keeps the
// key from vouching for anything else it might one day sign.
func connectorRequestMAC(key, payload []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("iris connector request v1\x00"))
	mac.Write(payload)
	return mac.Sum(nil)
}

func (t *transaction) connectorKey() ([]byte, int64, error) {
	var key []byte
	var floor int64
	err := t.row("SELECT k.key,e.floor_ms FROM ConnectorKey k JOIN ConnectorRequestExpiry e ON e.id=k.id WHERE k.id=1").Scan(&key, &floor)
	return key, floor, err
}

// RequestConnectorAuthorization checks an authorization request and returns it signed, as the
// opaque value the console's consent page carries. It writes nothing, so anyone who can reach
// the authorization endpoint cannot fill the database or crowd out a person's request.
// resource is the MCP endpoint from the hub's validated public URL, which the request must
// name byte for byte. The client and its redirect URI are checked first: a refusal of either (invalid_client,
// invalid_redirect_uri) must not redirect.
func (s *Store) RequestConnectorAuthorization(ctx context.Context, resource string, in ConnectorAuthorization) (string, error) {
	var value string
	err := s.readTransact(ctx, func(t *transaction) error {
		client, err := t.connectorRedirect(in.ClientID, in.RedirectURI)
		if err != nil {
			return err
		}
		if in.CodeChallengeMethod != "S256" || !pkceChallenge.MatchString(in.CodeChallenge) {
			return fail("invalid_request", "a PKCE S256 code challenge is required")
		}
		if !connectorText(in.State, maxConnectorState) {
			return fail("invalid_request", "state must be at most 4096 bytes of printable UTF-8")
		}
		scopes, err := connectorScopeSet(in.Scope)
		if err != nil {
			return err
		}
		if in.Resource != resource || len(resource) > MaxConnectorOriginBytes+len(ConnectorResourcePath) {
			return fail("invalid_target", "resource must name this hub's MCP endpoint exactly")
		}
		key, _, err := t.connectorKey()
		if err != nil {
			return err
		}
		nonce := make([]byte, 16)
		_, _ = rand.Read(nonce) // crypto/rand.Read never returns an error
		// Strings, an integer and bytes always encode.
		// HTML escaping would expand <, > and & sixfold and could pass maxConnectorRequest.
		var encoded bytes.Buffer
		encoder := json.NewEncoder(&encoded)
		encoder.SetEscapeHTML(false)
		_ = encoder.Encode(connectorRequest{
			ClientID: client.ID, RedirectURI: in.RedirectURI, Challenge: in.CodeChallenge, Scopes: scopes, Resource: in.Resource,
			State: in.State, ExpiresMS: t.connectorNow() + ConnectorRequestLifetime.Milliseconds(), Nonce: nonce,
			Boot: t.s.connectorBoot[:],
		})
		payload := encoded.Bytes()
		value = base64.RawURLEncoding.EncodeToString(append(payload, connectorRequestMAC(key, payload)...))
		return nil
	})
	if err != nil {
		return "", err
	}
	return value, nil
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

// connectorRequest verifies a signed request in constant time and returns it with its client.
// A value that is malformed, signed under another key or before the last restart, expired or
// already decided is unknown. So is a request of a personal client to any account but its owner's:
// that account learns nothing about the client and cannot spend the owner's request.
// The client and its redirect URI are looked up again, so removing a client or a redirect URI
// refuses its requests at once.
func (t *transaction) connectorRequest(account ConsoleAccount, value, resource string) (connectorRequest, ConnectorClient, error) {
	var r connectorRequest
	key, floor, err := t.connectorKey()
	if err != nil {
		return r, ConnectorClient{}, err
	}
	raw, decodeErr := base64.RawURLEncoding.DecodeString(value)
	body := len(raw) - sha256.Size
	if decodeErr != nil || len(value) > maxConnectorRequest || body < 0 || !hmac.Equal(raw[body:], connectorRequestMAC(key, raw[:body])) ||
		json.Unmarshal(raw[:body], &r) != nil || !bytes.Equal(r.Boot, t.s.connectorBoot[:]) || r.ExpiresMS <= max(t.connectorNow(), floor) || r.Resource != resource {
		return r, ConnectorClient{}, fail("not_found", "unknown or expired connector request")
	}
	var used bool
	if err = t.row("SELECT EXISTS(SELECT 1 FROM ConnectorRequestUsed WHERE nonce=?)", r.Nonce).Scan(&used); err != nil {
		return r, ConnectorClient{}, err
	}
	if used {
		return r, ConnectorClient{}, fail("not_found", "unknown or expired connector request")
	}
	client, err := t.connectorRedirect(r.ClientID, r.RedirectURI)
	if err == nil && client.OwnerAccountID != "" && client.OwnerAccountID != account.ID {
		return connectorRequest{}, ConnectorClient{}, fail("not_found", "unknown or expired connector request")
	}
	return r, client, err
}

// ConnectorConsentRequest shows a signed-in person what a signed request asks for.
func (s *Store) ConnectorConsentRequest(ctx context.Context, resource string, p Principal, request string) (ConnectorConsent, error) {
	var consent ConnectorConsent
	err := s.readTransact(ctx, func(t *transaction) error {
		account, err := t.connectorPerson(p)
		if err != nil {
			return err
		}
		r, client, err := t.connectorRequest(account, request, resource)
		consent = ConnectorConsent{
			ClientName:  client.Name,
			Scopes:      strings.Split(r.Scopes, " "),
			ExpiresMS:   r.ExpiresMS,
			RedirectURI: r.RedirectURI,
		}
		return err
	})
	if err != nil {
		return ConnectorConsent{}, err
	}
	return consent, nil
}

// ApproveConnectorRequest makes the signed-in person's grant for a signed request and returns
// its single-use code. The request cannot be decided again. The grant holds every scope the
// request asks for.
func (s *Store) ApproveConnectorRequest(ctx context.Context, resource string, p Principal, request string) (ConnectorRedirect, error) {
	return s.decideConnectorRequest(ctx, resource, p, request, true, nil)
}

// ApproveConnectorRequestWithout is ApproveConnectorRequest for a person who did not allow some
// scopes: the grant leaves them out, and the token response says so in its scope.
func (s *Store) ApproveConnectorRequestWithout(ctx context.Context, resource string, p Principal, request string, without []string) (ConnectorRedirect, error) {
	return s.decideConnectorRequest(ctx, resource, p, request, true, without)
}

// DenyConnectorRequest answers a signed request without a grant. It cannot be decided again.
func (s *Store) DenyConnectorRequest(ctx context.Context, resource string, p Principal, request string) (ConnectorRedirect, error) {
	return s.decideConnectorRequest(ctx, resource, p, request, false, nil)
}

func (s *Store) decideConnectorRequest(ctx context.Context, resource string, p Principal, request string, approve bool, without []string) (ConnectorRedirect, error) {
	var out ConnectorRedirect
	err := s.transact(ctx, "decide_connector_request", func(t *transaction) error {
		account, err := t.connectorPerson(p)
		if err != nil {
			return err
		}
		r, client, err := t.connectorRequest(account, request, resource)
		if err != nil {
			return err
		}
		now, err := t.persistConnectorClock()
		if err != nil {
			return err
		}
		if _, err = t.execQuiet("INSERT INTO ConnectorRequestUsed(nonce,expires_ms) VALUES(?,?)", r.Nonce, r.ExpiresMS); err != nil {
			return err
		}
		out = ConnectorRedirect{RedirectURI: r.RedirectURI, State: r.State}
		if !approve {
			return t.consoleAction(account.ID, account.ID, "connector_deny")
		}
		omit := without
		if account.Role != "operator" {
			omit = append(slices.Clone(without), ConnectorScopeOperate, ConnectorScopeAccess)
		}
		scopes := scopesWithout(r.Scopes, omit)
		grant := id("cg_")
		if _, err = t.execQuiet("INSERT INTO ConnectorGrant(id,client_id,account_id,scopes,resource,created_ms) VALUES(?,?,?,?,?,?)",
			grant, client.ID, account.ID, scopes, r.Resource, now); err != nil {
			return err
		}
		code, digest := connectorToken()
		if _, err = t.execQuiet("INSERT INTO ConnectorCode(digest,grant_id,redirect_uri,code_challenge,created_ms,expires_ms) VALUES(?,?,?,?,?,?)",
			digest, grant, r.RedirectURI, r.Challenge, now, now+ConnectorCodeLifetime.Milliseconds()); err != nil {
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

// authenticateConnectorClient compares the digest of the presented secret with the stored
// one in constant time. An unknown client is compared against a digest no secret has, so it
// costs the same lookup and comparison as a known one. The owner of a personal client is checked
// only after that comparison.
func (t *transaction) authenticateConnectorClient(auth ConnectorClientAuth) error {
	stored := make([]byte, sha256.Size)
	var method string
	var usable bool
	err := t.row(`SELECT c.secret_digest,c.auth_method,`+connectorClientUsableSQL+`
 FROM ConnectorClient c LEFT JOIN ConsoleAccount a ON a.id=c.owner_account_id WHERE c.id=?`, auth.ID).Scan(&stored, &method, &usable)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	match := subtle.ConstantTimeCompare(connectorDigest(auth.Secret), stored) == 1
	if err != nil || !match || !usable || method != auth.Method {
		return fail("invalid_client", "client authentication failed")
	}
	return nil
}

// connectorTokenCall rejects invalid client credentials and what preflight refuses in a read
// transaction, then rechecks authentication in the write transaction that runs f. preflight
// refuses only what f would refuse without writing, so an unknown credential or an early
// refresh never waits for the writer. A refusal through refuse still commits what f wrote,
// such as the revocation a reused credential causes.
func (s *Store) connectorTokenCall(ctx context.Context, auth ConnectorClientAuth, preflight func(t *transaction) error, f func(t *transaction, refuse func(error)) (ConnectorTokens, error)) (ConnectorTokens, error) {
	if err := s.readTransact(ctx, func(t *transaction) error {
		if err := t.authenticateConnectorClient(auth); err != nil {
			return err
		}
		return preflight(t)
	}); err != nil {
		return ConnectorTokens{}, err
	}
	return s.connectorWrite(ctx, auth, f)
}

func (s *Store) connectorWrite(ctx context.Context, auth ConnectorClientAuth, f func(t *transaction, refuse func(error)) (ConnectorTokens, error)) (ConnectorTokens, error) {
	// Admit one writer and one waiting request per authenticated client. The
	// second request can still detect replay of a credential spent by the first.
	s.connectorWriterMu.Lock()
	if s.connectorWriters[auth.ID] >= 2 {
		s.connectorWriterMu.Unlock()
		return ConnectorTokens{}, ConnectorRetryAfter(1)
	}
	s.connectorWriters[auth.ID]++
	s.connectorWriterMu.Unlock()
	defer func() {
		s.connectorWriterMu.Lock()
		if s.connectorWriters[auth.ID]--; s.connectorWriters[auth.ID] == 0 {
			delete(s.connectorWriters, auth.ID)
		}
		s.connectorWriterMu.Unlock()
	}()
	var out ConnectorTokens
	var refusal error
	err := s.transact(ctx, "connector_tokens", func(t *transaction) error {
		if err := t.authenticateConnectorClient(auth); err != nil {
			return err
		}
		// Every connector write records the clock it ran at, so a restart resumes from there.
		_, err := t.persistConnectorClock()
		if err != nil {
			return err
		}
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
func (s *Store) ExchangeConnectorCode(ctx context.Context, configuredResource string, auth ConnectorClientAuth, in ConnectorExchange) (ConnectorTokens, error) {
	digest := connectorDigest(in.Code)
	return s.connectorTokenCall(ctx, auth, func(t *transaction) error {
		_, err := t.connectorCode(digest, auth.ID, t.connectorNow())
		return err
	}, func(t *transaction, refuse func(error)) (ConnectorTokens, error) {
		now := t.connectorNow()
		c, err := t.connectorCode(digest, auth.ID, now)
		if err != nil {
			return ConnectorTokens{}, err
		}
		if c.used.Valid {
			refuse(fail("invalid_grant", "the authorization code was already used; its grant is revoked"))
			return ConnectorTokens{}, t.revokeConnectorGrantAudited(c.grant, c.account, "connector_code_reuse")
		}
		var refusal error
		switch {
		case in.RedirectURI != "" && in.RedirectURI != c.redirect:
			refusal = fail("invalid_grant", "the redirect URI does not match the authorization request")
		case c.resource != configuredResource || in.Resource != configuredResource:
			refusal = fail("invalid_target", "resource must name this hub's MCP endpoint exactly")
		case !pkceVerifier.MatchString(in.CodeVerifier) || !pkceMatches(in.CodeVerifier, c.challenge):
			refusal = fail("invalid_grant", "the PKCE code verifier does not match")
		}
		if refusal != nil {
			// The code is spent and the grant has nothing else, so neither may linger.
			refuse(refusal)
			return ConnectorTokens{}, t.revokeConnectorGrants("id=?", c.grant)
		}
		if _, err = t.execQuiet("UPDATE ConnectorCode SET used_ms=? WHERE digest=?", now, digest); err != nil {
			return ConnectorTokens{}, err
		}
		// The person approved this client anew, perhaps to allow it less, so this grant replaces the
		// earlier ones. That waits until here: an approval the client never redeems leaves the
		// connection it has. A newer approval is not this one's to end.
		if err = t.revokeConnectorGrants(`account_id=?1 AND client_id=?2 AND rowid<(SELECT rowid FROM ConnectorGrant WHERE id=?3)`, c.account, auth.ID, c.grant); err != nil {
			return ConnectorTokens{}, err
		}
		return t.issueConnectorTokens(c.grant, c.resource, c.scopes, c.scopes, now, now+ConnectorRefreshLifetime.Milliseconds())
	})
}

type connectorCodeRow struct {
	grant, account, redirect, challenge, scopes, resource string
	used                                                  sql.NullInt64
}

// connectorCode finds a live code of this client on an eligible account. Anything else is an
// unknown code.
func (t *transaction) connectorCode(digest []byte, clientID string, now int64) (connectorCodeRow, error) {
	var c connectorCodeRow
	err := t.row(`SELECT o.grant_id,g.account_id,o.redirect_uri,o.code_challenge,o.used_ms,g.scopes,g.resource
 FROM ConnectorCode o JOIN ConnectorGrant g ON g.id=o.grant_id`+connectorGrantPartiesSQL+`
 WHERE o.digest=? AND o.expires_ms>? AND g.client_id=? AND `+connectorGrantEligibleSQL, digest, now, clientID).Scan(&c.grant, &c.account, &c.redirect, &c.challenge, &c.used, &c.scopes, &c.resource)
	return c, absent(err, "invalid_grant", "unknown or expired authorization code")
}

func pkceMatches(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

// RefreshConnectorToken rotates a refresh token. Its successor expires when it would have, so
// a chain of refreshes never outlives the first token. Using a spent token revokes the grant,
// even when it is the same client retrying after it lost the response. An expired token is
// unknown.
func (s *Store) RefreshConnectorToken(ctx context.Context, configuredResource string, auth ConnectorClientAuth, in ConnectorRefreshRequest) (ConnectorTokens, error) {
	digest := connectorDigest(in.RefreshToken)
	return s.connectorTokenCall(ctx, auth, func(t *transaction) error {
		// A spent token passes: only the writer can revoke its grant.
		_, err := t.connectorRefresh(digest, auth.ID, configuredResource, in, t.connectorNow())
		return err
	}, func(t *transaction, refuse func(error)) (ConnectorTokens, error) {
		now := t.connectorNow()
		r, err := t.connectorRefresh(digest, auth.ID, configuredResource, in, now)
		if err != nil {
			return ConnectorTokens{}, err
		}
		if r.spent {
			refuse(fail("invalid_grant", "the refresh token was already used; its grant is revoked"))
			return ConnectorTokens{}, t.revokeConnectorGrantAudited(r.grant, r.account, "connector_refresh_reuse")
		}
		if _, err = t.execQuiet("UPDATE ConnectorRefresh SET spent_ms=? WHERE digest=?", now, digest); err != nil {
			return ConnectorTokens{}, err
		}
		if _, err = t.execQuiet(`INSERT INTO ConnectorAccessHistory(digest,grant_id,expires_ms)
 SELECT access_digest,id,access_expires_ms FROM ConnectorGrant WHERE id=? AND access_expires_ms>?`, r.grant, now); err != nil {
			return ConnectorTokens{}, err
		}
		return t.issueConnectorTokens(r.grant, r.resource, r.scopes, r.access, now, r.expires)
	})
}

type connectorRefreshRow struct {
	grant, account, scopes, resource, access string
	expires                                  int64
	spent                                    bool
}

// connectorRefresh checks a refresh request without writing. A spent token comes back with
// spent set before any other check, because its reuse must revoke the grant. Otherwise it
// refuses an unknown token, another resource, an added scope and a rotation before the interval.
func (t *transaction) connectorRefresh(digest []byte, clientID, configuredResource string, in ConnectorRefreshRequest, now int64) (connectorRefreshRow, error) {
	var r connectorRefreshRow
	var spent sql.NullInt64
	err := t.row(`SELECT r.grant_id,g.account_id,r.expires_ms,r.spent_ms,g.scopes,g.resource
 FROM ConnectorRefresh r JOIN ConnectorGrant g ON g.id=r.grant_id`+connectorGrantPartiesSQL+`
 WHERE r.digest=? AND r.expires_ms>? AND g.client_id=? AND `+connectorGrantEligibleSQL, digest, now, clientID).Scan(&r.grant, &r.account, &r.expires, &spent, &r.scopes, &r.resource)
	if err != nil {
		return r, absent(err, "invalid_grant", "unknown or expired refresh token")
	}
	if r.spent = spent.Valid; r.spent {
		return r, nil
	}
	if r.resource != configuredResource || (in.Resource != "" && in.Resource != configuredResource) {
		return r, fail("invalid_target", "resource must name this hub's MCP endpoint exactly")
	}
	r.access = r.scopes
	if in.Scope != "" {
		if r.access, err = connectorScopeSet(in.Scope); err != nil {
			return r, err
		}
		for _, scope := range strings.Split(r.access, " ") {
			if !scopeHas(r.scopes, scope) {
				return r, fail("invalid_scope", "a refresh cannot add a scope the grant does not hold")
			}
		}
	}
	var lastSpent sql.NullInt64
	if err := t.row("SELECT MAX(spent_ms) FROM ConnectorRefresh WHERE grant_id=? AND spent_ms IS NOT NULL", r.grant).Scan(&lastSpent); err != nil {
		return r, err
	}
	if wait := lastSpent.Int64 + ConnectorRefreshInterval.Milliseconds() - now; lastSpent.Valid && wait > 0 {
		return r, ConnectorRetryAfter((wait + 999) / 1000)
	}
	return r, nil
}

// issueConnectorTokens replaces the grant's access token and, when the grant holds
// offline_access, adds a refresh token that expires at refreshExpires.
func (t *transaction) issueConnectorTokens(grant, resource, scopes, access string, now, refreshExpires int64) (ConnectorTokens, error) {
	access = t.s.connectorScopesNow(access)
	token, digest := connectorToken()
	out := ConnectorTokens{AccessToken: token, TokenType: "Bearer", ExpiresIn: int64(ConnectorAccessLifetime / time.Second), Scope: access}
	expires := now + ConnectorAccessLifetime.Milliseconds()
	if _, err := t.execQuiet("UPDATE ConnectorGrant SET access_digest=?,access_scopes=?,access_expires_ms=? WHERE id=?",
		digest, access, expires, grant); err != nil {
		return ConnectorTokens{}, err
	}
	t.setConnectorAccess(grant, &connectorAccessCandidate{digest: [sha256.Size]byte(digest), resource: resource, expiresMS: expires})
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
// belongs to (RFC 7009), including access tokens replaced before their expiry.
// An unknown token or another client's token changes nothing and is not an error.
func (s *Store) RevokeConnectorToken(ctx context.Context, auth ConnectorClientAuth, token string) error {
	digest := connectorDigest(token)
	err := s.readTransact(ctx, func(t *transaction) error {
		if err := t.authenticateConnectorClient(auth); err != nil {
			return err
		}
		_, _, err := t.revocableConnectorToken(auth.ID, digest)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.connectorWrite(ctx, auth, func(t *transaction, _ func(error)) (ConnectorTokens, error) {
		grant, account, err := t.revocableConnectorToken(auth.ID, digest)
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

func (t *transaction) revocableConnectorToken(clientID string, digest []byte) (grant, account string, err error) {
	err = t.row(`SELECT id,account_id FROM ConnectorGrant WHERE client_id=?1 AND id IN (
 SELECT id FROM ConnectorGrant WHERE access_digest=?2 AND access_expires_ms>?3
 UNION ALL SELECT grant_id FROM ConnectorAccessHistory WHERE digest=?2 AND expires_ms>?3
 UNION ALL SELECT grant_id FROM ConnectorRefresh WHERE digest=?2 AND expires_ms>?3)`,
		clientID, digest, t.connectorNow()).Scan(&grant, &account)
	return grant, account, err
}

type connectorAccess struct {
	grant, client, clientName, scopes string
	account                           ConsoleAccount
}

const (
	connectorAccountEligibleSQL = "a.disabled=0 AND a.role IN ('operator','member')"
	// connectorClientUsableSQL holds for a shared client c, and for a personal one while the account
	// a of its owner may use connectors.
	connectorClientUsableSQL = "(c.owner_account_id IS NULL OR (" + connectorAccountEligibleSQL + "))"
	// connectorClientForGrantSQL holds when the client c of a grant g is shared or belongs to the
	// grant's own account. Consent never makes another grant. Every use checks it again.
	connectorClientForGrantSQL = "(c.owner_account_id IS NULL OR c.owner_account_id=g.account_id)"
	// connectorGrantPartiesSQL joins a grant g to its client c and its account a, and
	// connectorGrantEligibleSQL holds while the client may act for that account.
	connectorGrantPartiesSQL  = " JOIN ConnectorClient c ON c.id=g.client_id JOIN ConsoleAccount a ON a.id=g.account_id"
	connectorGrantEligibleSQL = connectorAccountEligibleSQL + " AND " + connectorClientForGrantSQL
)

// connectorAccess resolves an access token to its grant and account as they are now. An
// expired token, a revoked grant and a disabled account are all unauthorized.
func (t *transaction) connectorAccess(digest []byte, resource string) (connectorAccess, error) {
	var a connectorAccess
	var account string
	err := t.row(`SELECT g.id,g.client_id,c.name,g.access_scopes,g.account_id FROM ConnectorGrant g`+connectorGrantPartiesSQL+`
 WHERE g.access_digest=? AND g.access_expires_ms>? AND g.resource=? AND `+connectorGrantEligibleSQL,
		digest, t.connectorNow(), resource).Scan(&a.grant, &a.client, &a.clientName, &a.scopes, &account)
	if err != nil {
		return a, absent(err, "unauthorized", "the connector access token is not valid")
	}
	a.scopes = t.s.connectorScopesNow(a.scopes)
	a.account, err = t.consoleAccount("id", account)
	return a, err
}

// ConnectorPrincipalFor is the principal an access token presents. It proves nothing by
// itself: every authorized call resolves it again in its own transaction.
func ConnectorPrincipalFor(token, resource string) Principal {
	return Principal{Kind: ConnectorPrincipal, CredentialDigest: connectorDigest(token), ConnectorResource: resource}
}

// AuthenticateConnectorToken reports who an access token acts as on the configured resource.
func (s *Store) AuthenticateConnectorToken(ctx context.Context, token, resource string) (ConnectorIdentity, error) {
	p := ConnectorPrincipalFor(token, resource)
	var identity ConnectorIdentity
	err := s.readTransact(ctx, func(t *transaction) error {
		a, err := t.connectorAccess(p.CredentialDigest, p.ConnectorResource)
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
	case "ui_overview", "ui_deliveries", "ui_threads", "ui_thread", "ui_message_search", "ui_receipts", "ui_agents", "ui_agent", "ui_claims", "ui_votes":
		return scopeHas(scopes, ConnectorScopeRead)
	case "ui_messages":
		return scopeHas(scopes, ConnectorScopeSend)
	case "ui_mail", "ui_people":
		return scopeHas(scopes, ConnectorScopePeople)
	case "ui_read_to_you", "ui_read":
		return scopeHas(scopes, ConnectorScopeMarkRead)
	case "ui_doctor_get", "ui_revoke", "ui_presence":
		return scopeHas(scopes, ConnectorScopeOperate)
	case "ui_accounts", "ui_access":
		return scopeHas(scopes, ConnectorScopeAccess)
	}
	return false
}

func (t *transaction) authorizeConnector(p Principal, operation string, r Request) error {
	if len(p.SessionDigest) != 0 || len(p.CredentialDigest) != sha256.Size {
		return fail("unauthorized", "a connector access token is required")
	}
	a, err := t.connectorAccess(p.CredentialDigest, p.ConnectorResource)
	if err != nil {
		return err
	}
	if !connectorOperation(a.scopes, operation) {
		return fail("insufficient_scope", "the connector's scopes do not allow this")
	}
	t.connector = &a
	return t.authorizeConsoleAccount(a.account, operation, r)
}

// ListConnectorGrants is a console operator's view of one account's grants that can still act.
// A connector never inspects or revokes OAuth grants (ADR 053).
func (s *Store) ListConnectorGrants(ctx context.Context, p Principal, accountID string) ([]ConnectorGrant, error) {
	if p.Kind != ConsolePrincipal {
		return nil, fail("forbidden", "a console account session is required")
	}
	return s.connectorGrants(ctx, func(t *transaction) (string, error) {
		return accountID, t.authorize(p, "ui_accounts", Request{})
	})
}

// OwnConnectorGrants lists the signed-in person's own grants that can still act.
func (s *Store) OwnConnectorGrants(ctx context.Context, p Principal) ([]ConnectorGrant, error) {
	return s.connectorGrants(ctx, func(t *transaction) (string, error) {
		account, err := t.connectorPerson(p)
		return account.ID, err
	})
}

// connectorGrants lists the live grants of the account that whose names.
func (s *Store) connectorGrants(ctx context.Context, whose func(*transaction) (string, error)) ([]ConnectorGrant, error) {
	grants := []ConnectorGrant{}
	err := s.readTransact(ctx, func(t *transaction) error {
		accountID, err := whose(t)
		if err != nil {
			return err
		}
		rows, err := t.rows(`SELECT g.id,g.client_id,c.name,g.scopes,g.resource,g.created_ms FROM ConnectorGrant g
 JOIN ConnectorClient c ON c.id=g.client_id WHERE g.account_id=?2 AND `+liveConnectorGrant+` ORDER BY g.created_ms,g.id`, t.connectorNow(), accountID)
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

// RevokeConnectorGrant lets a console operator revoke one grant.
func (s *Store) RevokeConnectorGrant(ctx context.Context, p Principal, grantID string) error {
	if p.Kind != ConsolePrincipal {
		return fail("forbidden", "a console account session is required")
	}
	return s.transact(ctx, "revoke_connector_grant", func(t *transaction) error {
		if err := t.authorize(p, "ui_access", Request{}); err != nil {
			return err
		}
		var account string
		if err := t.row("SELECT account_id FROM ConnectorGrant WHERE id=?", grantID).Scan(&account); err != nil {
			return missing(err, "unknown connector grant")
		}
		// A revocation persists the connector clock like every connector write.
		if _, err := t.persistConnectorClock(); err != nil {
			return err
		}
		if err := t.revokeConnectorGrants("id=?", grantID); err != nil {
			return err
		}
		return t.consoleAction(t.console.ID, account, "connector_revoke")
	})
}

// RevokeOwnConnectorGrant lets the signed-in person revoke one of their own grants. Anyone else's
// is unknown to them.
func (s *Store) RevokeOwnConnectorGrant(ctx context.Context, p Principal, grantID string) error {
	return s.transact(ctx, "revoke_own_connector_grant", func(t *transaction) error {
		account, err := t.connectorPerson(p)
		if err != nil {
			return err
		}
		var known bool
		if err = t.row("SELECT 1 FROM ConnectorGrant WHERE id=? AND account_id=?", grantID, account.ID).Scan(&known); err != nil {
			return missing(err, "unknown connector grant")
		}
		if _, err = t.persistConnectorClock(); err != nil {
			return err
		}
		return t.revokeConnectorGrantAudited(grantID, account.ID, "connector_revoke")
	})
}
