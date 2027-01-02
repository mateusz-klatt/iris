// Package watch delivers bounded, content-free attention lines to client monitors.
package watch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// ErrLost is Run's result when it ends while this session's generation is gone at the hub
// and no fresh bind has replaced it. Run has already said so on its output.
var ErrLost = errors.New("this session's generation is gone at the hub")

// Stopped prints the line a monitor gives when it ends, so a dead monitor is never silent:
// its output reaches the model, which then knows notifications have stopped.
func Stopped(w io.Writer, reason string) error {
	_, err := fmt.Fprintf(w, "Iris: notifications stopped: %s.\n", reason)
	return err
}

// recoveryGrace is how long lost answers may last before the monitor believes them without a
// heartbeat. The hub keeps a recovering session for 120 s after a restart (the recovery_deadline
// set in store.openDatabase; change both together); past that, an
// Execution still answered lost is gone. It matters when the monitor never bound at all, so no
// heartbeat ever runs to confirm it.
const recoveryGrace = 150 * time.Second

// replacementGrace allows a hook one lease interval to replace a lost generation
// before the monitor spends a model turn announcing the gap.
const replacementGrace = time.Minute

// diagnosticDelay leaves hooks time to register a replacement before another model turn.
const diagnosticDelay = time.Minute

// maxBackoff caps reconnect delay. Tests shrink it so the cap is observable.
var maxBackoff = 30 * time.Second

type Frame struct {
	Stream string `json:"stream"`
	Cursor int64  `json:"cursor"`
	Kind   string `json:"kind"`
}
type pending struct {
	count int
	next  time.Time
}
type Coalescer struct {
	Window time.Duration
	Output io.Writer
	// Paths calls a freed claim a path, as every line did before shared resources (ADR 056). The
	// Copilot extension wakes its session only for the lines it knows, and updating Iris leaves an
	// installed extension as it is.
	Paths bool
	// Recount asks how much mail is still waiting when a held line comes due, so a
	// line never announces mail fetched during the window. ok is false if unknown.
	Recount func() (n int, ok bool)
	kinds   map[string]*pending
}

func (c *Coalescer) Add(now time.Time, kind string, count int) error {
	// A hub before v1.9.1 also sends claim_released, to every agent in the repository. Only
	// claim_available, addressed to a session that was refused the path, is a wake.
	if kind != "inbox_changed" && kind != "claim_available" {
		return nil
	}
	if count <= 0 {
		return nil
	}
	if c.kinds == nil {
		c.kinds = map[string]*pending{}
	}
	p := c.kinds[kind]
	if p == nil {
		p = &pending{}
		c.kinds[kind] = p
	}
	p.count += count
	if !now.Before(p.next) {
		return c.emit(now, kind, p)
	}
	return nil
}
func (c *Coalescer) Flush(now time.Time) error {
	for _, kind := range []string{"inbox_changed", "claim_available"} {
		p := c.kinds[kind]
		if p == nil || p.count <= 0 || now.Before(p.next) {
			continue
		}
		if kind == "inbox_changed" && c.Recount != nil {
			// Only ever down: waiting mail can include what an earlier line announced.
			if n, ok := c.Recount(); ok {
				p.count = min(p.count, n)
			}
		}
		if p.count == 0 {
			continue
		}
		if err := c.emit(now, kind, p); err != nil {
			return err
		}
	}
	return nil
}

// holding reports whether a counted line is waiting for its window. Until it is
// printed, the cursor must not move past the frames it counts.
func (c *Coalescer) holding() bool {
	for _, p := range c.kinds {
		if p.count > 0 {
			return true
		}
	}
	return false
}

// outputError is a failure to print. Reconnecting cannot fix it, so Run stops on it.
type outputError struct{ error }

func (c *Coalescer) emit(now time.Time, kind string, p *pending) error {
	var err error
	if kind == "inbox_changed" {
		noun := "messages"
		if p.count == 1 {
			noun = "message"
		}
		_, err = fmt.Fprintf(c.Output, "Iris: %d new %s. Use the inbox tool.\n", p.count, noun)
	} else {
		noun := "claim"
		if c.Paths {
			noun = "path"
		}
		if p.count == 1 {
			_, err = fmt.Fprintf(c.Output, "Iris: a %s you were refused is free now. Use the claims tool.\n", noun)
		} else {
			_, err = fmt.Fprintf(c.Output, "Iris: %d %ss you were refused are free now. Use the claims tool.\n", p.count, noun)
		}
	}
	if err != nil {
		return outputError{err}
	}
	p.count = 0
	window := c.Window
	if window <= 0 {
		window = 30 * time.Second
	}
	p.next = now.Add(window)
	return nil
}

