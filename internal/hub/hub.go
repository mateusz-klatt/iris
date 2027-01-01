// Package hub exposes the version-one HTTP and content-free WebSocket API.
package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

type ticket struct {
	principal  principal
	execution  string
	generation int64
	expires    time.Time
	used       bool
}
type Hub struct {
	console             *consoleAuth
	consoleActivate     func() error
	consoleKeyMissing   func() bool
	consoleKeyAvailable func() bool
	// These seams are the database and WebSocket I/O boundaries; production uses
	// the real store and transport, and tests can report their actual failure modes.
	call              func(context.Context, string, store.Request) (map[string]any, error)
	streamMarks       func(context.Context, []store.StreamRead) ([]string, error)
	admitConsoleFrame func(context.Context, store.Principal, func(map[string]any) error) error
	acceptSocket      func(http.ResponseWriter, *http.Request, *websocket.AcceptOptions) (*websocket.Conn, error)
	writeSocket       func(context.Context, *websocket.Conn, []byte) error
	pingSocket        func(context.Context, *websocket.Conn) error
	Limits            Limits
	rates             map[string]window
	socketCounts      map[string]int
	sockets           map[string]map[*websocket.Conn]bool
	// PingInterval is configurable before serving; zero uses 25 seconds.
	PingInterval time.Duration
	// MaxRequestBytes bounds every HTTP body; zero uses 64 KiB.
	MaxRequestBytes int64
	// AccessLog logs every authenticated request. Off, only a token's first use since
	// start is logged; authentication failures are logged either way.
	AccessLog bool
	// Log receives the hub's log lines; nil uses the standard logger.
	Log        *log.Logger
	usedMu     sync.Mutex
	used       map[string]bool
	publicURL  *url.URL
	connectors bool
	// connectorSend lets connectors send mail (iris serve --connector-send).
	connectorSend bool
	// connectorPeople lets connectors that send name people (iris serve --connector-people).
	connectorPeople bool
	// connectorMarkRead lets connectors mark messages read (iris serve --connector-mark-read, ADR 053).
	connectorMarkRead bool
	// connectorOperate lets an operator's connector inspect doctor reports, release claims and edit
	// agent labels (iris serve --connector-operate, ADR 053).
	connectorOperate bool
	// connectorAccess lets an operator's connector inspect console accounts and change other
	// accounts' access (iris serve --connector-access, ADR 053).
	connectorAccess bool
	// Handoff reads and updates are separate deployment opt-ins.
	connectorHandoffs       bool
	connectorHandoffUpdates bool
	// connectorSelfRegister lets a signed-in person register a client of their own in the console
	// (iris serve --connector-self-register).
	connectorSelfRegister bool
	// hostSelfRegister lets a signed-in person add a computer of their own in the console (iris serve
	// --host-self-register).
	hostSelfRegister bool
	// rateMu guards rates and nothing else.
	rateMu sync.Mutex
	// connectorUnlimited logs once that the connector's write deadlines cannot be set.
	connectorUnlimited sync.Once
	// connectorMu guards the connector's own bookkeeping below. Other routes hold mu across
	// store calls, so the connector never waits for it here.
	connectorMu              sync.Mutex
	connectorRefusalLogUntil time.Time
	connectorRefusalsDropped int
	enrollLogMu              sync.Mutex
	enrollRefusalLogUntil    time.Time
	enrollRefusalsDropped    int
	mcpEndpoint              http.Handler
	mcpDeadline              time.Duration
	mcpAuthWait              time.Duration
	mcpAuthSlots             chan struct{}
	mcpLookup                func(ctx context.Context, token, resource string) (store.ConnectorIdentity, error)
	mcpResponses             int
	mcpResponsesByAccount    map[string]int
	mcpAuthenticating        map[string]*connectorAuthGate
	mcpToolCounts            map[string]int
	monitors                 map[string]bool
	ui                       http.Handler
	store                    *store.Store
	token                    string
	hosts                    map[string]bool
	mux                      *http.ServeMux
	mu                       sync.Mutex
	tickets                  map[string]ticket
	now                      func() time.Time
	streamMu                 sync.Mutex
	streams                  *streamWakes
	ticketChanged            chan struct{}
}

