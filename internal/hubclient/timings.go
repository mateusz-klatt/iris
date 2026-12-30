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

// LocalSpan names one fixed local phase inside a hook run's local_ms budget.
type LocalSpan uint8

// Order is attribution priority. For example, a lock wait takes precedence over
// the state-file operation that started it.
const (
	LocalLockWait LocalSpan = iota
	LocalClientProc
	LocalGitStatusStart
	LocalGitStatusRun
	LocalGitLinks
	LocalGitDiff
	LocalRepo
	LocalInput
	LocalState
	localSpanCount
)

// LocalTimings breaks RequestTimings.LocalMS into fixed, non-overlapping whole-millisecond parts
// that sum to local_ms, plus counts for each kind of git subprocess call. A phase that never
// started is omitted. A started phase with less than a millisecond of local time is 0.
type LocalTimings struct {
	InputMS          *int64 `json:"input_ms,omitempty"`
	RepoMS           *int64 `json:"repo_ms,omitempty"`
	GitStatusCount   int    `json:"git_status_count,omitempty"`
	GitStatusStartMS *int64 `json:"git_status_start_ms,omitempty"`
	GitStatusRunMS   *int64 `json:"git_status_run_ms,omitempty"`
	GitLinksCount    int    `json:"git_links_count,omitempty"`
	GitLinksMS       *int64 `json:"git_links_ms,omitempty"`
	GitDiffCount     int    `json:"git_diff_count,omitempty"`
	GitDiffMS        *int64 `json:"git_diff_ms,omitempty"`
	ClientProcMS     *int64 `json:"client_proc_ms,omitempty"`
	LockWaitMS       *int64 `json:"lock_wait_ms,omitempty"`
	StateMS          *int64 `json:"state_ms,omitempty"`
	OtherMS          int64  `json:"other_ms"`
}

