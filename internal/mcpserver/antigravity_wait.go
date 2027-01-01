package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// AntigravityWaitTool is the Antigravity-only read-only MCP tool that waits for new Iris attention.
const AntigravityWaitTool = hook.AntigravityWaitTool

var (
	claimAntigravityWaitWake = hook.ClaimAntigravityWaitWake
	publishAntigravityWaiter = hook.PublishAntigravityWaiter
	errWaitOwnerUnverified   = errors.New("could not verify the replacement for the running Antigravity wait")
)

const (
	defaultAntigravityWaitTimeout  = 4 * time.Hour
	defaultAntigravityWaitRecovery = 150 * time.Second
	defaultAntigravityWaitRPC      = 10 * time.Second
	defaultAntigravityWaitCheck    = 5 * time.Second
	defaultAntigravityBackoffBase  = time.Second
	defaultAntigravityBackoffMax   = 15 * time.Second
)

// AntigravityWaitConfig configures the optional Antigravity-only wait_for_attention MCP tool.
type AntigravityWaitConfig struct {
	ConfigDir     string
	Ancestor      func() (proc.Ancestor, error)
	Sessions      *hook.Sessions
	Timeout       time.Duration
	RecoveryGrace time.Duration
	RPCTimeout    time.Duration
	CheckInterval time.Duration
	BackoffBase   time.Duration
	BackoffMax    time.Duration
	Now           func() time.Time
	SelfPID       func() int
	Lookup        func(int) (proc.Snapshot, bool)
}

// WithAntigravityWait enables the Antigravity-only read-only wait_for_attention tool on the MCP
// server. Other clients must not pass this option.
func WithAntigravityWait(cfg AntigravityWaitConfig) Option {
	return func(o *options) { o.antigravityWait = newAntigravityWaiter(cfg) }
}

type antigravityWaiter struct {
	cfg AntigravityWaitConfig

	setupMu      sync.Mutex
	mu           sync.Mutex
	activeSeq    uint64
	activeCancel context.CancelFunc
	activeOwner  hook.AntigravityWaiterOwner
	lastWoken    map[string]antigravityWake // guarded by setupMu
}

type antigravityWake struct {
	identity hubclient.Identity
	seq      uint64
}

func newAntigravityWaiter(cfg AntigravityWaitConfig) *antigravityWaiter {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultAntigravityWaitTimeout
	}
	if cfg.RecoveryGrace <= 0 {
		cfg.RecoveryGrace = defaultAntigravityWaitRecovery
	}
	if cfg.RPCTimeout <= 0 {
		cfg.RPCTimeout = defaultAntigravityWaitRPC
	}
	if cfg.CheckInterval <= 0 {
		cfg.CheckInterval = defaultAntigravityWaitCheck
	}
	if cfg.BackoffBase <= 0 {
		cfg.BackoffBase = defaultAntigravityBackoffBase
	}
	if cfg.BackoffMax <= 0 {
		cfg.BackoffMax = defaultAntigravityBackoffMax
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.SelfPID == nil {
		cfg.SelfPID = os.Getpid
	}
	if cfg.Lookup == nil {
		cfg.Lookup = proc.Lookup
	}
	return &antigravityWaiter{
		cfg:       cfg,
		lastWoken: map[string]antigravityWake{},
	}
}

func (w *antigravityWaiter) incumbent() (hook.AntigravityWaiterOwner, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.activeOwner, w.activeCancel != nil
}

func (w *antigravityWaiter) isActive(seq uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.activeSeq == seq
}

func (w *antigravityWaiter) activate(cancel context.CancelFunc, owner hook.AntigravityWaiterOwner) (uint64, context.CancelFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	prev := w.activeCancel
	w.activeSeq++
	w.activeCancel = cancel
	w.activeOwner = owner
	return w.activeSeq, prev
}

func (w *antigravityWaiter) deactivate(seq uint64, owner hook.AntigravityWaiterOwner) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activeSeq == seq {
		w.activeCancel = nil
		w.activeOwner = hook.AntigravityWaiterOwner{}
		return true
	}
	return w.activeOwner.WaitID != owner.WaitID
}