// machineRoutes are the routes that a machine token calls, each with the store's name for it.
var machineRoutes = map[string]string{
	"POST /v1/shell/reconcile": "reconcile",
	"POST /v1/guard/check":     "check",
	"POST /v1/sessions":        "sessions", "POST /v1/sessions/succeed/exact": "succeed", "POST /v1/sessions/outside": "sessions_outside", "POST /v1/sessions/end": "sessions_end", "POST /v1/bind": "bind", "POST /v1/shell/scoped": "reconcile_scoped",
	"POST /v1/executions/{id}/heartbeat": "heartbeat", "POST /v1/executions/{id}/end": "end",
	"POST /v1/claims/touch": "touch", "POST /v1/claims/touch/files": "touch_files", "POST /v1/claims": "claim", "POST /v1/claims/files": "claim_files", "POST /v1/claims/batch": "claim_batch", "POST /v1/claims/resource": "claim_resource", "POST /v1/claims/release": "release", "GET /v1/claims": "claims",
	"POST /v1/claims/delegates/invite": "delegate_invite", "POST /v1/claims/delegates/accept": "delegate_accept", "POST /v1/claims/delegates/release": "delegate_release",
	"POST /v1/messages": "messages", "GET /v1/inbox": "inbox", "POST /v1/inbox/receipt": "inbox_receipt", "POST /v1/deliveries/{id}/ack": "ack",
	"GET /v1/messages/{id}/status": "receipts",
	"POST /v1/votes":               "vote_open", "POST /v1/votes/{id}/ballots": "vote_cast", "GET /v1/votes": "votes",
	"GET /v1/messages/history": "history", "GET /v1/threads/{id}": "thread",
	"GET /v1/messages/{id}/body": "read_message_body",
	"GET /v1/agents":             "agents", "GET /v1/agents/page": "agents_page", "POST /v1/agents/presence": "agent_presence", "GET /v1/status": "status", "GET /v1/events": "events",
	"GET /v1/hooks/seen":           "hooks_seen",
	"GET /v1/deliveries/{id}/body": "read_body",
	"PUT /v1/ui/doctor":            "ui_doctor_put",
}

func New(s *store.Store, token string, allowedHosts []string) *Hub {
	h := &Hub{console: newConsoleAuth(nil), call: s.Call, streamMarks: s.StreamMarks, admitConsoleFrame: s.AdmitConsoleFrame, acceptSocket: websocket.Accept,
		writeSocket: func(ctx context.Context, c *websocket.Conn, raw []byte) error {
			return c.Write(ctx, websocket.MessageText, raw)
		},
		pingSocket: func(ctx context.Context, c *websocket.Conn) error { return c.Ping(ctx) }, rates: map[string]window{}, socketCounts: map[string]int{}, sockets: map[string]map[*websocket.Conn]bool{}, monitors: map[string]bool{}, store: s, token: token, hosts: map[string]bool{}, mux: http.NewServeMux(), tickets: map[string]ticket{}, used: map[string]bool{}, now: time.Now}
	if s != nil {
		s.SetLeaseExpiryObserver(func(expiry store.LeaseExpiry) {
			h.logger().Printf("session lease expired: execution=%s heartbeat_mode=%t renewal_age_ms=%d overdue_ms=%d expire_gap_ms=%d",
				expiry.ExecutionID, expiry.HeartbeatMode, expiry.RenewalAgeMS, expiry.OverdueMS, expiry.ExpireGapMS)
		})
		s.SetSlowWriteObserver(h.logSlowWrite)
	}
	h.ticketChanged = make(chan struct{})
	for _, host := range allowedHosts {
		h.hosts[strings.ToLower(host)] = true
	}
	for route, operation := range machineRoutes {
		h.mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) { h.api(w, r, operation) })
	}
	h.mux.HandleFunc("/", h.unknownRoute)
	h.tokenRoutes()
	h.connectorRoutes()
	h.ownerAccountsRoutes()
	h.noteAdminRoutes()
	h.handoffRoutes()
	h.mux.HandleFunc("GET /v1/watch", h.watch)
	h.mux.HandleFunc("POST /v1/wake-tickets", h.wakeTicket)
	return h
}

// unknownRoute answers a path no route claims: the console's static files outside /v1/.
func (h *Hub) unknownRoute(w http.ResponseWriter, r *http.Request) {
	if h.ui != nil && !strings.HasPrefix(r.URL.Path, "/v1/") {
		h.ui.ServeHTTP(w, r)
		return
	}
	writeError(w, &store.Error{Code: "not_found", Message: "unknown API route"})
}