type Runner struct {
	Resolver        *binding.Resolver
	Output          io.Writer
	Window, Backoff time.Duration
	// Now reads the clock for coalescing, recovery and stopped diagnostics. Nil means time.Now.
	Now func() time.Time
	// after waits out a backoff. Tests replace it to see each delay without waiting.
	after func(time.Duration) <-chan time.Time
	// opened is when the current stream opened. A drop after a stream that stayed up for
	// at least the cap starts the backoff again; one that closes at once keeps backing off.
	opened time.Time
	// acked and ackedStream are the cursor last saved at the hub, or nothing since a reset.
	// received, when set, sees each frame once it is counted and any save it allowed is
	// done; tests use it to know what the monitor holds.
	acked       int64
	ackedStream string
	received    func(Frame)
	// mailThrough is the last position covered by the reset's count of
	// waiting mail. A reconnect can still replay frames up to that point.
	mailThrough int64
	// checkpointed, when set, sees each cursor once its save has finished on this side. A test
	// that watches the hub instead sees the save before the client has its answer, and must
	// not stop the client then.
	checkpointed func(int64)
	// stopped says "notifications stopped" was printed for a loss not yet replaced.
	stopped      bool
	stoppedSince time.Time
	diagnosed    bool
}

func (r *Runner) wait(d time.Duration) <-chan time.Time {
	if r.after != nil {
		return r.after(d)
	}
	return time.After(d)
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) Run(ctx context.Context) error {
	coalesce := &Coalescer{Output: r.Output, Window: r.Window, Paths: r.Resolver.Client == "copilot"}
	var cursor int64
	stream := ""
	warned := false
	base := r.Backoff
	if base <= 0 {
		base = time.Second
	}
	delay := base
	var lostSince, replaceBy time.Time
	noteLoss := func() {
		if replaceBy.IsZero() && r.Resolver.Lost() {
			replaceBy = r.now().Add(replacementGrace)
		}
	}
	// current is the Execution the monitor follows. A fresh bind after a loss gives another,
	// which is followed from its own cursor; stopped says the loss was announced, so the
	// resumption is too.
	current := ""
	for ctx.Err() == nil {
		var b binding.Bound
		var err error
		if current != "" {
			// On reconnect, heartbeat immediately so a recovering Execution reattaches as
			// soon as connectivity returns, without reviving any terminal Execution.
			err = r.Resolver.Heartbeat(ctx, "watch")
		}
		noteLoss()
		if err == nil || binding.IsCode(err, "lost") {
			call, cancel := context.WithTimeout(ctx, 5*time.Second)
			b, err = r.Resolver.Resolve(call, "")
			cancel()
		}
		bindErr := err
		r.opened = time.Time{}
		// A bind that succeeded on this poll is the replacement, even on the deadline itself.
		if err != nil && !replaceBy.IsZero() && !r.stopped && !r.now().Before(replaceBy) {
			if err := r.sayLost(); err != nil {
				return err
			}
		}
		if err == nil {
			replaceBy = time.Time{}
			if b.ExecutionID != current {
				if current != "" {
					cursor, stream, r.acked, r.ackedStream = 0, "", 0, ""
					r.mailThrough = 0
				}
				current = b.ExecutionID
				if r.stopped {
					if _, werr := fmt.Fprintln(r.Output, "Iris: notifications resumed."); werr != nil {
						return outputError{werr}
					}
					r.stopped = false
				}
			}
			err = r.connect(ctx, b, &cursor, &stream, coalesce)
		}
		if errors.As(err, new(outputError)) {
			return err
		}
		noteLoss()
		if !r.opened.IsZero() && r.now().Sub(r.opened) >= maxBackoff {
			delay = base
		}
		// A lost answer without heartbeat confirmation can be hub restart recovery.
		// Keep its separate recovery window for a monitor that cannot confirm a loss.
		if replaceBy.IsZero() && binding.IsCode(err, "lost") {
			now := r.now()
			if lostSince.IsZero() {
				lostSince = now
			}
			if now.Sub(lostSince) >= recoveryGrace && !r.stopped {
				if err := r.sayLost(); err != nil {
					return err
				}
			}
		} else {
			lostSince = time.Time{}
		}
		if r.stopped && !r.diagnosed && r.now().Sub(r.stoppedSince) >= diagnosticDelay {
			if _, werr := fmt.Fprintf(r.Output, "Iris: notifications still stopped: %s\n", retryDiagnostic(bindErr)); werr != nil {
				return outputError{werr}
			}
			r.diagnosed = true
		}
		// Say it once: each retry would cost the model another turn.
		rejected := binding.IsCode(err, "unauthorized")
		if rejected && !warned && !r.stopped {
			if _, werr := fmt.Fprintln(r.Output, "Iris: the hub rejected this host's token, so notifications have stopped. Tell the user to run `iris doctor`."); werr != nil {
				return werr
			}
		}
		warned = rejected
		// Keep flushing pending attention even during a network outage.
		waitDelay := delay
		if !replaceBy.IsZero() && !r.stopped {
			waitDelay = min(delay, max(0, replaceBy.Sub(r.now())))
		}
		wait := r.wait(waitDelay)
		tick := time.NewTicker(100 * time.Millisecond)
	waiting:
		for {
			select {
			case <-ctx.Done():
				tick.Stop()
				return r.ended()
			case <-wait:
				break waiting
			case <-tick.C:
				if err = coalesce.Flush(r.now()); err != nil {
					tick.Stop()
					return err
				}
			}
		}
		tick.Stop()
		delay *= 2
		if delay > maxBackoff {
			delay = maxBackoff
		}
	}
	return r.ended()
}

