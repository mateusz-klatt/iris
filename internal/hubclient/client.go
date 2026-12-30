package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// OmitSessionListsHeader requests a registration reply without peers or claims.
const OmitSessionListsHeader = "Iris-Omit-Session-Lists"

// SessionRequest supplies the body and optional header of POST /v1/sessions.
type SessionRequest struct {
	CommonDir  string `json:"common_dir"`
	Generation int    `json:"generation"`
	// RetryGeneration is the remembered inclusive floor for a generation-zero retry.
	RetryGeneration int `json:"retry_generation,omitempty"`
	// A hook repairing a lost shim reply sends the exact shim record it would replace.
	PriorGeneration        int    `json:"prior_generation,omitempty"`
	PriorExecutionID       string `json:"prior_execution_id,omitempty"`
	PriorShimPredecessorID string `json:"prior_shim_predecessor_id,omitempty"`
	// EndedThrough is the strict floor imposed by the local SessionEnd marker.
	EndedThrough     int    `json:"ended_through,omitempty"`
	Client           string `json:"client"`
	SessionID        string `json:"session_id"`
	Host             string `json:"host"`
	CWD              string `json:"cwd"`
	Worktree         string `json:"worktree"`
	WorktreeID       string `json:"worktree_id"` // device and inode of the root; see gitinfo.Repo
	RemoteURL        string `json:"remote_url"`
	OriginFolder     string `json:"origin_folder,omitempty"` // see gitinfo.Repo
	RootCommit       string `json:"root_commit"`
	Branch           string `json:"branch"`
	ParentSessionID  string `json:"parent_session_id"`
	ClientPID        int    `json:"client_pid"`
	ClientPIDStartMS int64  `json:"client_pid_start_ms"`
	SingleSession    bool   `json:"single_session"`
	Source           string `json:"source"`
	SuccessionProof  bool   `json:"succession_proof,omitempty"`
	SupersedeProcess bool   `json:"supersede_process,omitempty"`
	OmitSessionLists bool   `json:"-"`
}

func (r SessionRequest) omitSessionLists() bool { return r.OmitSessionLists }

// SessionResponse is the registration result.
type SessionResponse struct {
	// HookAncestorGeneration is present on a proven succession from a hookless predecessor.
	HookAncestorGeneration int     `json:"hook_ancestor_generation,omitempty"`
	ExecutionID            string  `json:"execution_id"`
	Generation             int     `json:"generation"`
	Handle                 string  `json:"handle"`
	RepositoryID           string  `json:"repository_id"`
	Agent                  Agent   `json:"agent"`
	SessionID              string  `json:"session_id,omitempty"`
	LeaseMS                int64   `json:"lease_ms"`
	Peers                  []Peer  `json:"peers"`
	Claims                 []Claim `json:"claims"`
	// Resources is empty when the hub knows no name, and from an older hub.
	Resources     []Resource `json:"resources,omitempty"`
	PeersOmitted  int        `json:"peers_omitted,omitempty"`
	ClaimsOmitted int        `json:"claims_omitted,omitempty"`
	Unread        int        `json:"unread"`
	Attention     Attention  `json:"attention"`
	// Capabilities names what the hub accepts beyond version one; see ShellScopeCapable.
	Capabilities []string `json:"capabilities"`
	// Worktree is the Execution's own worktree, as the hub recorded it; an older hub names none.
	Worktree string `json:"worktree,omitempty"`
	// OutsideGit says the Execution belongs to its host's context of sessions outside git, which
	// takes no claim on a path (ADR 034). An older hub never says so.
	OutsideGit bool `json:"outside_git,omitempty"`
	Provenance
}

// Attention is what still needs the session's attention: deliveries that still need a wake, and
// recorded claim-availability events, which stay until retention removes them. Monitored means
// its iris watch beat recently, so the monitor, not a hook, tells it. Identity names the newest
// pending event, and HighWater is the hub's event high-water mark, which a restore takes back
// (ADR 017, decision 4 and its amendments).
type Attention struct {
	Unread    int      `json:"unread"`
	Available int      `json:"available"`
	Monitored bool     `json:"monitored"`
	Identity  Identity `json:"identity"`
	HighWater int64    `json:"high_water"`
}

