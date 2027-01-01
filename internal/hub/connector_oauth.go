package hub

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/mateusz-klatt/iris/internal/store"
)

// The hub is the OAuth 2.1 authorization server and the protected resource for the remote MCP
// connector (ADR 045). Its issuer and resource are both <public URL>/mcp. Connectors are off
// unless the owner turns them on, and only a hub with a public URL can: without one there is no
// stable issuer, and claude.ai and ChatGPT reach a hub only through its public HTTPS origin.
const (
	connectorResourcePath = store.ConnectorResourcePath
	// connectorDefaultScope is used when an authorization request names no scope (RFC 6749
	// 3.3). A connector without offline_access would have to ask again every 15 minutes.
	connectorDefaultScope = store.ConnectorScopeRead + " " + store.ConnectorScopeOffline
	// maxConnectorLocation bounds a redirect's Location. Apache, which fronts the hub in
	// deploy/apache-iris.conf, answers 502 to a response header field over 8192 bytes.
	maxConnectorLocation = 8000
)

// connectorScopesSupported is what discovery offers. It leaves out what this hub does not let
// connectors do. Optional capabilities require their deployment switches.
func (h *Hub) connectorScopesSupported() []string {
	scopes := []string{store.ConnectorScopeRead}
	if h.connectorSend {
		scopes = append(scopes, store.ConnectorScopeSend)
	}
	if h.connectorPeople {
		scopes = append(scopes, store.ConnectorScopePeople)
	}
	if h.connectorMarkRead {
		scopes = append(scopes, store.ConnectorScopeMarkRead)
	}
	if h.connectorOperate {
		scopes = append(scopes, store.ConnectorScopeOperate)
	}
	if h.connectorAccess {
		scopes = append(scopes, store.ConnectorScopeAccess)
	}
	if h.connectorHandoffs {
		scopes = append(scopes, store.ConnectorScopeHandoffsRead)
		if h.connectorHandoffUpdates {
			scopes = append(scopes, store.ConnectorScopeHandoffsUpdate)
		}
	}
	return append(scopes, store.ConnectorScopeOffline)
}

// EnableConnectorSend lets a connector ask for iris.send and use the send tool (iris serve
// --connector-send). Call it before EnableConnectors.
func (h *Hub) EnableConnectorSend() {
	h.connectorSend = true
	h.store.EnableConnectorSend()
}

// EnableConnectorPeople lets a connector that sends ask for iris.people and name people as
// recipients (iris serve --connector-people, ADR 046). Call it before EnableConnectors.
func (h *Hub) EnableConnectorPeople() {
	h.connectorPeople = true
	h.store.EnableConnectorPeople()
}

// EnableConnectorMarkRead lets a connector ask for iris.mark_read and mark messages read (iris
// serve --connector-mark-read, ADR 053). Call it before EnableConnectors.
func (h *Hub) EnableConnectorMarkRead() {
	h.connectorMarkRead = true
	h.store.EnableConnectorMarkRead()
}

// EnableConnectorOperate lets an operator's connector ask for iris.operate and run doctor,
// revoke_claim and set_presence (iris serve --connector-operate, ADR 053). Call it before
// EnableConnectors.
func (h *Hub) EnableConnectorOperate() {
	h.connectorOperate = true
	h.store.EnableConnectorOperate()
}

// EnableConnectorAccess lets an operator's connector ask for iris.access and run accounts and
// set_account_access (iris serve --connector-access, ADR 053). Call it before EnableConnectors.
func (h *Hub) EnableConnectorAccess() {
	h.connectorAccess = true
	h.store.EnableConnectorAccess()
}

// EnableConnectorHandoffs opts into remote handoffs (ADR 057). Call before EnableConnectors.
func (h *Hub) EnableConnectorHandoffs(updates bool) {
	h.connectorHandoffs = true
	h.connectorHandoffUpdates = updates
	h.store.EnableConnectorHandoffs(updates)
}

// EnableConnectorSelfRegister lets a signed-in person register a connector client of their own in
// the console (iris serve --connector-self-register, ADR 050). Configure it before serving. It has
// no effect without EnableConnectors.
func (h *Hub) EnableConnectorSelfRegister() { h.connectorSelfRegister = true }