func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	connector := h.connectorPath(r.URL.Path)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// A connector refusal before the body is read closes the connection without reading it
	// (abandonUnreadBody). /mcp and the body read below take this over.
	unread := connector
	var response *connectorAccessResponse
	if connector {
		w.Header().Set("Connection", "close")
		response = &connectorAccessResponse{ResponseWriter: w, hub: h, status: http.StatusOK, writeTime: h.connectorDeadline() + connectorGrace}
		w = response
	}
	defer func() {
		if unread {
			abandonUnreadBody(w)
		}
	}()
	host := strings.ToLower(r.Host)
	if !h.hosts[host] {
		const reason = "Host is not allowed"
		if connector {
			writeOAuthRefusal(w, &store.Error{Code: "unauthorized", Message: reason})
		} else {
			h.reject(w, r, reason)
		}
		return
	}
	if connector {
		method, route := r.Method, connectorRouteLabel(r.URL.EscapedPath())
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodPost:
		default:
			method = "other"
		}
		defer func() {
			if cause := recover(); cause != nil {
				h.logger().Printf("connector access: method=%q route=%q status=panic", method, route)
				panic(cause) // net/http still owns connection teardown
			}
			if response.status < http.StatusBadRequest && !response.refused.Load() {
				h.logger().Printf("connector access: method=%q route=%q status=%d", method, route, response.status)
			} else if suppressed, sampled := h.sampleConnectorRefusal(); sampled {
				h.logger().Printf("connector access: method=%q route=%q status=%d suppressed=%d", method, route, response.status, suppressed)
			}
		}()
	}
	// The connector's OAuth responses carry codes and tokens, and its callbacks must not leak
	// them in a Referer (ADR 045).
	// refuse answers what the hub refuses before routing. OAuth clients parse the RFC 6749 5.2
	// shape, so the connector's paths answer in it.
	refuse := func(w http.ResponseWriter, err *store.Error) { writeError(w, err) }
	if connector {
		refuse = writeOAuthRefusal
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if hasControl(r.URL.Path) {
			oauthError(w, http.StatusBadRequest, "invalid_request", "the path contains a control character")
			return
		}
		if r.URL.EscapedPath() == connectorResourcePath && host == h.publicURL.Host && r.URL.RawQuery == "" && !r.URL.ForceQuery {
			unread = false         // connectorMCP decides when it reads the body
			response.writeTime = 0 // and sets its own write deadlines
			h.connectorMCP(w, r)
			return
		}
	}
	var p principal
	retry := 0
	enroll := h.enrollRequest(r)
	if connector {
		retry = h.sharedRate("oauth")
	} else if enroll {
		retry = h.sharedRate("enroll")
	} else {
		p = h.authenticate(r)
		h.logPrincipal(r, p)
		if p.name == "" {
			retry = h.sharedRate("anonymous")
		} else {
			retry = h.tokenRate(p)
		}
	}
	if retry > 0 {
		if enroll {
			h.logEnrollRefusal(r, "rate_limited")
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		refuse(w, rateLimitedError())
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), principalKey{}, p))
	socketScheme, socketHost := "ws", r.Host
	if r.TLS != nil {
		socketScheme = "wss"
	}
	if h.publicURL != nil {
		socketScheme, socketHost = "wss", h.publicURL.Host
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self' "+socketScheme+"://"+socketHost+"; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	// The note admin routes are owner-only. Refuse before reading a
	// confirmation, including a malformed or oversized body.
	if noteAdminStatusRequest(r) || noteAdminConfirmDayRequest(r) {
		if !h.authorized(r) {
			h.refuseUnauthenticated(w, r)
			return
		}
		if !h.ownerOnly(w, r) {
			return
		}
	}
	if connector && r.ProtoMajor == 1 {
		// Reading the body makes net/http write the interim reply to Expect: 100-continue, and a
		// client that does not read can hold that up too. When it cannot be written, net/http cancels
		// the request's context, so the store call that follows fails and spends no token. That call
		// has to keep this context. HTTP/2 needs no deadline here: its interim reply never holds the
		// handler, and a deadline that passes resets the stream, even one whose body is still arriving.
		h.setWriteDeadline(w, time.Now().Add(response.writeTime))
	}
	body, ok := h.readRequestBody(w, r, refuse)
	if !ok {
		return // a connector's body is still unread, in whole or in part
	}
	if connector {
		unread = false
		w.Header().Del("Connection")
		// No write deadline runs while the hub works on the request. The reply starts its own.
		h.setWriteDeadline(w, time.Time{})
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	// The connector's OAuth routes are called server to server and by top-level navigation from
	// the assistant's site, so they skip the same-origin check. They never accept a console
	// cookie, and the console's own consent routes under /v1/ui/ keep the check.
	if origin := r.Header.Get("Origin"); origin != "" && !connector {
		u, err := url.Parse(origin)
		scheme := "http"
		if r.TLS != nil || (h.publicURL != nil && r.Host == h.publicURL.Host) {
			scheme = "https"
		}
		if err != nil || u.Scheme != scheme || !strings.EqualFold(u.Host, r.Host) || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			h.reject(w, r, "Origin is not allowed")
			return
		}
	}
	if enroll {
		h.hostEnroll(w, r)
		return
	}
	if !connector && h.serveConsole(w, r) {
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v1/") && r.URL.Path != "/v1/status" && r.URL.Path != "/v1/watch" && !h.authorized(r) {
		h.refuseUnauthenticated(w, r)
		return
	}
	h.mux.ServeHTTP(w, r)
}