// Identity is an attention identity. Known says the hub sent the field, as every hub that names
// attention does, null included; a hub from before sends none. Pending says it named an event.
type Identity struct {
	Known   bool
	Pending bool
	Stream  string
	Cursor  int64
}

// UnmarshalJSON is called for null too, so a hub's null is Known and not Pending.
func (i *Identity) UnmarshalJSON(raw []byte) error {
	*i = Identity{Known: true}
	if string(bytes.TrimSpace(raw)) == "null" {
		return nil
	}
	var named struct {
		Stream string `json:"stream"`
		Cursor int64  `json:"cursor"`
	}
	if err := json.Unmarshal(raw, &named); err != nil {
		return err
	}
	i.Pending, i.Stream, i.Cursor = true, named.Stream, named.Cursor
	return nil
}

// Agent is the mailbox named in a session response.
type Agent struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// WakeReason reports a Codex wake blocker or an unknown state.
type WakeReason string

const (
	WakeWaitingForHook WakeReason = "waiting_for_hook"
	WakeLastTurnFailed WakeReason = "last_turn_failed"
	WakeOff            WakeReason = "off"
	WakeEarlierOpen    WakeReason = "earlier_wake_open"
	WakeUnknown        WakeReason = "unknown"
	// WakeReady is sent by the shim to clear a reason without losing the observation.
	WakeReady WakeReason = "ready"
)

// Peer is another agent on the same repository.
type Peer struct {
	Wake     WakeReason `json:"wake,omitempty"`
	Name     string     `json:"name"`
	Client   string     `json:"client"`
	State    string     `json:"state"`
	Worktree string     `json:"worktree"`
	Branch   string     `json:"branch"`
}

// Claim is a live claim returned with the session.
type Claim struct {
	Fence     int64  `json:"fence"`
	Path      string `json:"path"`
	Kind      string `json:"kind"`
	Holder    string `json:"holder"`
	Origin    string `json:"origin"`
	ExpiresAt string `json:"expires_at"`
}