// EnableConnectors serves the connector's OAuth routes and consent API (iris serve --connectors).
// Configure it after SetPublicURL and before serving.
func (h *Hub) EnableConnectors() error {
	if h.publicURL == nil {
		return errors.New("--connectors needs --public-url: the OAuth issuer is the public origin")
	}
	h.connectors = true
	// Tokens of a former public URL can never be accepted, so admission forgets them.
	h.store.RetainConnectorAccess(h.connectorIssuer())
	h.mcpAuthWait = connectorAuthWait
	h.mcpAuthSlots = make(chan struct{}, 2)
	h.mcpLookup = h.store.AuthenticateConnectorToken
	h.mcpResponsesByAccount = make(map[string]int)
	h.mcpAuthenticating = make(map[string]*connectorAuthGate)
	h.mcpToolCounts = make(map[string]int)
	h.mcpEndpoint = h.connectorMCPHandler()
	h.connectorOAuthRoutes()
	return nil
}

// connectorPath is a path an enabled connector owns, the bare discovery root included, as the
// router registers it. These paths skip the same-origin Origin check and refuse control
// characters before routing. While connectors are off they are ordinary unknown paths.
func (h *Hub) connectorPath(path string) bool {
	return h.connectors && (path == connectorResourcePath || strings.HasPrefix(path, connectorResourcePath+"/") ||
		path == "/.well-known" || strings.HasPrefix(path, "/.well-known/"))
}

func hasControl(s string) bool { return strings.IndexFunc(s, unicode.IsControl) >= 0 }

// connectorAccessResponse records the status for the connector's access log. refused marks a
// refusal answered below 400, such as an OAuth error redirected to the callback, so the access
// log samples it with the other refusals. A tool can set it from the SDK's goroutine, so it is
// atomic.
//
// It also limits how long a reply may take to be written. The server has no write timeout, and
// earlier replies can have filled the send buffer of a reused connection, so without a deadline a
// client that does not read holds the connection's goroutine for as long as it likes.
type connectorAccessResponse struct {
	http.ResponseWriter
	hub     *Hub
	status  int
	refused atomic.Bool
	// writeTime starts the write deadline when the reply starts. It is zero once the reply has
	// started, and for /mcp, which sets its own deadlines.
	writeTime time.Duration
}

// startReply starts the write deadline with the first write of the reply. An earlier start would
// count the time the request took: a refresh that waited for a busy store has already spent the
// old token, and only this reply carries the new one. net/http ends the deadline after the reply.
func (w *connectorAccessResponse) startReply() {
	if w.writeTime > 0 {
		w.hub.setWriteDeadline(w.ResponseWriter, time.Now().Add(w.writeTime))
		w.writeTime = 0
	}
}

// setWriteDeadline limits how long a client can hold up what the hub writes to it. The writers of
// net/http can do that. A wrapper that hides it would end the limit without a word, so the first
// time is logged. Any other error means that the connection is gone, which needs no limit.
func (h *Hub) setWriteDeadline(w http.ResponseWriter, deadline time.Time) {
	if err := http.NewResponseController(w).SetWriteDeadline(deadline); errors.Is(err, http.ErrNotSupported) {
		h.connectorUnlimited.Do(func() {
			h.logger().Print("connector replies have no write deadline: a client that does not read can hold its connection")
		})
	}
}

// markConnectorRefusal records that w answers a refusal whatever its HTTP status.
func markConnectorRefusal(w http.ResponseWriter) {
	if observed, ok := w.(*connectorAccessResponse); ok {
		observed.refused.Store(true)
	}
}

func (w *connectorAccessResponse) WriteHeader(status int) {
	w.startReply()
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *connectorAccessResponse) Write(p []byte) (int, error) {
	w.startReply()
	return w.ResponseWriter.Write(p)
}

func (w *connectorAccessResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func connectorRouteLabel(path string) string {
	switch path {
	case connectorResourcePath:
		return "mcp"
	case "/mcp/authorize":
		return "authorize"
	case "/mcp/token":
		return "token"
	case "/mcp/revoke":
		return "revoke"
	case connectorMetadataPath, "/mcp/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource":
		return "protected_resource"
	case "/.well-known/oauth-authorization-server/mcp", "/mcp/.well-known/oauth-authorization-server":
		return "authorization_server"
	default:
		return "unknown"
	}
}

// sampleConnectorRefusal allows one access line per minute across all refused
// connector requests, including MCP refusals that precede quota checks. A sampled
// line carries the number of refusals left out since the previous one, so a flood
// stays visible while the log stays bounded.
func (h *Hub) sampleConnectorRefusal() (suppressed int, sampled bool) {
	h.connectorMu.Lock()
	defer h.connectorMu.Unlock()
	now := h.now()
	if now.Before(h.connectorRefusalLogUntil) {
		h.connectorRefusalsDropped++
		return 0, false
	}
	h.connectorRefusalLogUntil = now.Add(time.Minute)
	suppressed, h.connectorRefusalsDropped = h.connectorRefusalsDropped, 0
	return suppressed, true
}

func (h *Hub) connectorIssuer() string { return "https://" + h.publicURL.Host + connectorResourcePath }

func oauthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": description})
}