func (h *Hub) readRequestBody(w http.ResponseWriter, r *http.Request, refuse func(http.ResponseWriter, *store.Error)) ([]byte, bool) {
	limit := h.MaxRequestBytes
	if limit <= 0 {
		limit = 64 << 10
	}
	if noteAdminConfirmDayRequest(r) {
		limit = min(limit, noteAdminConfirmDayBodyLimit)
	}
	if r.ContentLength > limit {
		refuse(w, requestBodyTooLarge("request body exceeds limit"))
		return nil, false
	}
	// Keep net/http's oversized-body connection handling through the access log wrapper.
	limitWriter := w
	if observed, ok := w.(*connectorAccessResponse); ok {
		limitWriter = observed.Unwrap()
	}
	body, err := io.ReadAll(http.MaxBytesReader(limitWriter, r.Body, limit))
	if err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			refuse(w, requestBodyTooLarge("invalid or oversized request body"))
		} else {
			refuse(w, &store.Error{Code: "bad_request", Message: "invalid or oversized request body"})
		}
		return nil, false
	}
	return body, true
}

func (h *Hub) refuseUnauthenticated(w http.ResponseWriter, r *http.Request) {
	logged, answered := h.refusal(r)
	h.logger().Printf("authentication failed: peer=%q reason=%q", r.RemoteAddr, logged)
	writeError(w, &store.Error{Code: "unauthorized", Message: answered})
}

// refusal says why a request has no principal: once for the log and once for the caller. A
// revoked or unknown token is told apart from a missing one, so the log shows a host still
// sending a token it should not. Only the log names a revoked token: its label is often the
// host's name, and the holder of a revoked credential must not learn it (ADR 040).
func (h *Hub) refusal(r *http.Request) (logged, answered string) {
	if tokenLookupOnly(r) {
		return "invalid or revoked bearer token", "invalid or revoked bearer token"
	}
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") {
		return "bearer token required", "bearer token required"
	}
	if name, revoked := h.store.RevokedTokenName(r.Context(), strings.TrimPrefix(header, "Bearer ")); revoked {
		return "revoked token " + strconv.Quote(name), "revoked bearer token"
	}
	return "unknown bearer token", "unknown bearer token"
}
func (h *Hub) authorized(r *http.Request) bool {
	return requestPrincipal(r).name != ""
}

type jsonHostSelector struct {
	value             string
	malformedEncoding bool
}