// RequestTimings describes where a failed or late hook spent its time, in whole
// milliseconds. A phase that never began is nil and omitted from JSON; a phase
// that began and finished in less than a millisecond is 0. Once a response body
// finishes reading without error, phase returns to local and local_ms
// accumulates all time outside hub requests. On a transport or body-read error,
// local_ms still resumes counting while phase keeps the phase where the request
// failed. StartupMS records OS process creation to main() separately so local_ms
// stays monotonic and directly comparable to earlier releases.
type RequestTimings struct {
	Phase       string        `json:"phase,omitempty"`
	Attempt     int           `json:"attempt,omitempty"`
	StartupMS   *int64        `json:"startup_ms,omitempty"`
	LocalMS     *int64        `json:"local_ms,omitempty"`
	Local       *LocalTimings `json:"local,omitempty"`
	DNSMS       *int64        `json:"dns_ms,omitempty"`
	ConnectMS   *int64        `json:"connect_ms,omitempty"`
	TLSMS       *int64        `json:"tls_ms,omitempty"`
	FirstByteMS *int64        `json:"first_byte_ms,omitempty"`
	ReadMS      *int64        `json:"read_ms,omitempty"`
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

func (s *phaseSpan) duration(now time.Time) time.Duration {
	d := s.total
	if s.active > 0 {
		d += now.Sub(s.start)
	}
	return d
}

func (s *phaseSpan) ms(now time.Time) (*int64, bool) {
	if !s.started {
		return nil, false
	}
	v := s.duration(now).Milliseconds()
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
	if !a.frozen && (id != spanDNS || !a.connected) {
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
		now := a.clock()
		if err == nil {
			a.connected = true
			// A second resolver can still be waiting on a lost reply.
			a.spans[spanDNS].finish(now, true)
		}
		a.spans[spanConnect].finish(now, err == nil)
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
	localNow   time.Time
	localSpans [localSpanCount]localSpan
	first      *attemptTrace
	winner     *attemptTrace
}

type localSpan struct {
	active int
	count  int
	total  time.Duration
}

// NewTimings starts measuring the local phase immediately.
func NewTimings() *Timings {
	return newTimingsWithClock(time.Now)
}

func newTimingsWithClock(clock func() time.Time) *Timings {
	now := clock()
	t := &Timings{clock: clock, localPhase: true, localNow: now}
	t.local.begin(now)
	return t
}

// advanceLocalLocked assigns the interval since the last boundary to at most
// one category. Request boundaries pause and resume attribution along with local_ms.
func (t *Timings) advanceLocalLocked(now time.Time) {
	if t.local.active == 0 {
		return
	}
	dt := now.Sub(t.localNow)
	t.localNow = now
	for id := range t.localSpans {
		if t.localSpans[id].active > 0 {
			t.localSpans[id].total += dt
			return
		}
	}
}

// BeginLocal enters one categorized local span.
func (t *Timings) BeginLocal(id LocalSpan) {
	t.changeLocal(localSpanCount, id)
}

// EndLocal leaves one categorized local span.
func (t *Timings) EndLocal(id LocalSpan) {
	t.changeLocal(id, localSpanCount)
}

// SwitchLocal atomically closes from and opens to at one timestamp without an unattributed gap.
func (t *Timings) SwitchLocal(from, to LocalSpan) {
	t.changeLocal(from, to)
}

func (t *Timings) changeLocal(end, begin LocalSpan) {
	if t == nil || end > localSpanCount || begin > localSpanCount {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.advanceLocalLocked(t.clock())
	if end < localSpanCount && t.localSpans[end].active > 0 {
		t.localSpans[end].active--
	}
	if begin < localSpanCount {
		t.localSpans[begin].active++
		t.localSpans[begin].count++
	}
}

// BeginRequest closes the current local phase and resets per-request attempt
// state so that, when a second request follows the first (such as a shell
// reconcile fallback), timings describes the last request started while
// local_ms accumulates all time outside hub requests.
func (t *Timings) BeginRequest() {
	t.mu.Lock()
	now := t.clock()
	t.advanceLocalLocked(now)
	t.local.finish(now, false)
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
	now := t.clock()
	if t.local.active == 0 {
		t.localNow = now
	}
	t.local.begin(now)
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

func buildLocalTimings(localMS int64, spans [localSpanCount]localSpan) *LocalTimings {
	out := &LocalTimings{
		GitStatusCount: spans[LocalGitStatusStart].count,
		GitLinksCount:  spans[LocalGitLinks].count,
		GitDiffCount:   spans[LocalGitDiff].count,
	}
	var sum int64
	take := func(id LocalSpan) *int64 {
		if spans[id].count == 0 {
			return nil
		}
		v := spans[id].total.Milliseconds()
		sum += v
		return &v
	}
	out.InputMS = take(LocalInput)
	out.RepoMS = take(LocalRepo)
	out.GitStatusStartMS = take(LocalGitStatusStart)
	out.GitStatusRunMS = take(LocalGitStatusRun)
	out.GitLinksMS = take(LocalGitLinks)
	out.GitDiffMS = take(LocalGitDiff)
	out.ClientProcMS = take(LocalClientProc)
	out.LockWaitMS = take(LocalLockWait)
	out.StateMS = take(LocalState)
	// Keep any sub-millisecond rounding remainder in other_ms.
	out.OtherMS = localMS - sum
	return out
}

// Snapshot returns a copy of the timings without blocking on any lock or
// callback. If a required lock is currently held, Snapshot returns nil so a
// late hook never waits on its own diagnosis.
func (t *Timings) Snapshot() *RequestTimings {
	if !t.mu.TryLock() {
		return nil
	}
	now := t.clock()
	t.advanceLocalLocked(now)
	localMS, _ := t.local.ms(now)
	localPhase := t.localPhase
	selected := t.selectedLocked()
	spans := t.localSpans
	t.mu.Unlock()
	out := RequestTimings{Phase: PhaseLocal}
	if selected != nil {
		var ok bool
		out, ok = selected.trySnapshot()
		if !ok {
			return nil
		}
	}
	out.LocalMS = localMS
	out.Local = buildLocalTimings(*localMS, spans)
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