// Resource is a shared resource of the hub, such as a computer for heavy work (ADR 056). One
// without a holder is free.
type Resource struct {
	Name      string `json:"resource"`
	Holder    string `json:"holder,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// TouchRequest is the body of POST /v1/claims/touch.
type TouchRequest struct {
	ExecutionID string   `json:"execution_id"`
	Generation  int      `json:"generation"`
	ToolCallID  string   `json:"tool_call_id"`
	Paths       []string `json:"paths"`
	RenameFrom  string   `json:"rename_from"`
	RenameTo    string   `json:"rename_to"`
}

// TouchResponse is the pre-edit result. Action is allow, deny, ask, or warn.
type TouchResponse struct {
	Action     string     `json:"action"`
	Message    string     `json:"message"`
	Attention  Attention  `json:"attention"`
	Advisories []Advisory `json:"advisories,omitempty"`
}

// ClaimGroup is one checkout's share of a grouped touch (ADR 033): the paths of a tool call that
// lie in that checkout, relative to its worktree, with what the hook read of the checkout.
type ClaimGroup struct {
	Worktree     string `json:"worktree"`
	WorktreeID   string `json:"worktree_id,omitempty"`
	CommonDir    string `json:"common_dir,omitempty"`
	RemoteURL    string `json:"remote_url,omitempty"`
	OriginFolder string `json:"origin_folder,omitempty"`
	RootCommit   string `json:"root_commit,omitempty"`
	// Branch is optional. An older client omits it and the hub records the branch
	// as unknown rather than borrowing another checkout's branch (ADR 037).
	Branch string   `json:"branch,omitempty"`
	Paths  []string `json:"paths"`
}

// TouchFilesRequest is a pre-edit touch whose paths are grouped by the checkout each file lies
// in, so the hub claims every file in its own repository (ADR 033).
type TouchFilesRequest struct {
	ExecutionID string       `json:"execution_id"`
	Generation  int          `json:"generation"`
	ToolCallID  string       `json:"tool_call_id"`
	Groups      []ClaimGroup `json:"groups"`
}

// Client calls the hub. A non-nil HTTP client is used as-is; otherwise defaultClient, whose
// transport drops dead pooled connections, is used and the request context carries the
// deadline.
type Client struct {
	Config Config
	HTTP   *http.Client
}

// RegisterSession calls POST /v1/sessions.
func (c *Client) RegisterSession(ctx context.Context, req SessionRequest) (SessionResponse, error) {
	var resp SessionResponse
	if err := c.post(ctx, "/v1/sessions", req, &resp); err != nil {
		return SessionResponse{}, err
	}
	if resp.ExecutionID == "" {
		return SessionResponse{}, ErrNoExecution
	}
	return resp, nil
}

// RegisterOutsideSession calls POST /v1/sessions/outside for a session outside any git checkout,
// whose request names no checkout (ADR 034). A hub from before that route answers so that
// OlderHub says it.
func (c *Client) RegisterOutsideSession(ctx context.Context, req SessionRequest) (SessionResponse, error) {
	var resp SessionResponse
	if err := c.post(ctx, "/v1/sessions/outside", req, &resp); err != nil {
		return SessionResponse{}, err
	}
	if resp.ExecutionID == "" {
		return SessionResponse{}, ErrNoExecution
	}
	return resp, nil
}

// OlderHub says err is a hub's answer to a route it does not have, and nothing else: not an
// authentication failure, a timeout or any other error.
func OlderHub(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == "not_found" && e.Message == "unknown API route"
}

// Touch calls POST /v1/claims/touch.
func (c *Client) Touch(ctx context.Context, req TouchRequest) (TouchResponse, error) {
	var resp TouchResponse
	if err := c.post(ctx, "/v1/claims/touch", req, &resp); err != nil {
		return TouchResponse{}, err
	}
	if resp.Action == "" {
		return TouchResponse{}, ErrNoAction
	}
	return resp, nil
}

// TouchFiles calls POST /v1/claims/touch/files. Only a hub that names file_claims takes it; an
// older one refuses the route.
func (c *Client) TouchFiles(ctx context.Context, req TouchFilesRequest) (TouchResponse, error) {
	var resp TouchResponse
	if err := c.post(ctx, "/v1/claims/touch/files", req, &resp); err != nil {
		return TouchResponse{}, err
	}
	if resp.Action == "" {
		return TouchResponse{}, ErrNoAction
	}
	return resp, nil
}

// SessionEndRequest supplies the body of POST /v1/sessions/end (ADR 036).
type SessionEndRequest struct {
	Client     string `json:"client"`
	Host       string `json:"host"`
	SessionID  string `json:"session_id"`
	Generation int    `json:"generation"`
}

// SessionEndResponse is the atomic session-end result (ADR 036).
type SessionEndResponse struct {
	Ended       bool   `json:"ended"`
	ExecutionID string `json:"execution_id,omitempty"`
	Generation  int    `json:"generation,omitempty"`
}

// EndSession calls POST /v1/sessions/end. A hub from before ADR 036 answers so that OlderHub
// reports it without allocating any record.
func (c *Client) EndSession(ctx context.Context, req SessionEndRequest) (SessionEndResponse, error) {
	var resp SessionEndResponse
	if err := c.post(ctx, "/v1/sessions/end", req, &resp); err != nil {
		return SessionEndResponse{}, err
	}
	if resp.Ended && (resp.ExecutionID == "" || resp.Generation <= 0) {
		return SessionEndResponse{}, ErrNoExecution
	}
	return resp, nil
}

// EndExecution calls POST /v1/executions/{id}/end.
func (c *Client) EndExecution(ctx context.Context, id string, generation int) error {
	if id == "" {
		return fmt.Errorf("missing execution id")
	}
	path := "/v1/executions/" + url.PathEscape(id) + "/end"
	return c.post(ctx, path, map[string]int{"generation": generation}, nil)
}

// HandOverExecution ends id and hands its unacknowledged mail to the live Execution to, of the
// same host and client: the session's hook's, when an MCP gives up one it had to register.
func (c *Client) HandOverExecution(ctx context.Context, id string, generation int, to string) error {
	path := "/v1/executions/" + url.PathEscape(id) + "/end"
	return c.post(ctx, path, map[string]any{"generation": generation, "hand_over": to}, nil)
}

func (c *Client) post(ctx context.Context, path string, body, dest any) error {
	return c.Do(ctx, http.MethodPost, path, body, dest)
}

// Error preserves the hub's typed failure for binding and liveness decisions.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details"`
	limit   string
	status  int
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// TemporaryFailure reports an HTTP rate limit or server failure.
func (e *Error) TemporaryFailure() bool {
	return e.status == http.StatusTooManyRequests || e.status >= http.StatusInternalServerError
}

// HighestGeneration reads the restore floor from a registration conflict. Keep the JSON
// number intact so fractional values and integers that overflow cannot become proof.
// present distinguishes an old hub's missing field from a malformed answer.
func (e *Error) HighestGeneration() (generation int, valid, present bool) {
	if e.status != 0 && e.status != http.StatusConflict {
		return 0, false, true
	}
	raw, _ := e.Details.(json.RawMessage)
	if len(raw) == 0 {
		return 0, false, false
	}
	var details map[string]json.RawMessage
	if err := json.Unmarshal(raw, &details); err != nil {
		return 0, false, true
	}
	floor, present := details["highest_generation"]
	if !present {
		return 0, false, false
	}
	var value *int
	if err := json.Unmarshal(floor, &value); err != nil || value == nil || *value < 0 {
		return 0, false, true
	}
	return *value, true, true
}

// EndedThroughReason identifies a strict local-end floor refusal in error details.
const EndedThroughReason = "ended_through"

// SupersededProcessReason identifies a refusal because a newer session owns this client process.
const SupersededProcessReason = "superseded_process"

// ExecutionUnavailableReason is a host-bound credential's refusal to act for an Execution that is
// missing at the hub or belongs to another host. A legacy credential is told lost instead.
const ExecutionUnavailableReason = "execution_unavailable"

// EnrollmentCodeReason says that the hub refused an enrollment code. A hub that adds no computers with
// a code answers unauthorized or not_found without it.
const EnrollmentCodeReason = "enrollment_code"

// Reason returns details.reason, or empty when it is absent or malformed.
func (e *Error) Reason() string {
	raw, _ := e.Details.(json.RawMessage)
	var details struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(raw, &details) != nil {
		return ""
	}
	return details.Reason
}

func (e *Error) HasEndedThroughReason() bool {
	return e.Reason() == EndedThroughReason
}

func (e *Error) HasSupersededProcessReason() bool {
	return e.Reason() == SupersededProcessReason
}

// IsEndedThroughRefusal also recognizes an older hub's inclusive refusal below the sent end floor.
func (e *Error) IsEndedThroughRefusal(floor int) bool {
	if e.HasEndedThroughReason() {
		return true
	}
	highest, valid, _ := e.HighestGeneration()
	return valid && highest < floor
}

const (
	// LimitClaim identifies a refusal for exceeding 500 live claims per Execution.
	LimitClaim = "claim_limit"
	// LimitRequestBody identifies a refusal for exceeding the hub's HTTP request body limit.
	LimitRequestBody = "request_body_limit"
	// SkipReasonClaimReserve identifies reconcile paths left unclaimed to preserve edit headroom.
	SkipReasonClaimReserve = "claim_reserve"
	// SkipReasonUnusablePath identifies status paths reconcile skipped because their names cannot be compared or claimed.
	SkipReasonUnusablePath = "unusable_path"
)

// Limit returns the allowlisted limit identifier decoded from details.limit
// while parsing the hub response, or empty when absent, malformed, or unrecognized.
func (e *Error) Limit() string { return e.limit }

func parseTooLargeLimit(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var details struct {
		Limit string `json:"limit"`
	}
	if json.Unmarshal(raw, &details) != nil {
		return ""
	}
	switch details.Limit {
	case LimitClaim, LimitRequestBody:
		return details.Limit
	default:
		return ""
	}
}

// Do issues an authenticated JSON request. Callers keep retry keys stable across retries.
func (c *Client) Do(ctx context.Context, method, path string, body, dest any) error {
	if c == nil || c.Config == nil {
		return fmt.Errorf("hub client is not configured")
	}
	base := strings.TrimRight(c.Config.HubURL(), "/")
	if err := ValidateURL(base); err != nil {
		return err
	}
	token, err := c.Config.Token()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if options, ok := body.(interface{ omitSessionLists() bool }); ok && options.omitSessionLists() {
		req.Header.Set(OmitSessionListsHeader, "true")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	var attempt *attemptTrace
	timings := TimingsFromContext(ctx)
	if timings != nil {
		timings.BeginRequest()
		if !isHedgedClient(c.HTTP) {
			attempt = timings.StartAttempt(1)
			req = req.WithContext(attempt.withTrace(req.Context()))
			timings.SelectWinner(attempt)
		}
	}
	res, err := Exchange(c.HTTP, req)
	if err != nil {
		if attempt != nil {
			attempt.freeze()
		}
		if timings != nil {
			timings.resumeLocal(false)
		}
		return err
	}
	defer func() { _ = res.Body.Close() }()
	// One byte past the limit is read, so a response that does not fit is told apart from one
	// that only ends exactly there.
	if timings != nil {
		timings.beginRead()
	}
	slurp, err := io.ReadAll(io.LimitReader(res.Body, responseLimit+1))
	if timings != nil {
		timings.endRead()
		timings.resumeLocal(err == nil)
	}
	if err != nil {
		// Reading the body also parses a chunked answer's trailers, whose error quotes a
		// malformed trailer line.
		return RequestError(err)
	}
	if len(slurp) > responseLimit {
		return fmt.Errorf("hub %s: %w", path, ErrResponseTooLarge)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var envelope struct {
			Error *struct {
				Code    string          `json:"code"`
				Message string          `json:"message"`
				Details json.RawMessage `json:"details"`
			} `json:"error"`
		}
		if json.Unmarshal(slurp, &envelope) == nil && envelope.Error != nil {
			e := envelope.Error
			var limit string
			if e.Code == "too_large" {
				limit = parseTooLargeLimit(e.Details)
			}
			return &Error{Code: e.Code, Message: e.Message, Details: e.Details, limit: limit, status: res.StatusCode}
		}
		return &StatusError{Path: path, Code: res.StatusCode, Status: StatusLine(res.StatusCode)}
	}
	if dest == nil || len(bytes.TrimSpace(slurp)) == 0 {
		return nil
	}
	if err := json.Unmarshal(slurp, dest); err != nil {
		return fmt.Errorf("hub %s: %w", path, err)
	}
	return nil
}

// responseLimit is the most of a hub response a client reads. The hub keeps its pages under it.
const responseLimit = 1 << 20

// ErrResponseTooLarge is a hub response longer than responseLimit. It is refused whole: a
// response cut short would only fail later as broken JSON, without saying why.
var ErrResponseTooLarge = errors.New("the hub's response is larger than the 1 MiB a client reads")

// StatusError is an error status from the hub, or from a proxy in front of it, that carries no
// hub error envelope: a 502 while the hub restarts, for example. It is typed so a hook can log
// the status code alone.
type StatusError struct {
	Path string
	Code int
	// Status is StatusLine(Code), never the reason phrase that was received.
	Status string
}

func (e *StatusError) Error() string { return "hub " + e.Path + ": " + e.Status }

// StatusLine renders a status code with Go's own phrase for it, such as "502 Bad Gateway",
// or the number alone for a code without one. A received reason phrase is never used:
// net/http keeps it after a valid code even when it holds bytes that are not valid in
// HTTP, so it can carry a URL with credentials that Sanitize would not separate.
func StatusLine(code int) string {
	return strings.TrimSpace(strconv.Itoa(code) + " " + http.StatusText(code))
}

// ErrNoExecution is a session answer that named no Execution.
var ErrNoExecution = errors.New("hub returned no execution id")

// ErrNoAction is a touch answer that named no action.
var ErrNoAction = errors.New("hub returned no action")

// ErrRedirect is a hub answer that tried to send the request elsewhere.
// Its text is fixed. An HTTP client error can wrap it with the original
// request URL, so callers render ErrRedirect itself via RequestError.
var ErrRedirect = errors.New("hub answered with a redirect; Iris does not follow redirects")

// stopRedirects turns a redirect into ErrRedirect before net/http reads Location.
// A malformed Location is quoted by the client before CheckRedirect runs, so
// the status is the boundary, not the header text. A redirect is a status net/http
// follows, 301, 302, 303, 307 or 308, with a Location; any other 3xx, such as
// 304 Not Modified, is an ordinary answer and keeps its status in the diagnostic.
type stopRedirects struct{ base http.RoundTripper }

func (s stopRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := s.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if !redirects(res) {
		return res, nil
	}
	if res.Body != nil {
		_ = res.Body.Close()
	}
	return nil, ErrRedirect
}

func redirects(res *http.Response) bool {
	switch res.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		// net/http treats an empty Location as none and returns the answer.
		return res.Header.Get("Location") != ""
	}
	return false
}

// NoRedirects returns a copy of hc, or of the default client, that refuses every
// redirect. Every hub request carries the bearer token, and Go keeps that header
// across a redirect to the same host, including one from https to http, so only
// the first URL is ever validated (ValidateURL). The hub never redirects an API
// call, so refusing all of them costs nothing. The refusal is in the transport,
// so the client never reaches its redirect handling or parses a Location.
func NoRedirects(hc *http.Client) *http.Client {
	if hc == nil {
		hc = defaultClient
	}
	refusing := *hc
	base := refusing.Transport
	if base == nil {
		// A client with no transport of its own, such as http.DefaultClient, gets the hub
		// transport, which keeps no connection alive (newTransport).
		base = defaultClient.Transport
	}
	refusing.Transport = stopRedirects{base: base}
	return &refusing
}

// RequestError renders a non-nil error from a client made by NoRedirects with
// fixed text: ErrRedirect when it wraps the transport's refusal, and a
// TransportError otherwise. The HTTP client's own text, which quotes the request
// URL and any malformed status or header line, is never shown. The websocket
// handshakes use it too, because they go through the same transport.
func RequestError(err error) error {
	if errors.Is(err, ErrRedirect) {
		return ErrRedirect
	}
	return &TransportError{cause: err}
}

// TransportError is a request that got no usable HTTP response: the connection
// failed or timed out, or the answer was not valid HTTP. Its text is fixed,
// because net/http quotes a malformed status or header line in its error, and a
// Location in that line can carry a user name and password. Unwrap keeps the
// cause for errors.Is and errors.As; the cause's own text is never rendered here.
type TransportError struct{ cause error }

func (e *TransportError) Error() string {
	var timeout interface{ Timeout() bool }
	if errors.As(e.cause, &timeout) && timeout.Timeout() {
		return "hub request timed out"
	}
	return "hub unreachable, or its answer was not valid HTTP"
}

func (e *TransportError) Unwrap() error { return e.cause }

// Exchange sends req through a client that refuses redirects. Its errors are
// ErrRedirect or a TransportError, both fixed text.
func Exchange(hc *http.Client, req *http.Request) (*http.Response, error) {
	res, err := NoRedirects(hc).Do(req)
	if err != nil {
		return nil, RequestError(err)
	}
	return res, nil
}

// ValidateURL accepts https, and http only for the literal hosts 127.0.0.1 and ::1.
// localhost is refused: it is not literally loopback. A user name or password in the
// URL is refused. The error names that problem and at most the host: the input is not
// quoted, because a parse failure would otherwise repeat the credentials.
func ValidateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		// The parse error quotes the input, including a bad escape in the userinfo.
		return errors.New("hub url is not valid")
	}
	// https:user:password@host has no authority: the credentials sit in Opaque and User is nil.
	if u.Opaque != "" {
		return errors.New("hub url is not valid")
	}
	if u.User != nil {
		if host := u.Hostname(); host != "" {
			return fmt.Errorf("hub url must not contain credentials (host %s)", host)
		}
		return errors.New("hub url must not contain credentials")
	}
	switch u.Scheme {
	case "https":
		if u.Host == "" {
			return fmt.Errorf("hub url has no host")
		}
		return nil
	case "http":
		switch u.Hostname() {
		case "127.0.0.1", "::1":
			return nil
		default:
			return fmt.Errorf("refusing cleartext hub host %q", u.Hostname())
		}
	default:
		return fmt.Errorf("unsupported hub scheme %q", u.Scheme)
	}
}