func (h *Hub) connectorOAuthRoutes() {
	notFound := func(w http.ResponseWriter, _ *http.Request) {
		oauthError(w, http.StatusNotFound, "not_found", "unknown connector route")
	}
	// OpenID discovery, every other well-known path and every unknown path under /mcp/ are
	// absent. Without these the console's static handler would answer them.
	// ServeHTTP handles the canonical /mcp URL before routing.
	h.mux.HandleFunc("/.well-known", notFound)
	h.mux.HandleFunc("/.well-known/", notFound)
	h.mux.HandleFunc(connectorResourcePath, notFound)
	h.mux.HandleFunc(connectorResourcePath+"/", notFound)
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/mcp/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource"} {
		h.mux.HandleFunc("GET "+path, h.connectorResourceMetadata)
	}
	// RFC 8414 3.3: the issuer must equal the one the metadata URL was built from. Inserting the
	// well-known segment before /mcp, or appending it after /mcp, both build it from <origin>/mcp.
	// The root form would name the issuer <origin>, so it is not served. The protected resource
	// keeps its root form: the MCP authorization specification names it as the fallback a client
	// tries when a 401 carries no resource_metadata.
	for _, path := range []string{"/.well-known/oauth-authorization-server/mcp", "/mcp/.well-known/oauth-authorization-server"} {
		h.mux.HandleFunc("GET "+path, h.connectorServerMetadata)
	}
	h.mux.HandleFunc("GET /mcp/authorize", h.connectorAuthorize)
	h.mux.HandleFunc("POST /mcp/token", h.connectorToken)
	h.mux.HandleFunc("POST /mcp/revoke", h.connectorRevoke)
}

// connectorResourceMetadata is RFC 9728 protected resource metadata.
func (h *Hub) connectorResourceMetadata(w http.ResponseWriter, _ *http.Request) {
	issuer := h.connectorIssuer()
	writeJSON(w, map[string]any{
		"resource":                 issuer,
		"authorization_servers":    []string{issuer},
		"scopes_supported":         h.connectorScopesSupported(),
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Iris",
	})
}

// connectorServerMetadata is RFC 8414 authorization server metadata.
func (h *Hub) connectorServerMetadata(w http.ResponseWriter, _ *http.Request) {
	issuer := h.connectorIssuer()
	methods := []string{store.ConnectorSecretBasic, store.ConnectorSecretPost}
	writeJSON(w, map[string]any{
		"issuer":                                         issuer,
		"authorization_endpoint":                         issuer + "/authorize",
		"token_endpoint":                                 issuer + "/token",
		"revocation_endpoint":                            issuer + "/revoke",
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          methods,
		"revocation_endpoint_auth_methods_supported":     methods,
		"scopes_supported":                               h.connectorScopesSupported(),
		"authorization_response_iss_parameter_supported": true,
	})
}

// callbackURL appends parameters to a registered redirect URI. The URI keeps its own query
// byte for byte (RFC 6749 3.1.2). An empty query or one ending with "&" needs
// no separator. A registered URI has no fragment.
func callbackURL(redirectURI string, params url.Values) string {
	_, query, hasQuery := strings.Cut(redirectURI, "?")
	separator := "&"
	switch {
	case !hasQuery:
		separator = "?"
	case query == "", strings.HasSuffix(query, "&"):
		separator = ""
	}
	return redirectURI + separator + params.Encode()
}

// withState adds state to callback parameters when the request carried a non-empty one. An
// empty state is treated as absent on every response, success or error, so a client sees the
// same answer either way.
func withState(params url.Values, state string) url.Values {
	if state != "" {
		params.Set("state", state)
	}
	return params
}