type waitAttentionRead struct {
	Attention hubclient.Attention `json:"attention"`
	Stream    string              `json:"stream"`
	HighWater int64               `json:"high_water"`
}

type waitFrame struct {
	Stream string `json:"stream"`
	Cursor int64  `json:"cursor"`
	Kind   string `json:"kind"`
}

func waitStoppedResult() map[string]any {
	return map[string]any{
		"attention": false,
		"stopped":   true,
		"message":   "Iris wait stopped because this conversation was superseded or MCP wake was turned off.",
	}
}

func waitDuplicateResult() map[string]any {
	return map[string]any{
		"attention": false,
		"duplicate": true,
		"message":   "Another Iris MCP waiting tool is already active for this conversation.",
	}
}

func waitNotRootResult() map[string]any {
	return map[string]any{
		"attention": false,
		"stopped":   true,
		"message":   "Iris attention wait belongs to this process's active root conversation.",
	}
}

func waitTimedOutResult() map[string]any {
	return map[string]any{
		"attention": false,
		"timed_out": true,
		"message":   "Iris wait reached its time limit with no new attention. Call wait_for_attention again to keep watching.",
	}
}

func (w *antigravityWaiter) contextResult(parentCtx, waitCtx context.Context) (any, error) {
	if parentCtx.Err() != nil {
		return nil, parentCtx.Err()
	}
	if waitCtx.Err() != nil {
		return waitTimedOutResult(), nil
	}
	return waitStoppedResult(), nil
}

func permanentWaitError(err error) bool {
	return hubclient.IsCode(err, "client_mismatch") ||
		hubclient.IsCode(err, "unauthorized") ||
		hubclient.IsCode(err, "bad_request")
}

// confirmedHubLoss reports whether a reachable hub confirmed that this session's Execution is
// gone and no replacement Execution is bound yet. Once a Resolver has observed a loss, it wraps
// subsequent transport or 5xx retry failures in *binding.LostError; those offline retries must
// keep waiting for hub reachability instead of consuming RecoveryGrace while hooks cannot reach
// the hub to reattach.
func confirmedHubLoss(err error) bool {
	if !binding.IsCode(err, "lost") {
		return false
	}
	var lostErr *binding.LostError
	if errors.As(err, &lostErr) {
		return binding.IsCode(lostErr.Cause, "lost") || binding.IsCode(lostErr.Cause, "unbound")
	}
	return true
}

func (w *antigravityWaiter) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type resolvedAntigravityOwner struct {
	owner           hook.AntigravityWaiterOwner
	published       hook.AntigravityWaiterOwner
	anc             proc.Ancestor
	hasAnc          bool
	duplicate       bool
	reusedIncumbent bool
	cleanup         func()
}