func (h *jsonHostSelector) UnmarshalJSON(raw []byte) error {
	// Null leaves a string field unchanged, matching encoding/json.
	if bytes.Equal(raw, []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(raw, &h.value); err != nil {
		return err
	}
	h.malformedEncoding = !validJSONUnicode(raw)
	return nil
}

func decode(w http.ResponseWriter, r *http.Request) (store.Request, error) {
	var req store.Request
	if r.Method == http.MethodGet {
		q := r.URL.Query()
		req.ExecutionID = q.Get("execution_id")
		req.RepositoryID = q.Get("repository_id")
		req.Stream = q.Get("stream")
		req.ConsumerID = q.Get("consumer_id")
		req.All = q.Get("all") == "1"
		req.Receipt = q.Get("receipt") == "1"     // ADR 010: keep attention until the receipt
		req.Attention = q.Get("attention") == "1" // ADR 017: an events read that wants the block
		req.Host = q.Get("host")
		req.Platform = q.Get("platform")
		req.ShowWake = q.Get("wake") == "1"
		req.Q = q.Get("q")
		req.Before = q.Get("before")
		var err error
		if q.Has("after") {
			req.After, err = strconv.ParseInt(q.Get("after"), 10, 64)
			if err != nil {
				return req, &store.Error{Code: "bad_request", Message: "invalid cursor"}
			}
		}
		if q.Has("limit") {
			req.Limit, err = strconv.Atoi(q.Get("limit"))
			if err != nil || req.Limit < 0 {
				return req, &store.Error{Code: "bad_request", Message: "invalid limit"}
			}
		}
		// A read may name the generation it expects, as planned for Codex's wake (ADR 017). If
		// that generation is stale, the hub answers lost. Without one a read is unqualified, as it
		// always was: iris watch and older shims send none.
		if q.Has("generation") {
			req.Generation, err = strconv.ParseInt(q.Get("generation"), 10, 64)
			if err != nil || req.Generation < 0 {
				return req, &store.Error{Code: "bad_request", Message: "invalid generation"}
			}
		}
		return req, nil
	}
	dec := json.NewDecoder(r.Body)
	payload := struct {
		*store.Request
		Host jsonHostSelector `json:"host"`
	}{Request: &req}
	if err := dec.Decode(&payload); err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			return req, requestBodyTooLarge("invalid or oversized JSON request")
		}
		return req, &store.Error{Code: "bad_request", Message: "invalid or oversized JSON request"}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return req, &store.Error{Code: "bad_request", Message: "one JSON object is required"}
	}
	req.Host = payload.Host.value
	req.MalformedHostEncoding = payload.Host.malformedEncoding
	return req, nil
}
func (h *Hub) api(w http.ResponseWriter, r *http.Request, operation string) {
	p := requestPrincipal(r)
	if operation == "status" && p.name == "" {
		if r.Header.Get("Authorization") != "" {
			h.logger().Printf("authentication failed: peer=%q reason=invalid status token", r.RemoteAddr)
		}
		writeJSON(w, map[string]string{"status": "ok"})
		return
	}
	req, err := decode(w, r)
	if err != nil {
		writeError(w, err)
		return
	}
	req.OmitSessionLists = r.Header.Get(hubclient.OmitSessionListsHeader) == "true"
	if operation == "heartbeat" || operation == "end" {
		req.ExecutionID = r.PathValue("id")
	}
	if operation == "heartbeat" || operation == "sessions" {
		req.ProcessBound = r.URL.Query().Get("process_bound") == "true"
	}
	if operation == "ack" || operation == "receipts" || operation == "read_body" || operation == "read_message_body" || operation == "thread" {
		req.Key = r.PathValue("id")
	}
	switch operation {
	case "vote_cast":
		req.VoteID = r.PathValue("id")
	case "votes":
		req.VoteID = r.URL.Query().Get("vote_id")
	}
	if operation == "agents_page" {
		q := r.URL.Query()
		req.Agent, req.AgentPrefix, req.AgentState = q.Get("name"), q.Get("name_prefix"), q.Get("state")
	}
	ctx := store.WithGenerationObserver(p.machineContext(r.Context()), func(change store.GenerationChange) {
		h.logger().Printf("session generation advanced: operation=%s reason=%s proof=%s source=%s previous_execution=%s previous_generation=%d execution=%s generation=%d retry_generation=%d", operation, change.Reason, change.Proof, change.Source, change.PreviousExecutionID, change.PreviousGeneration, change.ExecutionID, change.Generation, change.RetryGeneration)
	})
	if operation == "messages" || operation == "vote_open" || operation == "vote_cast" {
		// Sends to other repositories are counted per credential (ADR 004).
		ctx = store.WithPrincipal(ctx, p.digest)
	}
	var use store.MachineUse
	ctx = store.WithMachineUse(ctx, &use)
	var out map[string]any
	if operation == "heartbeat" {
		out, err = h.heartbeat(ctx, req)
	} else {
		out, err = h.call(ctx, operation, req)
	}
	h.store.RecordMachineUse(ctx, use, false)
	if err != nil {
		var domain *store.Error
		if operation == "status" && errors.As(err, &domain) && domain.Code == "unauthorized" {
			writeJSON(w, map[string]string{"status": "ok"})
			return
		}
		writeError(w, err)
		return
	}
	if operation == "touch" || operation == "touch_files" {
		boundTouch(out)
	}
	writeJSON(w, out)
}

const (
	heartbeatBudget = 30 * time.Second
	slowHeartbeat   = 2 * time.Second
)

func (h *Hub) logSlowWrite(timing store.SlowWrite) {
	h.logger().Printf("write slow: operation=%s lock_wait_ms=%d held_ms=%d begin_ms=%d body_ms=%d commit_ms=%d error=%t",
		timing.Operation, timing.Wait.Milliseconds(), timing.Held.Milliseconds(), timing.Begin.Milliseconds(),
		timing.Body.Milliseconds(), timing.Commit.Milliseconds(), timing.Failed)
}