// connectorAuthorize checks the client and its exact redirect URI before anything else. A
// refusal of either is a 400 that never redirects. Every later error goes to the callback with
// error, state and iss. A valid request is signed, not stored, and the browser goes to the
// console with the signed value in the fragment, so that no server log sees it. GET and HEAD
// here never write to the database.
func (h *Hub) connectorAuthorize(w http.ResponseWriter, r *http.Request) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(values["client_id"]) != 1 || len(values["redirect_uri"]) != 1 {
		oauthError(w, http.StatusBadRequest, "invalid_request", "client_id and redirect_uri must each appear once")
		return
	}
	redirect := values.Get("redirect_uri")
	if err = h.store.CheckConnectorRedirect(r.Context(), values.Get("client_id"), redirect); err != nil {
		var domain *store.Error
		if !errors.As(err, &domain) {
			oauthError(w, http.StatusInternalServerError, "server_error", "the authorization request could not be checked")
			return
		}
		oauthError(w, http.StatusBadRequest, domain.Code, domain.Message)
		return
	}
	issuer := h.connectorIssuer()
	refuse := func(code, description string) {
		markConnectorRefusal(w)
		params := withState(url.Values{"error": {code}, "error_description": {description}, "iss": {issuer}}, values.Get("state"))
		location := callbackURL(redirect, params)
		if len(location) > maxConnectorLocation {
			params.Del("state")
			location = callbackURL(redirect, params)
		}
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
	}
	for _, v := range values {
		if len(v) > 1 {
			refuse("invalid_request", "a parameter appears more than once")
			return
		}
	}
	switch values.Get("response_type") {
	case "code":
	case "":
		refuse("invalid_request", "response_type is required")
		return
	default:
		refuse("unsupported_response_type", "only response_type=code is supported")
		return
	}
	scope := values.Get("scope")
	if scope == "" {
		scope = connectorDefaultScope
	}
	// A grant made while a capability is off would gain it, without a new consent, the day the
	// owner turns it on.
	requested := strings.Split(scope, " ")
	if !h.connectorSend && slices.Contains(requested, store.ConnectorScopeSend) {
		refuse("invalid_scope", "this hub does not let connectors send")
		return
	}
	if !h.connectorPeople && slices.Contains(requested, store.ConnectorScopePeople) {
		refuse("invalid_scope", "this hub does not let connectors write to people")
		return
	}
	if !h.connectorMarkRead && slices.Contains(requested, store.ConnectorScopeMarkRead) {
		refuse("invalid_scope", "this hub does not let connectors mark messages read")
		return
	}
	if !h.connectorOperate && slices.Contains(requested, store.ConnectorScopeOperate) {
		refuse("invalid_scope", "this hub does not let connectors run operator actions")
		return
	}
	if !h.connectorAccess && slices.Contains(requested, store.ConnectorScopeAccess) {
		refuse("invalid_scope", "this hub does not let connectors manage console accounts")
		return
	}
	if !h.connectorHandoffs && slices.Contains(requested, store.ConnectorScopeHandoffsRead) {
		refuse("invalid_scope", "this hub does not let connectors read handoffs")
		return
	}
	if (!h.connectorHandoffs || !h.connectorHandoffUpdates) && slices.Contains(requested, store.ConnectorScopeHandoffsUpdate) {
		refuse("invalid_scope", "this hub does not let connectors record handoffs")
		return
	}
	request, err := h.store.RequestConnectorAuthorization(r.Context(), issuer, store.ConnectorAuthorization{
		ClientID: values.Get("client_id"), RedirectURI: redirect, CodeChallenge: values.Get("code_challenge"),
		CodeChallengeMethod: values.Get("code_challenge_method"), State: values.Get("state"), Scope: scope, Resource: values.Get("resource"),
	})
	if err != nil {
		var domain *store.Error
		if !errors.As(err, &domain) {
			refuse("server_error", "the authorization request could not be checked")
			return
		}
		if domain.Code == "invalid_client" || domain.Code == "invalid_redirect_uri" {
			oauthError(w, http.StatusBadRequest, domain.Code, domain.Message)
			return
		}
		refuse(domain.Code, domain.Message)
		return
	}
	location := "https://" + h.publicURL.Host + "/#/connect?request=" + request
	if len(location) > maxConnectorLocation {
		refuse("invalid_request", "state and redirect_uri are too long together")
		return
	}
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusFound)
}

