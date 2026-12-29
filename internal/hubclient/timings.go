package hubclient

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"
)

// Fixed phase names recorded in hook-failures.log. Never echo external text.
const (
	PhaseLocal     = "local"
	PhaseDNS       = "dns"
	PhaseConnect   = "connect"
	PhaseTLS       = "tls"
	PhaseFirstByte = "first_byte"
	PhaseRead      = "read"
)

const (
	spanDNS = iota
	spanConnect
	spanTLS
	spanFirstByte
	spanRead
	spanCount
)

var spanNames = [spanCount]string{
	spanDNS:       PhaseDNS,
	spanConnect:   PhaseConnect,
	spanTLS:       PhaseTLS,
	spanFirstByte: PhaseFirstByte,
	spanRead:      PhaseRead,
}

// RequestTimings describes where a failed or late hook spent its time, in whole
// milliseconds. A phase that never began is nil and omitted from JSON; a phase
// that began and finished in less than a millisecond is 0. Once a response body
// finishes reading without error, phase returns to local and local_ms
// accumulates all time outside hub requests. On a transport or body-read error,
// local_ms still resumes counting while phase keeps the phase where the request
// failed.
type RequestTimings struct {
	Phase       string `json:"phase,omitempty"`
	Attempt     int    `json:"attempt,omitempty"`
	LocalMS     *int64 `json:"local_ms,omitempty"`
	DNSMS       *int64 `json:"dns_ms,omitempty"`
	ConnectMS   *int64 `json:"connect_ms,omitempty"`
	TLSMS       *int64 `json:"tls_ms,omitempty"`
	FirstByteMS *int64 `json:"first_byte_ms,omitempty"`
	ReadMS      *int64 `json:"read_ms,omitempty"`
}

type timingsKey struct{}

// WithTimings attaches t to ctx so hubclient calls executed with ctx record
// their per-attempt HTTP phase durations without changing any client signature.
func WithTimings(ctx context.Context, t *Timings) context.Context {
	return context.WithValue(ctx, timingsKey{}, t)
}

// TimingsFromContext returns the tracker attached by WithTimings, or nil.
func TimingsFromContext(ctx context.Context) *Timings {
	t, _ := ctx.Value(timingsKey{}).(*Timings)
	return t
}

type phaseSpan struct {
	started bool
	active  int
	start   time.Time
	total   time.Duration
}

func (s *phaseSpan) begin(now time.Time) {
	if s.active == 0 {
		s.started = true
		s.start = now
	}
	s.active++
}

func (s *phaseSpan) finish(now time.Time, all bool) {
	if s.active > 0 {
		if all {
			s.active = 1
		}
		s.active--
		if s.active == 0 {
			s.total += now.Sub(s.start)
		}
	}
}

func (s *phaseSpan) ms(now time.Time) (*int64, bool) {
	if !s.started {
		return nil, false
	}
	d := s.total
	if s.active > 0 {
		d += now.Sub(s.start)
	}
	v := d.Milliseconds()
	return &v, s.active > 0
}

type attemptTrace struct {
	index         int
	clock         func() time.Time
	mu            sync.Mutex
	last          string
	connected     bool
	firstByteDone bool
	frozen        bool
	spans         [spanCount]phaseSpan
}

func newAttemptTrace(index int, clock func() time.Time) *attemptTrace {
	return &attemptTrace{index: index, clock: clock}
}

// freeze closes all active spans at the current timestamp and causes later
// callbacks for this attempt to be ignored after RoundTrip returns an error.
func (a *attemptTrace) freeze() {
	a.mu.Lock()
	now := a.clock()
	a.frozen = true
	for id := range a.spans {
		a.spans[id].finish(now, true)
	}
	a.mu.Unlock()
}

func (a *attemptTrace) begin(id int) {
	a.mu.Lock()
	if !a.frozen {
		a.spans[id].begin(a.clock())
		a.last = spanNames[id]
	}
	a.mu.Unlock()
}

func (a *attemptTrace) finish(id int, all bool) {
	a.mu.Lock()
	if !a.frozen {
		a.spans[id].finish(a.clock(), all)
	}
	a.mu.Unlock()
}

func (a *attemptTrace) connectStart(string, string) {
	a.mu.Lock()
	if !a.frozen && !a.connected {
		a.spans[spanConnect].begin(a.clock())
		a.last = PhaseConnect
	}
	a.mu.Unlock()
}

func (a *attemptTrace) connectDone(_, _ string, err error) {
	a.mu.Lock()
	if !a.frozen {
		if err == nil {
			a.connected = true
		}
		a.spans[spanConnect].finish(a.clock(), err == nil)
	}
	a.mu.Unlock()
}

func (a *attemptTrace) wroteRequest(info httptrace.WroteRequestInfo) {
	a.mu.Lock()
	if !a.frozen && info.Err == nil && !a.firstByteDone {
		a.spans[spanFirstByte].begin(a.clock())
		a.last = PhaseFirstByte
	}
	a.mu.Unlock()
}

func (a *attemptTrace) gotFirstResponseByte() {
	a.mu.Lock()
	if !a.frozen {
		a.firstByteDone = true
		a.spans[spanFirstByte].started = true
		a.spans[spanFirstByte].finish(a.clock(), false)
		a.last = PhaseFirstByte
	}
	a.mu.Unlock()
}