func (h *Hub) heartbeat(ctx context.Context, req store.Request) (map[string]any, error) {
	// A client that stops waiting should not undo an authenticated renewal.
	// Include time queued for the writer in the hub's independent budget.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), heartbeatBudget)
	defer cancel()
	start := time.Now()
	var lockWait time.Duration
	ctx = store.WithLockObserver(ctx, func(wait, _ time.Duration) { lockWait = wait })
	out, err := h.call(ctx, "heartbeat", req)
	if total := time.Since(start); total > slowHeartbeat {
		h.logger().Printf("heartbeat slow: execution=%q lock_wait_ms=%d total_ms=%d error=%v", req.ExecutionID, lockWait.Milliseconds(), total.Milliseconds(), err)
	}
	return out, err
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
func requestBodyTooLarge(message string) *store.Error {
	return &store.Error{
		Code:    "too_large",
		Message: message,
		Details: map[string]any{"limit": "request_body_limit"},
	}
}

func writeError(w http.ResponseWriter, err error) {
	var domain *store.Error
	if !errors.As(err, &domain) {
		domain = &store.Error{Code: "bad_request", Message: "hub operation failed", Details: map[string]any{}}
	}
	if domain.Details == nil {
		domain.Details = map[string]any{}
	}
	if domain.Code == "conflict" {
		details, _ := domain.Details.(map[string]any)
		boundConflictList(details)
		domain.Message = boundConflictMessage(domain.Message)
	}
	if seconds := retryAfter(domain); seconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(errorStatus(domain.Code))
	_ = json.NewEncoder(w).Encode(map[string]any{"error": domain})
}

// writeOAuthRefusal answers a refusal the hub makes before routing a connector path, in the
// RFC 6749 5.2 shape with the hub's own status. RFC 6749 has no code for a quota, so a 429
// carries temporarily_unavailable and its Retry-After. Every other refusal here concerns the
// request itself and is invalid_request.
func writeOAuthRefusal(w http.ResponseWriter, domain *store.Error) {
	code := "invalid_request"
	if domain.Code == "rate_limited" {
		code = "temporarily_unavailable"
	}
	oauthError(w, errorStatus(domain.Code), code, domain.Message)
}

// retryAfter is the number of seconds after which a refused caller may try again, or 0 if the refusal
// doesn't say. temporarily_unavailable is the answer until the hub has recorded a new day (ADR 057).
func retryAfter(domain *store.Error) int {
	switch domain.Code {
	case "temporarily_unavailable":
		return 60
	case "rate_limited":
		details, _ := domain.Details.(map[string]any)
		seconds, _ := details["retry_after_s"].(int)
		return seconds
	}
	return 0
}

// errorStatus is the HTTP status of a domain error code.
func errorStatus(code string) int {
	status := http.StatusBadRequest
	switch code {
	case "unauthorized":
		status = http.StatusUnauthorized
	case "forbidden", "notes_off":
		status = http.StatusForbidden
	case "not_found", "unknown_resource":
		status = http.StatusNotFound
	case "conflict", "key_reused", "lost", "ambiguous", "unbound", "scope_closed", "stale_generation", "stale_stream":
		status = http.StatusConflict
	case "history_expired":
		status = http.StatusGone
	case "rate_limited":
		status = http.StatusTooManyRequests
	case "too_large":
		status = http.StatusRequestEntityTooLarge
	case "unavailable", "temporarily_unavailable":
		status = http.StatusServiceUnavailable
	}
	return status
}
func (h *Hub) wakeTicket(w http.ResponseWriter, r *http.Request) {
	req, err := decode(w, r)
	if err != nil {
		writeError(w, err)
		return
	}
	if req.Generation <= 0 {
		writeError(w, &store.Error{Code: "bad_request", Message: "generation required"})
		return
	}
	p := requestPrincipal(r)
	var raw [32]byte
	_, _ = rand.Read(raw[:]) // crypto/rand.Read never returns an error
	key := base64.RawURLEncoding.EncodeToString(raw[:])
	var use store.MachineUse
	ctx := store.WithMachineUse(p.machineContext(r.Context()), &use)
	h.mu.Lock()
	// Order validation and ticket changes with revocation of the issuer.
	if _, err = h.call(ctx, "validate", req); err != nil {
		h.mu.Unlock()
		h.store.RecordMachineUse(ctx, use, false)
		writeError(w, err)
		return
	}
	now := h.now()
	expires := now.Add(2 * time.Minute)
	rotated := false
	for k, t := range h.tickets {
		// A used ticket tracks its socket until disconnect or rotation. Its expiry
		// limits the handshake only, so another Execution's arming must retain it.
		if t.execution == req.ExecutionID || (!t.used && !t.expires.After(now)) {
			delete(h.tickets, k)
			rotated = true
		}
	}
	h.tickets[key] = ticket{principal: p, execution: req.ExecutionID, generation: req.Generation, expires: expires}
	if rotated {
		close(h.ticketChanged)
		h.ticketChanged = make(chan struct{})
	}
	h.mu.Unlock()
	h.store.RecordMachineUse(ctx, use, true)
	scheme := "ws"
	if r.TLS != nil {
		scheme = "wss"
	}
	host := r.Host
	if h.publicURL != nil {
		scheme, host = "wss", h.publicURL.Host
	}
	u := url.URL{Scheme: scheme, Host: host, Path: "/v1/watch"}
	q := u.Query()
	q.Set("execution_id", req.ExecutionID)
	u.RawQuery = q.Encode()
	writeJSON(w, map[string]any{"url": u.String(), "protocols": []string{"iris.wake", key}, "expires_at": expires.UTC().Format(time.RFC3339Nano)})
}
func offered(protocols []string, p string) bool {
	for _, x := range protocols {
		if x == p {
			return true
		}
	}
	return false
}

type watchAdmission struct {
	principal           principal
	protocol, ticketKey string
	use                 store.MachineUse
}

var errWakeCredential = errors.New("valid single-use wake ticket required")

func (h *Hub) admitWatch(r *http.Request, req *store.Request, protocols []string) (watchAdmission, error) {
	a := watchAdmission{principal: requestPrincipal(r), protocol: "iris.v1"}
	var selected ticket
	if a.principal.name != "" && !offered(protocols, a.protocol) {
		return a, &store.Error{Code: "bad_request", Message: "iris.v1 subprotocol required"}
	}
	if a.principal.name == "" && len(r.Header.Values("Authorization")) != 0 {
		return a, errWakeCredential
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if a.principal.name == "" {
		a.protocol = "iris.wake"
		if offered(protocols, a.protocol) {
			now := h.now()
			for _, key := range protocols {
				if candidate, ok := h.tickets[key]; ok && !candidate.used && candidate.execution == req.ExecutionID && candidate.expires.After(now) {
					a.principal, a.ticketKey, selected = candidate.principal, key, candidate
					break
				}
			}
		}
		if a.ticketKey == "" {
			return a, errWakeCredential
		}
		req.Generation = selected.generation
	}
	ctx := store.WithMachineUse(a.principal.machineContext(r.Context()), &a.use)
	if _, err := h.call(ctx, "validate", *req); err != nil {
		return a, err
	}
	if a.ticketKey != "" && !selected.expires.After(h.now()) {
		return a, errWakeCredential
	}
	// Only an authorized actor can consume a ticket or reserve a monitor slot.
	if req.ConsumerID == "iris-watch" && h.monitors[req.ExecutionID] {
		return a, &store.Error{Code: "conflict", Message: "Execution already has a monitor"}
	}
	if a.ticketKey != "" {
		selected.used = true
		h.tickets[a.ticketKey] = selected
	}
	if req.ConsumerID == "iris-watch" {
		h.monitors[req.ExecutionID] = true
	}
	return a, nil
}

func (h *Hub) watch(w http.ResponseWriter, r *http.Request) {
	req, err := decode(w, r)
	req.Limit = boundedPageSize // paging is internal to the socket; never skip a partial page
	if err != nil {
		writeError(w, err)
		return
	}
	protocols := strings.Split(r.Header.Get("Sec-WebSocket-Protocol"), ",")
	for i := range protocols {
		protocols[i] = strings.TrimSpace(protocols[i])
	}
	admission, err := h.admitWatch(r, &req, protocols)
	recorded := false
	defer func() {
		if !recorded {
			h.store.RecordMachineUse(r.Context(), admission.use, false)
		}
	}()
	if err != nil {
		if err == errWakeCredential {
			h.reject(w, r, err.Error())
		} else {
			writeError(w, err)
		}
		return
	}
	p, ticketKey := admission.principal, admission.ticketKey
	if ticketKey != "" {
		h.logPrincipal(r, p)
		defer func() { h.mu.Lock(); delete(h.tickets, ticketKey); h.mu.Unlock() }()
	}
	ctx := p.machineContext(r.Context())
	waiting := false
	if req.ConsumerID == "iris-watch" {
		defer func() { h.mu.Lock(); delete(h.monitors, req.ExecutionID); h.mu.Unlock() }()
		saved, err := h.call(ctx, "monitor_cursor", req)
		if err != nil {
			writeError(w, err)
			return
		}
		if cursor := saved["cursor"].(int64); req.After == 0 {
			req.After = cursor
			waiting = saved["pending"].(int) > 0
		}
	}
	if ticketKey != "" {
		if retry := h.tokenRate(p); retry > 0 {
			rateLimited(w, retry)
			return
		}
	}
	if !h.reserveSocket(w, p) {
		return
	}
	defer h.releaseSocket(p)
	conn, err := h.acceptSocket(w, r, &websocket.AcceptOptions{Subprotocols: []string{admission.protocol}})
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	if !h.trackSocket(r, conn, p) {
		return
	}
	defer h.untrackSocket(conn, p)
	h.store.RecordMachineUse(ctx, admission.use, true)
	recorded = true
	ctx = conn.CloseRead(ctx)
	wakes, release := h.subscribeStreams()
	defer release()
	stream, leave := wakes.follow(store.StreamRead{Principal: p.machinePrincipal(), Execution: req.ExecutionID, Generation: req.Generation})
	defer leave()
	pings := time.NewTicker(h.pingInterval())
	defer pings.Stop()
	for {
		changes, tickets := stream.Changes(), h.ticketChanges()
		if !h.ticketPresent(ticketKey) {
			_ = conn.Close(websocket.StatusPolicyViolation, "wake ticket rotated or revoked")
			return
		}
		pageReq := req
		if pageReq.ConsumerID == "iris-watch" {
			pageReq.ConsumerID = ""
		}
		result, err := h.call(ctx, "events", pageReq)
		if err != nil {
			_ = conn.Close(websocket.StatusPolicyViolation, "Execution stream unavailable")
			return
		}
		high := result["high_water"].(int64)
		send := func(cursor int64, kind string) error {
			frame, _ := json.Marshal(map[string]any{"stream": result["stream"], "cursor": cursor, "kind": kind})
			return h.writeSocket(ctx, conn, frame)
		}
		if waiting {
			// A new monitor skips history, so it fetches what is waiting. Frames never
			// say how much, only that something changed.
			if send(req.After, "reset") != nil {
				return
			}
			waiting = false
		}
		if result["reset"] == true {
			if send(high, "reset") != nil {
				return
			}
			req.After = high
			req.Stream = result["stream"].(string)
		} else {
			events := result["events"].([]map[string]any)
			for _, event := range events {
				cursor := event["cursor"].(int64)
				kind := event["kind"].(string)
				if event["settled"] == true {
					// The cursor must still advance, but this mail has already been seen.
					kind = "inbox_read"
				}
				if send(cursor, kind) != nil {
					return
				}
				req.After = cursor
			}
			if len(events) < boundedPageSize {
				req.After = high
			} else {
				// A full page can leave a backlog even without another commit.
				// Drain it now rather than relying on a timer or transport ping.
				continue
			}

		}
		waitingForChange := true
		for waitingForChange {
			select {
			case <-ctx.Done():
				return
			case <-changes:
				waitingForChange = false
			case <-tickets:
				tickets = h.ticketChanges()
				if !h.ticketPresent(ticketKey) {
					_ = conn.Close(websocket.StatusPolicyViolation, "wake ticket rotated or revoked")
					return
				}
			case <-pings.C:
				if !h.ping(ctx, conn) {
					return
				}
			}
		}
	}
}

const boundedPageSize = 100

func (h *Hub) pingInterval() time.Duration {
	if h.PingInterval > 0 {
		return h.PingInterval
	}
	return 25 * time.Second
}

func (h *Hub) ping(ctx context.Context, conn *websocket.Conn) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if h.pingSocket(ctx, conn) != nil {
		_ = conn.CloseNow()
		return false
	}
	return true
}

func (h *Hub) logger() *log.Logger {
	if h.Log != nil {
		return h.Log
	}
	return log.Default()
}

func (h *Hub) reject(w http.ResponseWriter, r *http.Request, reason string) {
	h.logger().Printf("authentication failed: peer=%q reason=%q", r.RemoteAddr, reason)
	writeError(w, &store.Error{Code: "unauthorized", Message: reason})
}