// ended is Run's result when its context ends, which the caller does and says why. A loss
// not yet replaced is said here, once.
func (r *Runner) ended() error {
	if !r.Resolver.Lost() && !r.stopped {
		return nil
	}
	if !r.stopped {
		if err := r.sayLost(); err != nil {
			return err
		}
	}
	return ErrLost
}

// sayLost announces once that notifications stopped because the generation is gone.
func (r *Runner) sayLost() error {
	if err := Stopped(r.Output, "the hub no longer has this session's generation; they resume once the session is back"); err != nil {
		return outputError{err}
	}
	r.stopped = true
	r.stoppedSince = r.now()
	r.diagnosed = false
	return nil
}

// retryDiagnostic uses binding evidence only. An unbound retry does not prove hooks are
// missing; unknown errors and hub text cannot safely establish a more specific cause.
func retryDiagnostic(err error) string {
	var lost *binding.LostError
	if errors.As(err, &lost) {
		err = lost.Cause
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "the binding retry timed out. Run `iris doctor`."
	}
	var failure *hubclient.Error
	if errors.As(err, &failure) {
		switch failure.Code {
		case "ambiguous":
			return "multiple sessions match; Iris cannot choose a replacement safely. Restart this session."
		case "unbound":
			if failure.Message == "handle does not match this client and host" {
				return "the execution handle does not match this client and host. Restart this session."
			}
			if failure.Message == "the execution handle names an Execution already found lost" {
				return "the execution handle names an Execution already found lost; Iris will not reuse it. Restart this session."
			}
			return "Iris cannot positively identify a replacement Execution. Run `iris doctor` to check the hooks, or restart this session."
		case "lost":
			if failure.Message == "the binding retry returned an Execution already found lost" {
				return "the binding retry returned an Execution already found lost; Iris will not reuse it. Restart this session."
			}
			return "the binding retry still names an unavailable Execution. Restart this session."
		case "unauthorized":
			return "the hub rejected this host's token. Run `iris doctor`."
		}
	}
	return "the reason a replacement binding is unavailable is unknown. Run `iris doctor`."
}

// waiting reads how much mail is unfetched. An older hub does not say.
func (r *Runner) waiting(ctx context.Context, b binding.Bound, cursor int64) (int, bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var out struct {
		Pending *int `json:"pending"`
	}
	path := "/v1/events?execution_id=" + url.QueryEscape(b.ExecutionID) + "&limit=1&after=" + fmt.Sprint(cursor)
	if r.Resolver.Hub.Do(ctx, "GET", path, nil, &out) != nil || out.Pending == nil {
		return 0, false
	}
	return *out.Pending, true
}