func (w *antigravityWaiter) resolveOwner(meta mcp.Meta, prev hook.AntigravityWaiterOwner, hasPrev bool) (resolvedAntigravityOwner, error) {
	convID, _ := meta["antigravity.google/conversation_id"].(string)
	res := resolvedAntigravityOwner{
		owner:   hook.AntigravityWaiterOwner{SessionID: convID},
		cleanup: func() {},
	}
	if w.cfg.ConfigDir == "" {
		return res, nil
	}
	if w.cfg.Ancestor != nil {
		if a, err := w.cfg.Ancestor(); err == nil && a.PID > 0 && a.StartMS > 0 && proc.SingleSession(a, "antigravity") {
			res.anc, res.hasAnc = a, true
			if convID == "" {
				convID, _ = hook.ReadAntigravitySession(w.cfg.ConfigDir, res.anc.PID, res.anc.StartMS, w.cfg.Lookup)
			}
		}
	}
	res.owner.SessionID = convID
	hasPublishedWait := hasPrev && prev.WaitID != ""
	if convID == "" {
		if hasPublishedWait {
			return res, errWaitOwnerUnverified
		}
		return res, nil
	}
	// The returning wait owns the woken marker until its cleanup finishes, even if its
	// original publication failed. Publishing again could overwrite the marker before Stop
	// can re-arm the wait.
	if wake, ok := w.lastWoken[convID]; hasPrev && ok && w.isActive(wake.seq) {
		res.duplicate = true
		return res, nil
	}
	snap, ok := w.cfg.Lookup(w.cfg.SelfPID())
	// With incomplete identity we might overwrite the incumbent's conversation record
	// without being able to reuse its WaitID.
	if hasPublishedWait && (!ok || prev.AgyPID != res.anc.PID || prev.AgyStartMS != res.anc.StartMS ||
		prev.MCPPID != snap.PID || prev.MCPStartMS != snap.StartMS) {
		return res, errWaitOwnerUnverified
	}
	if !ok {
		return res, nil
	}
	res.reusedIncumbent = hasPublishedWait && prev.SessionID == convID
	waitID := prev.WaitID
	if !res.reusedIncumbent {
		waitID = binding.Key()
	}
	res.owner = hook.AntigravityWaiterOwner{
		AgyPID:     res.anc.PID,
		AgyStartMS: res.anc.StartMS,
		MCPPID:     snap.PID,
		MCPStartMS: snap.StartMS,
		SessionID:  convID,
		WaitID:     waitID,
	}
	already, err := publishAntigravityWaiter(w.cfg.ConfigDir, res.owner, w.cfg.Lookup)
	if err != nil {
		return res, err
	}
	if already {
		res.duplicate = true
		return res, nil
	}
	res.published = res.owner
	owner := res.owner
	res.cleanup = func() { _ = hook.ClearAntigravityWaiter(w.cfg.ConfigDir, owner) }
	return res, nil
}

func (w *antigravityWaiter) wakeDisabled() bool {
	return w.cfg.ConfigDir != "" && !hook.AntigravityMCPWakeEnabled(w.cfg.ConfigDir)
}

// clientGone reports whether nobody can get the answer of a wait any more. The MCP server stops when its
// parent does, but it lets a running call finish first, and standard input stays open as long as any other
// process holds the pipe. agy itself is checked as well, because a launcher between the two can outlive it.
func (w *antigravityWaiter) clientGone(resolver *binding.Resolver, anc proc.Ancestor, hasAnc bool) bool {
	if resolver.ParentAlive != nil && !resolver.ParentAlive() {
		return true
	}
	if !hasAnc {
		return false
	}
	now, ok := w.cfg.Lookup(anc.PID)
	return !ok || now.StartMS != anc.StartMS
}

// sessionSuperseded reports whether /clear moved this agy process to a newer conversation.
// Unlike wakeDisabled, a superseded waiter stays quiet rather than returning early while idle,
// because agy 1.6.4 reuses the MCP process across /clear without cancelling the old request and
// resolving that old request while idle would wake the new conversation; the new conversation's
// own wait_for_attention call cancels this waiter inside an active turn via activate().
func (w *antigravityWaiter) sessionSuperseded(convID string, anc proc.Ancestor, hasAnc bool) bool {
	if w.cfg.ConfigDir == "" || !hasAnc || convID == "" {
		return false
	}
	cur, _ := hook.ReadAntigravitySession(w.cfg.ConfigDir, anc.PID, anc.StartMS, w.cfg.Lookup)
	return cur != "" && cur != convID
}

func (w *antigravityWaiter) isNonRoot(meta mcp.Meta) bool {
	convID, _ := meta["antigravity.google/conversation_id"].(string)
	if convID == "" || w.cfg.ConfigDir == "" || w.cfg.Ancestor == nil {
		return false
	}
	a, err := w.cfg.Ancestor()
	if err != nil || a.PID <= 0 || a.StartMS <= 0 || !proc.SingleSession(a, "antigravity") {
		return false
	}
	cur, _ := hook.ReadAntigravitySession(w.cfg.ConfigDir, a.PID, a.StartMS, w.cfg.Lookup)
	return cur != "" && cur != convID
}