// CheckRequest identifies a worktree without creating an Execution or taking claims.
type CheckRequest struct {
	CommonDir    string   `json:"common_dir"`
	Host         string   `json:"host"`
	Worktree     string   `json:"worktree"`
	WorktreeID   string   `json:"worktree_id"`
	RemoteURL    string   `json:"remote_url"`
	OriginFolder string   `json:"origin_folder,omitempty"`
	RootCommit   string   `json:"root_commit"`
	Branch       string   `json:"branch,omitempty"` // the guard's local observation, used only as a hint
	Paths        []string `json:"paths"`
}

// Advisory is an exempt automatic overlap. An older guard has no field for it
// and ignores it. A real conflict stays in Message, so ignoring this cannot
// allow a refusal (ADR 037).
type Advisory struct {
	Path         string `json:"path"`
	Holder       string `json:"holder"`
	Worktree     string `json:"worktree"`
	Branch       string `json:"branch"`
	RepositoryID string `json:"repository_id"`
	Fence        int64  `json:"fence"`
}

type CheckResponse struct {
	Message   string  `json:"message"`
	Conflicts []Claim `json:"conflicts"`
	// ConflictCount is how many conflicts the hub found. Nil means a hub from
	// before the list was capped, and the caller uses len(Conflicts).
	ConflictCount *int `json:"conflict_count,omitempty"`
	// ConflictsTruncated is true when Conflicts is shorter than ConflictCount.
	ConflictsTruncated bool `json:"conflicts_truncated,omitempty"`
	// Advisories reports exempt automatic overlaps independently of real conflicts.
	Advisories []Advisory `json:"advisories,omitempty"`
	// AdvisoryCount is how many advisories the hub found. Nil means there were none, or a hub
	// from before the field, which sets only AdvisoriesTruncated when it cut the list.
	AdvisoryCount *int `json:"advisory_count,omitempty"`
	// AdvisoriesTruncated is true when Advisories is not the whole list.
	AdvisoriesTruncated bool `json:"advisories_truncated,omitempty"`
	// CasePolicy is the repository's case policy, folded or sensitive (ADR 003).
	CasePolicy string `json:"case_policy,omitempty"`
	// ClaimAutoScope is repository or worktree (ADR 037). Empty when a hub from
	// before that decision omits the field; doctor then says the scope is unknown.
	ClaimAutoScope string `json:"claim_auto_scope,omitempty"`
	// Attention is in every successful shell reconcile answer from a hub that names attention,
	// and nil from one before it (ADR 017, decision 6).
	Attention *Attention `json:"attention,omitempty"`
	// Skipped is how many changed paths a shell reconcile left unclaimed.
	Skipped int `json:"skipped,omitempty"`
	// SkipReason names why a shell reconcile left changed paths unclaimed.
	SkipReason string `json:"skip_reason,omitempty"`
	// UncheckedPaths names paths the hub could not compare, capped at 100.
	UncheckedPaths []string `json:"unchecked_paths,omitempty"`
	// UncheckedCount is how many paths could not be compared. Nil means the field
	// was omitted, and the caller uses len(UncheckedPaths).
	UncheckedCount *int `json:"unchecked_count,omitempty"`
	// UncheckedTruncated is true when UncheckedPaths is shorter than UncheckedCount.
	UncheckedTruncated bool `json:"unchecked_truncated,omitempty"`
}