func (a *attemptTrace) withTrace(ctx context.Context) context.Context {
	trace := &httptrace.ClientTrace{
		DNSStart:             func(httptrace.DNSStartInfo) { a.begin(spanDNS) },
		DNSDone:              func(httptrace.DNSDoneInfo) { a.finish(spanDNS, false) },
		ConnectStart:         a.connectStart,
		ConnectDone:          a.connectDone,
		TLSHandshakeStart:    func() { a.begin(spanTLS) },
		TLSHandshakeDone:     func(tls.ConnectionState, error) { a.finish(spanTLS, false) },
		WroteRequest:         a.wroteRequest,
		GotFirstResponseByte: a.gotFirstResponseByte,
	}
	return httptrace.WithClientTrace(ctx, trace)
}

func (a *attemptTrace) trySnapshot() (RequestTimings, bool) {
	if !a.mu.TryLock() {
		return RequestTimings{}, false
	}
	now := a.clock()
	out := RequestTimings{Attempt: a.index}
	var active string
	for id, name := range spanNames {
		v, running := a.spans[id].ms(now)
		if running {
			active = name
		}
		switch id {
		case spanDNS:
			out.DNSMS = v
		case spanConnect:
			out.ConnectMS = v
		case spanTLS:
			out.TLSMS = v
		case spanFirstByte:
			out.FirstByteMS = v
		case spanRead:
			out.ReadMS = v
		}
	}
	switch {
	case active != "":
		out.Phase = active
	case a.last != "":
		out.Phase = a.last
	default:
		out.Phase = PhaseLocal
	}
	a.mu.Unlock()
	return out, true
}

// Timings tracks local preparation and per-attempt HTTP phases for one hook run.
// All callbacks can fire concurrently or after RoundTrip returns, so each
// attempt holds its own mutex and Snapshot uses TryLock so it never waits for
// any callback, lookup, handshake, or I/O.
type Timings struct {
	clock      func() time.Time
	mu         sync.Mutex
	local      phaseSpan
	localPhase bool
	first      *attemptTrace
	winner     *attemptTrace
}

// NewTimings starts measuring the local phase immediately.
func NewTimings() *Timings {
	return newTimingsWithClock(time.Now)
}

func newTimingsWithClock(clock func() time.Time) *Timings {
	t := &Timings{clock: clock, localPhase: true}
	t.local.begin(clock())
	return t
}

// BeginRequest closes the current local phase and resets per-request attempt
// state so that, when a second request follows the first (such as a shell
// reconcile fallback), timings describes the last request started while
// local_ms accumulates all time outside hub requests.
func (t *Timings) BeginRequest() {
	t.mu.Lock()
	t.local.finish(t.clock(), false)
	t.localPhase = false
	t.first = nil
	t.winner = nil
	t.mu.Unlock()
}

// resumeLocal resumes accumulating local_ms after a request returns. setPhase
// is true only after a completed body read so a transport or read failure keeps
// reporting the phase in which the request failed.
func (t *Timings) resumeLocal(setPhase bool) {
	t.mu.Lock()
	t.local.begin(t.clock())
	t.localPhase = setPhase
	t.mu.Unlock()
}

// StartAttempt creates a fresh attempt trace with 1-based attempt number.
func (t *Timings) StartAttempt(index int) *attemptTrace {
	a := newAttemptTrace(index, t.clock)
	t.mu.Lock()
	if index == 1 {
		t.first = a
	}
	t.mu.Unlock()
	return a
}

// SelectWinner chooses the attempt whose response won (or whose body is read).
func (t *Timings) SelectWinner(a *attemptTrace) {
	t.mu.Lock()
	t.winner = a
	t.mu.Unlock()
}

func (t *Timings) selectedLocked() *attemptTrace {
	if t.winner != nil {
		return t.winner
	}
	return t.first
}

// beginRead starts timing response body reading on the selected attempt.
func (t *Timings) beginRead() {
	t.mu.Lock()
	a := t.selectedLocked()
	t.mu.Unlock()
	a.begin(spanRead)
}

// endRead finishes timing response body reading on the selected attempt.
func (t *Timings) endRead() {
	t.mu.Lock()
	a := t.selectedLocked()
	t.mu.Unlock()
	a.finish(spanRead, false)
}

// Snapshot returns a copy of the timings without blocking on any lock or
// callback. If a required lock is currently held, Snapshot returns nil so a
// late hook never waits on its own diagnosis.
func (t *Timings) Snapshot() *RequestTimings {
	if !t.mu.TryLock() {
		return nil
	}
	now := t.clock()
	localMS, _ := t.local.ms(now)
	localPhase := t.localPhase
	selected := t.selectedLocked()
	t.mu.Unlock()
	if selected == nil {
		return &RequestTimings{Phase: PhaseLocal, LocalMS: localMS}
	}
	out, ok := selected.trySnapshot()
	if !ok {
		return nil
	}
	out.LocalMS = localMS
	if localPhase {
		out.Phase = PhaseLocal
	}
	return &out
}

func isHedgedClient(hc *http.Client) bool {
	if hc == nil {
		return false
	}
	_, ok := hc.Transport.(hedge)
	return ok
}
