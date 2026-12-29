package hubclient

import (
	"context"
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
// that began and finished in less than a millisecond is 0.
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
	active  bool
	start   time.Time
	total   time.Duration
}

func (s *phaseSpan) begin(now time.Time) {
	if !s.active {
		s.started = true
		s.active = true
		s.start = now
	}
}

func (s *phaseSpan) finish(now time.Time) {
	if s.active {
		s.total += now.Sub(s.start)
		s.active = false
	}
}

func (s *phaseSpan) ms(now time.Time) (*int64, bool) {
	if !s.started {
		return nil, false
	}
	d := s.total
	if s.active {
		d += now.Sub(s.start)
	}
	v := d.Milliseconds()
	return &v, s.active
}

type attemptTrace struct {
	index int
	mu    sync.Mutex
	last  string
	spans [spanCount]phaseSpan
}

func newAttemptTrace(index int) *attemptTrace {
	return &attemptTrace{index: index}
}

func (a *attemptTrace) begin(id int) {
	now := time.Now()
	a.mu.Lock()
	a.spans[id].begin(now)
	a.last = spanNames[id]
	a.mu.Unlock()
}

func (a *attemptTrace) finish(id int) {
	now := time.Now()
	a.mu.Lock()
	a.spans[id].finish(now)
	a.mu.Unlock()
}

func (a *attemptTrace) withTrace(ctx context.Context) context.Context {
	trace := &httptrace.ClientTrace{
		DNSStart:             func(httptrace.DNSStartInfo) { a.begin(spanDNS) },
		DNSDone:              func(httptrace.DNSDoneInfo) { a.finish(spanDNS) },
		ConnectStart:         func(string, string) { a.begin(spanConnect) },
		ConnectDone:          func(string, string, error) { a.finish(spanConnect) },
		TLSHandshakeStart:    func() { a.begin(spanTLS) },
		TLSHandshakeDone:     func(_, err error) { a.finish(spanTLS) },
		WroteRequest:         func(httptrace.WroteRequestInfo) { a.begin(spanFirstByte) },
		GotFirstResponseByte: func() { a.finish(spanFirstByte) },
	}
	return httptrace.WithClientTrace(ctx, trace)
}

func (a *attemptTrace) snapshot(now time.Time) RequestTimings {
	a.mu.Lock()
	defer a.mu.Unlock()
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
	return out
}

// Timings tracks local preparation and per-attempt HTTP phases for one hook run.
// All callbacks can fire concurrently or after RoundTrip returns, so each
// attempt holds its own mutex and Snapshot never waits for any callback or I/O.
type Timings struct {
	mu     sync.Mutex
	local  phaseSpan
	first  *attemptTrace
	winner *attemptTrace
}

// NewTimings starts measuring the local phase immediately.
func NewTimings() *Timings {
	t := &Timings{}
	t.local.begin(time.Now())
	return t
}

// BeginRequest closes the initial local phase (once) and resets per-request
// attempt state so the snapshot reflects the failing request.
func (t *Timings) BeginRequest() {
	now := time.Now()
	t.mu.Lock()
	t.local.finish(now)
	t.first = nil
	t.winner = nil
	t.mu.Unlock()
}

// StartAttempt creates a fresh attempt trace with 1-based attempt number.
func (t *Timings) StartAttempt(index int) *attemptTrace {
	a := newAttemptTrace(index)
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

func (t *Timings) selected() *attemptTrace {
	t.mu.Lock()
	a := t.winner
	if a == nil {
		a = t.first
	}
	t.mu.Unlock()
	return a
}

// beginRead starts timing response body reading on the selected attempt.
func (t *Timings) beginRead() {
	t.selected().begin(spanRead)
}

// endRead finishes timing response body reading on the selected attempt.
func (t *Timings) endRead() {
	t.selected().finish(spanRead)
}

// Snapshot returns a copy of the timings without blocking on any callback.
func (t *Timings) Snapshot() *RequestTimings {
	now := time.Now()
	t.mu.Lock()
	localMS, _ := t.local.ms(now)
	selected := t.winner
	if selected == nil {
		selected = t.first
	}
	t.mu.Unlock()
	if selected == nil {
		return &RequestTimings{Phase: PhaseLocal, LocalMS: localMS}
	}
	out := selected.snapshot(now)
	out.LocalMS = localMS
	return &out
}

func isHedgedClient(hc *http.Client) bool {
	if hc == nil {
		return false
	}
	_, ok := hc.Transport.(hedge)
	return ok
}