// TotalUnchecked returns how many paths the hub could not compare, preferring
// UncheckedCount over len(UncheckedPaths) when larger.
func (r CheckResponse) TotalUnchecked() int {
	if r.UncheckedCount != nil && *r.UncheckedCount > len(r.UncheckedPaths) {
		return *r.UncheckedCount
	}
	return len(r.UncheckedPaths)
}

// AllowlistedSkipReason returns the allowlisted skip reason for a shell reconcile that left
// paths unclaimed, or "" when SkipReason is absent or unrecognized.
func (r CheckResponse) AllowlistedSkipReason() string {
	switch r.SkipReason {
	case SkipReasonClaimReserve:
		return SkipReasonClaimReserve
	default:
		return ""
	}
}

func (c *Client) CheckPaths(ctx context.Context, req CheckRequest) (CheckResponse, error) {
	var out CheckResponse
	err := c.post(ctx, "/v1/guard/check", req, &out)
	return out, err
}

// ReconcileRequest carries an observed porcelain snapshot, never shell instructions.
type ReconcileRequest struct {
	ExecutionID string            `json:"execution_id"`
	Generation  int               `json:"generation"`
	Kind        string            `json:"kind"` // before records a baseline; after compares and records it.
	Status      map[string]string `json:"status"`
	// The checkout the status was taken in. A hub that names file_claims attributes nothing from a
	// checkout that is not the Execution's (ADR 033); an older hub ignores these.
	Worktree   string `json:"worktree,omitempty"`
	WorktreeID string `json:"worktree_id,omitempty"`
	RemoteURL  string `json:"remote_url,omitempty"`
	RootCommit string `json:"root_commit,omitempty"`
	// Branch is the one that checkout had when the status was taken. Without it the hub records
	// the branch of the session's automatic claims there as unknown (#754).
	Branch string `json:"branch,omitempty"`
	// StagedVerified and StagedChanged carry ADR 054 working-tree verification on after
	// snapshots when HEAD moved. Omitted when false/empty so older wire bytes stay identical.
	StagedVerified bool     `json:"staged_verified,omitempty"`
	StagedChanged  []string `json:"staged_changed,omitempty"`
}