// connectorClientRequest reads a token or revocation request: a form body with each parameter
// once, and the client's credentials in exactly one way. It answers the refusal itself.
func connectorClientRequest(w http.ResponseWriter, r *http.Request) (url.Values, store.ConnectorClientAuth, bool) {
	var auth store.ConnectorClientAuth
	if len(r.CookiesNamed(consoleCookieName)) != 0 {
		oauthError(w, http.StatusBadRequest, "invalid_request", "a console session cannot call this endpoint")
		return nil, auth, false
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" || r.URL.RawQuery != "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "send the parameters as an application/x-www-form-urlencoded body")
		return nil, auth, false
	}
	body, _ := io.ReadAll(r.Body) // ServeHTTP already read and bounded the body
	form, err := url.ParseQuery(string(body))
	if err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the form body is malformed")
		return nil, auth, false
	}
	for _, v := range form {
		if len(v) > 1 {
			oauthError(w, http.StatusBadRequest, "invalid_request", "a parameter appears more than once")
			return nil, auth, false
		}
	}
	headers := r.Header.Values("Authorization")
	switch {
	case len(headers) > 1:
		oauthError(w, http.StatusBadRequest, "invalid_request", "send one Authorization header")
		return nil, auth, false
	case len(headers) == 1:
		user, password, basic := r.BasicAuth()
		// RFC 6749 2.3.1 form-encodes the ID and secret before Basic encodes them.
		id, idErr := url.QueryUnescape(user)
		secret, secretErr := url.QueryUnescape(password)
		if !basic || idErr != nil || secretErr != nil {
			connectorClientRefused(w)
			return nil, auth, false
		}
		if form.Has("client_secret") || (form.Has("client_id") && form.Get("client_id") != id) {
			oauthError(w, http.StatusBadRequest, "invalid_request", "use one client authentication method")
			return nil, auth, false
		}
		auth = store.ConnectorClientAuth{ID: id, Secret: secret, Method: store.ConnectorSecretBasic}
	case form.Get("client_id") != "" && form.Get("client_secret") != "":
		auth = store.ConnectorClientAuth{ID: form.Get("client_id"), Secret: form.Get("client_secret"), Method: store.ConnectorSecretPost}
	default:
		connectorClientRefused(w)
		return nil, auth, false
	}
	return form, auth, true
}