func (w *antigravityWaiter) Wait(ctx context.Context, resolver *binding.Resolver, execution string, meta mcp.Meta) (any, error) {
	waitCtx, waitCancel := context.WithTimeout(ctx, w.cfg.Timeout)
	defer waitCancel()

	runCtx, runCancel := context.WithCancel(waitCtx)
	w.setupMu.Lock()
	if runCtx.Err() != nil {
		w.setupMu.Unlock()
		runCancel()
		return w.contextResult(ctx, waitCtx)
	}
	if w.isNonRoot(meta) {
		w.setupMu.Unlock()
		runCancel()
		return waitNotRootResult(), nil
	}
	prevOwner, hasIncumbent := w.incumbent()
	res, publishErr := w.resolveOwner(meta, prevOwner, hasIncumbent)
	if res.duplicate {
		notRoot := w.isNonRoot(meta)
		w.setupMu.Unlock()
		runCancel()
		if notRoot {
			return waitNotRootResult(), nil
		}
		return waitDuplicateResult(), nil
	}
	if runCtx.Err() != nil {
		if !res.reusedIncumbent {
			res.cleanup()
		}
		w.setupMu.Unlock()
		runCancel()
		return w.contextResult(ctx, waitCtx)
	}
	if publishErr != nil && hasIncumbent {
		w.setupMu.Unlock()
		runCancel()
		return nil, publishErr
	}
	owner, anc, hasAnc := res.owner, res.anc, res.hasAnc
	seq, prevCancel := w.activate(runCancel, res.published)
	w.setupMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	defer func() {
		runCancel()
		w.setupMu.Lock()
		if w.deactivate(seq, res.published) {
			res.cleanup()
		}
		w.setupMu.Unlock()
	}()

	var (
		currentExec string
		stream      string
		cursor      int64
		lostSince   time.Time
		delay       = w.cfg.BackoffBase
	)

	handleTransient := func(err error) (bool, error) {
		if permanentWaitError(err) {
			return true, err
		}
		if confirmedHubLoss(err) && !w.sessionSuperseded(owner.SessionID, anc, hasAnc) {
			if lostSince.IsZero() {
				lostSince = w.cfg.Now()
			}
			if !w.cfg.Now().Before(lostSince.Add(w.cfg.RecoveryGrace)) {
				return true, err
			}
		} else {
			lostSince = time.Time{}
		}
		return false, nil
	}

	retrySleep := func() bool {
		if !w.sleep(runCtx, delay) {
			return false
		}
		delay = min(delay*2, w.cfg.BackoffMax)
		return true
	}

	for {
		if w.wakeDisabled() {
			return waitStoppedResult(), nil
		}
		if runCtx.Err() != nil {
			return w.contextResult(ctx, waitCtx)
		}
		if w.clientGone(resolver, anc, hasAnc) {
			return waitStoppedResult(), nil
		}
		if currentExec != "" && !resolver.Lost() {
			hbCtx, hbCancel := context.WithTimeout(runCtx, w.cfg.RPCTimeout)
			_ = resolver.Heartbeat(hbCtx, "shim")
			hbCancel()
		}
		resolveCtx, resolveCancel := context.WithTimeout(runCtx, w.cfg.RPCTimeout)
		b, _, err := resolver.ResolveCall(resolveCtx, execution, "", "")
		resolveCancel()
		if err != nil {
			if stop, stopErr := handleTransient(err); stop {
				return nil, stopErr
			}
			if !retrySleep() {
				return w.contextResult(ctx, waitCtx)
			}
			continue
		}
		lostSince = time.Time{}
		if b.ExecutionID != currentExec {
			currentExec, stream, cursor = b.ExecutionID, "", 0
		}

		msg, wake, retryPending, err := w.pollAttention(runCtx, resolver.Hub, b, seq, owner, anc, hasAnc, &stream, &cursor)
		if err != nil {
			if stop, stopErr := handleTransient(err); stop {
				return nil, stopErr
			}
			if !retrySleep() {
				return w.contextResult(ctx, waitCtx)
			}
			continue
		}
		if wake {
			return map[string]any{"attention": true, "message": msg}, nil
		}

		openedAt := w.cfg.Now()
		res, done, err := w.watchStream(runCtx, resolver, b, seq, owner, anc, hasAnc, &stream, &cursor, retryPending)
		if done {
			return res, nil
		}
		if err != nil && permanentWaitError(err) {
			return nil, err
		}
		if !openedAt.IsZero() && w.cfg.Now().Sub(openedAt) >= w.cfg.BackoffMax {
			delay = w.cfg.BackoffBase
		}
		if runCtx.Err() != nil {
			return w.contextResult(ctx, waitCtx)
		}
		if w.wakeDisabled() {
			return waitStoppedResult(), nil
		}
		if !retrySleep() {
			return w.contextResult(ctx, waitCtx)
		}
	}
}