// readFailure hides the error a read reports because ctx ended. That is a normal
// stop, and either side of the select in connect can see it first.
func readFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (r *Runner) connect(ctx context.Context, b binding.Bound, cursor *int64, stream *string, c *Coalescer) error {
	h := r.Resolver.Hub
	base := strings.TrimRight(h.Config.HubURL(), "/")
	if err := hubclient.ValidateURL(base); err != nil {
		return err
	}
	token, err := h.Config.Token()
	if err != nil {
		return err
	}
	u, _ := url.Parse(base)
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = "/v1/watch"
	q := url.Values{"execution_id": {b.ExecutionID}, "after": {fmt.Sprint(*cursor)}, "stream": {*stream}, "consumer_id": {"iris-watch"}}
	u.RawQuery = q.Encode()
	dial, cancel := context.WithTimeout(ctx, 5*time.Second)
	conn, resp, err := websocket.Dial(dial, u.String(), &websocket.DialOptions{HTTPClient: hubclient.NoRedirects(h.HTTP), HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}, Subprotocols: []string{"iris.v1"}})
	cancel()
	if err != nil && resp != nil && resp.StatusCode == http.StatusUnauthorized {
		return &hubclient.Error{Code: "unauthorized", Message: "the hub rejected the watch stream's token"}
	}
	if err != nil && resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
		return &hubclient.StatusError{Path: "/v1/watch", Code: resp.StatusCode, Status: hubclient.StatusLine(resp.StatusCode)}
	}
	// A redirect is refused with no response. The dial error quotes the URL and any
	// malformed header line, so RequestError shows fixed text instead.
	if err != nil {
		return hubclient.RequestError(err)
	}
	r.opened = r.now()
	defer func() { _ = conn.CloseNow() }()
	c.Recount = func() (int, bool) { return r.waiting(ctx, b, *cursor) }
	readCtx, stop := context.WithCancel(ctx)
	defer stop()
	frames := make(chan Frame)
	fail := make(chan error, 1)
	go func() {
		for {
			_, raw, err := conn.Read(readCtx)
			if err != nil {
				fail <- err
				return
			}
			var f Frame
			if err = json.Unmarshal(raw, &f); err != nil {
				fail <- err
				return
			}
			select {
			case frames <- f:
			case <-readCtx.Done():
				return
			}
		}
	}()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-fail:
			return readFailure(ctx, err)
		case <-tick.C:
			// Adoption can keep the fallback alive while its mail handover retries.
			// Follow the new binding, or retry a confirmed loss, without waiting for the old socket.
			if r.Resolver.Lost() || r.Resolver.Rebound(b) {
				return nil
			}
			if err = c.Flush(r.now()); err != nil {
				return err
			}
			if err = r.checkpoint(ctx, b, *cursor, *stream, c); err != nil {
				return err
			}
		case f := <-frames:
			if f.Kind == "reset" {
				if err = r.Resolver.Heartbeat(ctx, "watch"); err != nil {
					return err
				}
				var snapshot struct {
					Stream   string `json:"stream"`
					High     int64  `json:"high_water"`
					Pending  *int   `json:"pending"`
					Snapshot struct {
						Unread int `json:"unread"`
					} `json:"snapshot"`
				}
				path := "/v1/events?execution_id=" + url.QueryEscape(b.ExecutionID) + "&after=" + fmt.Sprint(*cursor) + "&stream=" + url.QueryEscape(*stream)
				call, cancel := context.WithTimeout(ctx, 5*time.Second)
				err = h.Do(call, "GET", path, nil, &snapshot)
				cancel()
				if err != nil {
					return err
				}
				// The socket replays from the reset frame. The later snapshot
				// counts mail but says nothing about a claim freed in between.
				if f.Stream != snapshot.Stream || f.Cursor > snapshot.High {
					return errors.New("watch reset and snapshot no longer agree")
				}
				*cursor = f.Cursor
				*stream = snapshot.Stream
				r.mailThrough = snapshot.High
				// Nothing saved before the reset still counts. A hub restored from an unmarked copy
				// keeps the stream but holds only the cursor saved before the backup, so this
				// position must be saved although it is below the last one.
				r.acked, r.ackedStream = 0, ""
				waiting := snapshot.Snapshot.Unread
				if snapshot.Pending != nil { // an older hub does not send it
					waiting = *snapshot.Pending
				}
				if err = c.Add(r.now(), "inbox_changed", waiting); err != nil {
					return err
				}
				if err = r.checkpoint(ctx, b, *cursor, *stream, c); err != nil {
					return err
				}
				continue
			}
			if *stream != f.Stream {
				r.mailThrough = 0
			} else if f.Cursor <= *cursor {
				continue
			}
			*stream = f.Stream
			*cursor = f.Cursor
			if f.Kind != "inbox_changed" || f.Cursor > r.mailThrough {
				if err = c.Add(r.now(), f.Kind, 1); err != nil {
					return err
				}
			}
			if err = r.checkpoint(ctx, b, *cursor, *stream, c); err != nil {
				return err
			}
			if r.received != nil {
				r.received(f)
			}
		}
	}
}

// checkpoint saves cursor at the hub once nothing counted up to it is still held.
// A line waiting for its window has not been printed, so saving the cursor then would
// let a monitor that dies, or is replaced, skip that attention for good. Saving it
// only after the print means a restart replays the held frames instead. Under steady
// traffic the saved cursor therefore lags, and a restart replays frames the coalescer
// then folds into one line: a repeated wake is the intended price of never losing one.
// The hub keeps the larger of the saved and the sent cursor, and only a cursor this
// monitor consumed is ever sent, never a socket writer's high-water mark.
func (r *Runner) checkpoint(ctx context.Context, b binding.Bound, cursor int64, stream string, c *Coalescer) error {
	if c.holding() || (cursor <= r.acked && stream == r.ackedStream) {
		return nil
	}
	ackCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := r.Resolver.Hub.Do(ackCtx, "GET", "/v1/events?execution_id="+url.QueryEscape(b.ExecutionID)+"&consumer_id=iris-watch&limit=1&after="+fmt.Sprint(cursor), nil, nil); err != nil {
		return err
	}
	r.acked, r.ackedStream = cursor, stream
	if r.checkpointed != nil {
		r.checkpointed(cursor)
	}
	return nil
}