func connectorClientRefused(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="iris"`)
	oauthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
}

// connectorTokenError answers a refusal from the store in the shape of RFC 6749 5.2.
func connectorTokenError(w http.ResponseWriter, err error) {
	var retry store.ConnectorRetryAfter
	if errors.As(err, &retry) {
		connectorRateLimited(w, int(retry))
		return
	}
	var domain *store.Error
	if !errors.As(err, &domain) {
		oauthError(w, http.StatusInternalServerError, "server_error", "the request could not be completed")
		return
	}
	if domain.Code == "invalid_client" {
		connectorClientRefused(w)
		return
	}
	// Every other refusal of the token and revocation store calls is an OAuth code answered 400.
	oauthError(w, http.StatusBadRequest, domain.Code, domain.Message)
}

func (h *Hub) connectorToken(w http.ResponseWriter, r *http.Request) {
	form, auth, ok := connectorClientRequest(w, r)
	if !ok {
		return
	}
	var required []string
	switch form.Get("grant_type") {
	case "authorization_code":
		// OAuth 2.1 drops redirect_uri from the code exchange, so an assistant may omit it. The
		// code stays bound to its own redirect URI, and one that is sent must match it exactly.
		required = []string{"code", "code_verifier", "resource"}
		if form.Has("redirect_uri") && form.Get("redirect_uri") == "" {
			oauthError(w, http.StatusBadRequest, "invalid_request", "redirect_uri must not be empty when sent")
			return
		}
	case "refresh_token":
		// RFC 8707 lets a client omit resource here, and Gemini may. The grant keeps its own.
		required = []string{"refresh_token"}
		if form.Has("resource") && form.Get("resource") == "" {
			oauthError(w, http.StatusBadRequest, "invalid_target", "resource must not be empty when sent")
			return
		}
	case "":
		oauthError(w, http.StatusBadRequest, "invalid_request", "grant_type is required")
		return
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token are supported")
		return
	}
	for _, name := range required {
		if form.Get(name) == "" {
			oauthError(w, http.StatusBadRequest, "invalid_request", name+" is required")
			return
		}
	}
	var tokens store.ConnectorTokens
	var err error
	if form.Get("grant_type") == "authorization_code" {
		tokens, err = h.store.ExchangeConnectorCode(r.Context(), h.connectorIssuer(), auth, store.ConnectorExchange{
			Code: form.Get("code"), CodeVerifier: form.Get("code_verifier"), RedirectURI: form.Get("redirect_uri"), Resource: form.Get("resource"),
		})
	} else {
		tokens, err = h.store.RefreshConnectorToken(r.Context(), h.connectorIssuer(), auth, store.ConnectorRefreshRequest{
			RefreshToken: form.Get("refresh_token"), Scope: form.Get("scope"), Resource: form.Get("resource"),
		})
	}
	if err != nil {
		connectorTokenError(w, err)
		return
	}
	writeJSON(w, tokens)
}

// connectorRevoke is RFC 7009. An unknown token, or another client's, is not an error.
func (h *Hub) connectorRevoke(w http.ResponseWriter, r *http.Request) {
	form, auth, ok := connectorClientRequest(w, r)
	if !ok {
		return
	}
	if form.Get("token") == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "token is required")
		return
	}
	if err := h.store.RevokeConnectorToken(r.Context(), auth, form.Get("token")); err != nil {
		connectorTokenError(w, err)
		return
	}
	writeJSON(w, map[string]any{})
}

// connectorConsent serves the console's consent page: what a pending request asks for, and the
// person's decision. The answer to a decision is the callback URL the page navigates to, so
// the console's CSP keeps form-action 'none'.
func (h *Hub) connectorConsent(w http.ResponseWriter, r *http.Request, p store.Principal, action string) {
	if !h.connectors {
		writeError(w, &store.Error{Code: "not_found", Message: "unknown console route"})
		return
	}
	var input struct {
		Request             string `json:"request"`
		AllowSend           bool   `json:"allow_send"`
		AllowPeople         bool   `json:"allow_people"`
		AllowMarkRead       bool   `json:"allow_mark_read"`
		AllowOperate        bool   `json:"allow_operate"`
		AllowAccess         bool   `json:"allow_access"`
		AllowHandoffsRead   bool   `json:"allow_handoffs_read"`
		AllowHandoffsUpdate bool   `json:"allow_handoffs_update"`
	}
	if !consoleDecode(w, r, &input) {
		return
	}
	if action == "request" {
		consent, err := h.store.ConnectorConsentRequest(r.Context(), h.connectorIssuer(), p, input.Request)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, consent)
		return
	}
	// Optional scopes ask; only the person's own tick for each on the consent page grants it
	// (ADR 045, ADR 046, ADR 053).
	var without []string
	if !input.AllowSend {
		without = append(without, store.ConnectorScopeSend)
	}
	if !input.AllowPeople {
		without = append(without, store.ConnectorScopePeople)
	}
	if !input.AllowMarkRead {
		without = append(without, store.ConnectorScopeMarkRead)
	}
	if !input.AllowOperate {
		without = append(without, store.ConnectorScopeOperate)
	}
	if !input.AllowAccess {
		without = append(without, store.ConnectorScopeAccess)
	}
	if !input.AllowHandoffsRead {
		without = append(without, store.ConnectorScopeHandoffsRead)
	}
	if !input.AllowHandoffsUpdate {
		without = append(without, store.ConnectorScopeHandoffsUpdate)
	}
	var decision store.ConnectorRedirect
	var err error
	if action == "deny" {
		decision, err = h.store.DenyConnectorRequest(r.Context(), h.connectorIssuer(), p, input.Request)
	} else {
		decision, err = h.store.ApproveConnectorRequestWithout(r.Context(), h.connectorIssuer(), p, input.Request, without)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	params := withState(url.Values{"iss": {h.connectorIssuer()}}, decision.State)
	if decision.Code != "" {
		params.Set("code", decision.Code)
	} else {
		params.Set("error", "access_denied")
	}
	writeJSON(w, map[string]string{"redirect_to": callbackURL(decision.RedirectURI, params)})
}

// connectorRevokeOwn ends one of the person's own connections. It works without --connectors,
// which does not revoke grants when it is removed.
func (h *Hub) connectorRevokeOwn(w http.ResponseWriter, r *http.Request, p store.Principal) {
	var input struct {
		ID string `json:"id"`
	}
	if !consoleDecode(w, r, &input) {
		return
	}
	if err := h.store.RevokeOwnConnectorGrant(r.Context(), p, input.ID); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, map[string]any{})
}