func (w *antigravityWaiter) readAttention(ctx context.Context, hub *hubclient.Client, b binding.Bound, after int64, stream string) (waitAttentionRead, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, w.cfg.RPCTimeout)
	defer cancel()
	q := url.Values{
		"execution_id": {b.ExecutionID},
		"generation":   {strconv.Itoa(b.Generation)},
		"after":        {strconv.FormatInt(after, 10)},
		"stream":       {stream},
		"limit":        {"1"},
		"attention":    {"1"},
	}
	var out waitAttentionRead
	if err := hub.Do(rpcCtx, http.MethodGet, "/v1/events?"+q.Encode(), nil, &out); err != nil {
		return waitAttentionRead{}, err
	}
	return out, nil
}

func (w *antigravityWaiter) pollAttention(
	ctx context.Context,
	hub *hubclient.Client,
	b binding.Bound,
	seq uint64,
	owner hook.AntigravityWaiterOwner,
	anc proc.Ancestor,
	hasAnc bool,
	stream *string,
	cursor *int64,
) (msg string, wake, retry bool, err error) {
	read, err := w.readAttention(ctx, hub, b, *cursor, *stream)
	if err != nil {
		return "", false, false, err
	}
	*stream, *cursor = read.Stream, read.HighWater
	if w.sessionSuperseded(owner.SessionID, anc, hasAnc) {
		return "", false, false, nil
	}
	msg, wake, retry = w.checkAttention(ctx, seq, owner, b.ExecutionID, read)
	return msg, wake, retry, nil
}

func (w *antigravityWaiter) checkAttention(ctx context.Context, seq uint64, owner hook.AntigravityWaiterOwner, execID string, read waitAttentionRead) (msg string, wake, retry bool) {
	id := read.Attention.Identity
	if !id.Known || !id.Pending || read.Stream == "" || read.HighWater < 0 || id.Stream != read.Stream || id.Cursor <= 0 || id.Cursor > read.HighWater {
		return "", false, false
	}
	convID := owner.SessionID
	if w.cfg.Sessions != nil && convID != "" {
		if told, err := w.cfg.Sessions.Told("antigravity", convID); err == nil &&
			told.Identity.Pending && told.Identity.Stream == id.Stream &&
			told.Identity.Cursor <= read.HighWater && id.Cursor <= told.Identity.Cursor {
			return "", false, false
		}
	}
	w.setupMu.Lock()
	defer w.setupMu.Unlock()
	if ctx.Err() != nil || !w.isActive(seq) {
		return "", false, false
	}
	key := cmp.Or(convID, execID)
	prev := w.lastWoken[key].identity
	if prev.Pending && prev.Stream == id.Stream && prev.Cursor <= read.HighWater && id.Cursor <= prev.Cursor {
		return "", false, false
	}
	if w.cfg.ConfigDir != "" && convID != "" && owner.WaitID != "" {
		claimed, err := claimAntigravityWaitWake(ctx, w.cfg.ConfigDir, owner, id.Stream, id.Cursor, read.HighWater, w.cfg.Lookup)
		if err != nil {
			return "", false, true
		}
		if !claimed {
			return "", false, false
		}
	}
	w.lastWoken[key] = antigravityWake{identity: id, seq: seq}
	return attentionMessage(read.Attention), true, false
}