// The two reconcile routes. A request to either is sent once; see sentOnce.
const (
	reconcilePath = "/v1/shell/reconcile"
	scopedPath    = "/v1/shell/scoped"
)

func (c *Client) Reconcile(ctx context.Context, req ReconcileRequest) (CheckResponse, error) {
	var out CheckResponse
	err := c.post(once(ctx), reconcilePath, req, &out)
	return out, err
}

// ShellSessionRequest names the session instead of an Execution. The hub registers it, with
// the remembered generation as its recovery proof, and reconciles in the same transaction, so
// a shell hook makes one round trip, not two. A hub from before this answers it with an error.
type ShellSessionRequest struct {
	SessionRequest
	Kind           string            `json:"kind"`
	Status         map[string]string `json:"status"`
	StagedVerified bool              `json:"staged_verified,omitempty"`
	StagedChanged  []string          `json:"staged_changed,omitempty"`
}

// ShellResponse is a reconcile result with the Execution the session registered as, which the
// hook remembers as its next proof.
type ShellResponse struct {
	CheckResponse
	Session SessionResponse `json:"session"`
}

func (c *Client) ReconcileSession(ctx context.Context, req ShellSessionRequest) (ShellResponse, error) {
	var out ShellResponse
	err := c.post(once(ctx), reconcilePath, req, &out)
	return out, err
}