func attentionMessage(att hubclient.Attention) string {
	switch {
	case att.Unread > 0 && att.Available > 0:
		return "Iris: new mail and a freed claim are waiting. Use the inbox and claims tools."
	case att.Unread > 0:
		return "Iris: new mail is waiting. Use the inbox tool."
	default:
		return "Iris: a freed claim is waiting. Use the claims tool."
	}
}

func dialWaitWS(ctx context.Context, hub *hubclient.Client, b binding.Bound, after int64, stream string) (*websocket.Conn, error) {
	base := strings.TrimRight(hub.Config.HubURL(), "/")
	if err := hubclient.ValidateURL(base); err != nil {
		return nil, err
	}
	token, err := hub.Config.Token()
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(base) // ValidateURL already parsed base.
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/watch"
	u.RawPath = ""
	u.RawQuery = url.Values{
		"execution_id": {b.ExecutionID},
		"generation":   {strconv.Itoa(b.Generation)},
		"after":        {strconv.FormatInt(after, 10)},
		"stream":       {stream},
	}.Encode()
	headers := http.Header{}
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(dialCtx, u.String(), &websocket.DialOptions{
		HTTPClient:   hubclient.NoRedirects(hub.HTTP),
		HTTPHeader:   headers,
		Subprotocols: []string{"iris.v1"},
	})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return nil, &hubclient.Error{Code: "unauthorized", Message: "the hub rejected the wake stream's token"}
		}
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, &hubclient.StatusError{Path: "/v1/watch", Code: resp.StatusCode, Status: hubclient.StatusLine(resp.StatusCode)}
		}
		return nil, hubclient.RequestError(err)
	}
	conn.SetReadLimit(4 << 10)
	return conn, nil
}

func (w *antigravityWaiter) watchStream(
	ctx context.Context,
	resolver *binding.Resolver,
	b binding.Bound,
	seq uint64,
	owner hook.AntigravityWaiterOwner,
	anc proc.Ancestor,
	hasAnc bool,
	stream *string,
	cursor *int64,
	retryPending bool,
) (any, bool, error) {
	conn, err := dialWaitWS(ctx, resolver.Hub, b, *cursor, *stream)
	if err != nil {
		return nil, false, err
	}
	readCtx, stop := context.WithCancel(ctx)
	frames := make(chan waitFrame)
	fail := make(chan error, 1)
	readerDone := make(chan struct{})
	defer func() {
		stop()
		_ = conn.CloseNow()
		<-readerDone
	}()
	go func() {
		defer close(readerDone)
		for {
			_, raw, rerr := conn.Read(readCtx)
			if rerr != nil {
				fail <- rerr
				return
			}
			var f waitFrame
			if uerr := json.Unmarshal(raw, &f); uerr != nil {
				fail <- uerr
				return
			}
			select {
			case frames <- f:
			case <-readCtx.Done():
				return
			}
		}
	}()

	tick := time.NewTicker(w.cfg.CheckInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, false, nil
		case rerr := <-fail:
			return nil, false, rerr
		case <-tick.C:
			if w.wakeDisabled() || w.clientGone(resolver, anc, hasAnc) {
				return waitStoppedResult(), true, nil
			}
			if resolver.Lost() || resolver.Rebound(b) {
				return nil, false, nil
			}
			if retryPending {
				msg, wake, retry, aerr := w.pollAttention(ctx, resolver.Hub, b, seq, owner, anc, hasAnc, stream, cursor)
				if aerr != nil {
					return nil, false, aerr
				}
				if wake {
					return map[string]any{"attention": true, "message": msg}, true, nil
				}
				retryPending = retry
			}
		case f := <-frames:
			if f.Kind != "inbox_changed" && f.Kind != "claim_available" && f.Kind != "reset" {
				continue
			}
			msg, wake, retry, aerr := w.pollAttention(ctx, resolver.Hub, b, seq, owner, anc, hasAnc, stream, cursor)
			if aerr != nil {
				return nil, false, aerr
			}
			if wake {
				return map[string]any{"attention": true, "message": msg}, true, nil
			}
			retryPending = retry
			if f.Kind == "reset" {
				return nil, false, nil
			}
		}
	}
}