// ShellScopeCapable is whether a registration answer names shell_scope: that hub takes reduced
// snapshots on POST /v1/shell/scoped (ADR 018).
func ShellScopeCapable(capabilities []string) bool {
	return slices.Contains(capabilities, "shell_scope")
}

// FileClaimsCapable is whether a registration answer names file_claims: that hub takes a grouped
// touch on POST /v1/claims/touch/files (ADR 033).
func FileClaimsCapable(capabilities []string) bool {
	return slices.Contains(capabilities, "file_claims")
}

// BatchClaimsCapable is whether a registration answer names batch_claims: that hub takes
// multi-path explicit claims on POST /v1/claims/batch (ADR 043).
func BatchClaimsCapable(capabilities []string) bool {
	return slices.Contains(capabilities, "batch_claims")
}

// Scope is what a reduced snapshot did not look into: its status ran with
// --ignore-submodules=dirty, and Submodules are the gitlink paths of the index it read, in byte
// order. The hub takes at most 500, and refuses a request past its body limit as too_large, so a
// worktree with very many long submodule paths gets no reduced snapshot.
type Scope struct {
	Mode       string   `json:"mode"`
	Submodules []string `json:"submodules"`
}

// ScopedRequest is a reduced snapshot for an Execution.
type ScopedRequest struct {
	ReconcileRequest
	Scope Scope `json:"scope"`
}

// ScopedSessionRequest is a reduced snapshot that names its session, as ShellSessionRequest does.
type ScopedSessionRequest struct {
	ShellSessionRequest
	Scope Scope `json:"scope"`
}

// ReconcileScoped sends a reduced snapshot for an Execution. A hub from before the route answers
// not_found, so it never reads the snapshot as a full one.
func (c *Client) ReconcileScoped(ctx context.Context, req ScopedRequest) (CheckResponse, error) {
	var out CheckResponse
	err := c.post(once(ctx), scopedPath, req, &out)
	return out, err
}

// ReconcileScopedSession is ReconcileScoped in the one-call form.
func (c *Client) ReconcileScopedSession(ctx context.Context, req ScopedSessionRequest) (ShellResponse, error) {
	var out ShellResponse
	err := c.post(once(ctx), scopedPath, req, &out)
	return out, err
}

// IsCode reports whether err is a hub error with this code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}
