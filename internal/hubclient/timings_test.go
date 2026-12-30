package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitPhaseAndCancel(t *testing.T, timings *Timings, want string, cancel context.CancelFunc, done <-chan struct{}) *RequestTimings {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if snap := timings.Snapshot(); snap != nil && snap.Phase == want {
			cancel()
			<-done
			return snap
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			cancel()
			<-done
			t.Fatalf("timed out waiting for phase %q, last=%+v", want, timings.Snapshot())
		}
	}
}

func TestRequestTimingsControlledClockAndEdgeCases(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(100, 0)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	timings := newTimingsWithClock(clock)
	snap := timings.Snapshot()
	if snap.Phase != PhaseLocal || snap.LocalMS == nil || *snap.LocalMS != 0 || snap.Attempt != 0 {
		t.Fatalf("initial local snapshot = %+v", snap)
	}
	rawLocal, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	const emptyLocalSnapshot = `{"phase":"local","local_ms":0,"local":{"other_ms":0}}`
	if string(rawLocal) != emptyLocalSnapshot {
		t.Fatalf("unclassified local snapshot = %s, want %s", rawLocal, emptyLocalSnapshot)
	}

	advance(7 * time.Millisecond)
	timings.BeginRequest()
	a := timings.StartAttempt(1)
	timings.SelectWinner(a)

	// Started span finishing at 0 ms stays present as 0.
	a.begin(spanDNS)
	a.finish(spanDNS, false)
	snap = timings.Snapshot()
	if snap.DNSMS == nil || *snap.DNSMS != 0 || snap.LocalMS == nil || *snap.LocalMS != 7 {
		t.Fatalf("zero dns snapshot = %+v", snap)
	}

	// Overlapping dial attempts: failing dial A leaves span active until dial B ends.
	dialErr := errors.New("dial failed")
	a.connectStart("tcp", "127.0.0.1:1")
	advance(5 * time.Millisecond)
	a.connectStart("tcp", "[::1]:1")
	advance(3 * time.Millisecond)
	a.connectDone("tcp", "127.0.0.1:1", dialErr)
	snap = timings.Snapshot()
	if snap.Phase != PhaseConnect || snap.ConnectMS == nil || *snap.ConnectMS != 8 {
		t.Fatalf("overlapping connect snapshot = %+v", snap)
	}
	advance(4 * time.Millisecond)
	a.connectDone("tcp", "[::1]:1", dialErr)
	// Extra finish when idle is a no-op.
	a.connectDone("tcp", "[::1]:1", dialErr)
	snap = timings.Snapshot()
	if snap.ConnectMS == nil || *snap.ConnectMS != 12 {
		t.Fatalf("finished connect snapshot = %+v", snap)
	}

	// Overlapping dial attempts: winning dial C closes the span immediately, and
	// a late dial E starting before cancellation must not reopen connect.
	a.connectStart("tcp", "127.0.0.1:1")
	a.connectStart("tcp", "[::1]:1")
	advance(6 * time.Millisecond)
	a.connectDone("tcp", "127.0.0.1:1", nil)
	advance(5 * time.Millisecond)
	a.connectStart("tcp", "127.0.0.2:1")
	advance(5 * time.Millisecond)
	a.connectDone("tcp", "127.0.0.2:1", dialErr)
	a.connectDone("tcp", "[::1]:1", dialErr)
	snap = timings.Snapshot()
	if snap.ConnectMS == nil || *snap.ConnectMS != 18 {
		t.Fatalf("winning connect snapshot = %+v", snap)
	}

	// Failed WroteRequest is ignored; early GotFirstResponseByte records 0 and blocks late start.
	a.wroteRequest(httptrace.WroteRequestInfo{Err: errors.New("write failed")})
	if timings.Snapshot().FirstByteMS != nil {
		t.Fatalf("failed write must not start first_byte: %+v", timings.Snapshot())
	}
	a.gotFirstResponseByte()
	advance(50 * time.Millisecond)
	a.wroteRequest(httptrace.WroteRequestInfo{})
	snap = timings.Snapshot()
	if snap.Phase != PhaseFirstByte || snap.FirstByteMS == nil || *snap.FirstByteMS != 0 {
		t.Fatalf("early first_byte snapshot = %+v", snap)
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["phase"] != PhaseFirstByte || fields["attempt"] != float64(1) {
		t.Fatalf("unexpected phase/attempt: %s", raw)
	}
	if fields["local_ms"] != float64(7) || fields["dns_ms"] != float64(0) || fields["connect_ms"] != float64(18) || fields["first_byte_ms"] != float64(0) {
		t.Fatalf("unexpected durations in %s", raw)
	}
	for _, omitted := range []string{"tls_ms", "read_ms"} {
		if _, ok := fields[omitted]; ok {
			t.Fatalf("unstarted %s must be omitted from %s", omitted, raw)
		}
	}

	// Failed read resumes local_ms while preserving read as the failure phase.
	timings.beginRead()
	advance(4 * time.Millisecond)
	timings.endRead()
	timings.resumeLocal(false)
	advance(11 * time.Millisecond)
	snap = timings.Snapshot()
	if snap.Phase != PhaseRead || snap.LocalMS == nil || *snap.LocalMS != 18 || snap.ReadMS == nil || *snap.ReadMS != 4 {
		t.Fatalf("failed read local snapshot = %+v", snap)
	}

	// A second BeginRequest closes local, clears old HTTP spans, and stops local_ms.
	timings.BeginRequest()
	advance(13 * time.Millisecond)
	snap = timings.Snapshot()
	if snap.Phase != PhaseLocal || snap.Attempt != 0 || snap.LocalMS == nil || *snap.LocalMS != 18 || snap.ReadMS != nil || snap.ConnectMS != nil {
		t.Fatalf("second request reset snapshot = %+v", snap)
	}

	// Resuming after a completed read returns phase to local and freezes open spans cleanly.
	a2 := timings.StartAttempt(1)
	timings.SelectWinner(a2)
	a2.begin(spanTLS)
	advance(3 * time.Millisecond)
	a2.freeze()
	advance(20 * time.Millisecond)
	a2.begin(spanRead)
	a2.finish(spanTLS, false)
	a2.connectStart("tcp", "127.0.0.1:1")
	a2.connectDone("tcp", "127.0.0.1:1", nil)
	a2.wroteRequest(httptrace.WroteRequestInfo{})
	a2.gotFirstResponseByte()
	timings.resumeLocal(true)
	advance(5 * time.Millisecond)
	snap = timings.Snapshot()
	if snap.Phase != PhaseLocal || snap.TLSMS == nil || *snap.TLSMS != 3 || snap.ReadMS != nil || snap.LocalMS == nil || *snap.LocalMS != 23 {
		t.Fatalf("frozen + resumed local snapshot = %+v", snap)
	}

	// TryLock returns nil immediately if either lock is held.
	timings.mu.Lock()
	if got := timings.Snapshot(); got != nil {
		timings.mu.Unlock()
		t.Fatalf("expected nil snapshot under timings lock, got %+v", got)
	}
	timings.mu.Unlock()

	a2.mu.Lock()
	if got := timings.Snapshot(); got != nil {
		a2.mu.Unlock()
		t.Fatalf("expected nil snapshot under attempt lock, got %+v", got)
	}
	a2.mu.Unlock()
}

func TestRequestTimingsLocalOnlyAndNoHTTPPhaseFallback(t *testing.T) {
	timings := NewTimings()
	snap := timings.Snapshot()
	if snap.Phase != PhaseLocal || snap.LocalMS == nil || snap.Attempt != 0 {
		t.Fatalf("unexpected local snapshot: %+v", snap)
	}
	if snap.DNSMS != nil || snap.ConnectMS != nil || snap.TLSMS != nil || snap.FirstByteMS != nil || snap.ReadMS != nil {
		t.Fatalf("expected no HTTP phases before request: %+v", snap)
	}

	// Attempt started but failed before any httptrace callback ran.
	timings.BeginRequest()
	timings.StartAttempt(1)
	snap = timings.Snapshot()
	if snap.Phase != PhaseLocal || snap.Attempt != 1 {
		t.Fatalf("unexpected empty-attempt snapshot: %+v", snap)
	}
	if isHedgedClient(nil) {
		t.Fatal("nil client must not be treated as hedged")
	}
}

func TestRequestTimingsStallInEachPhase(t *testing.T) {
	t.Run("dns", func(t *testing.T) {
		entered := make(chan struct{})
		var once sync.Once
		resolver := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				once.Do(func() { close(entered) })
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		dialer := &net.Dialer{Resolver: resolver}
		tr := &http.Transport{DialContext: dialer.DialContext}
		defer tr.CloseIdleConnections()
		c := &Client{Config: staticConfig{url: "https://stalled.invalid:1"}, HTTP: &http.Client{Transport: tr}}
		timings := NewTimings()
		ctx, cancel := context.WithCancel(WithTimings(t.Context(), timings))
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.Do(ctx, http.MethodGet, "/v1/status", nil, nil)
		}()
		select {
		case <-entered:
		case <-time.After(time.Second):
			cancel()
			t.Fatal("timed out waiting for dns lookup")
		}
		// Snapshot while Dial is blocked so DNSDone cannot hold the attempt lock.
		snap := timings.Snapshot()
		cancel()
		<-done
		if snap == nil || snap.Phase != PhaseDNS || snap.DNSMS == nil || snap.ConnectMS != nil || snap.TLSMS != nil || snap.FirstByteMS != nil || snap.ReadMS != nil {
			t.Fatalf("dns snapshot = %+v", snap)
		}
	})

	t.Run("connect", func(t *testing.T) {
		entered := make(chan struct{})
		tr := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				trace := httptrace.ContextClientTrace(ctx)
				if trace != nil && trace.ConnectStart != nil {
					trace.ConnectStart(network, addr)
				}
				close(entered)
				<-ctx.Done()
				if trace != nil && trace.ConnectDone != nil {
					trace.ConnectDone(network, addr, ctx.Err())
				}
				return nil, ctx.Err()
			},
		}
		defer tr.CloseIdleConnections()
		c := &Client{Config: staticConfig{url: "http://127.0.0.1:1"}, HTTP: &http.Client{Transport: tr}}
		timings := NewTimings()
		ctx, cancel := context.WithCancel(WithTimings(t.Context(), timings))
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.Do(ctx, http.MethodGet, "/v1/status", nil, nil)
		}()
		select {
		case <-entered:
		case <-time.After(time.Second):
			cancel()
			t.Fatal("timed out waiting for connect start")
		}
		// Snapshot while DialContext is blocked so ConnectDone cannot hold the attempt lock.
		snap := timings.Snapshot()
		cancel()
		<-done
		if snap == nil || snap.Phase != PhaseConnect || snap.ConnectMS == nil || snap.TLSMS != nil || snap.FirstByteMS != nil || snap.ReadMS != nil {
			t.Fatalf("connect snapshot = %+v", snap)
		}
	})

	t.Run("tls", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		release := make(chan struct{})
		entered := make(chan struct{})
		var once sync.Once
		defer func() { _ = ln.Close() }()
		defer close(release)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			// Reading the ClientHello confirms TLSHandshakeStart already ran
			// while the handshake stays stalled before TLSHandshakeDone.
			var b [1]byte
			if _, err := conn.Read(b[:]); err == nil {
				once.Do(func() { close(entered) })
			}
			<-release
		}()
		c := &Client{Config: staticConfig{url: "https://" + ln.Addr().String()}, HTTP: &http.Client{Transport: newTransport()}}
		timings := NewTimings()
		ctx, cancel := context.WithCancel(WithTimings(t.Context(), timings))
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.Do(ctx, http.MethodGet, "/v1/status", nil, nil)
		}()
		select {
		case <-entered:
		case <-time.After(time.Second):
			cancel()
			t.Fatal("timed out waiting for tls handshake start")
		}
		snap := timings.Snapshot()
		cancel()
		<-done
		if snap == nil || snap.Phase != PhaseTLS || snap.ConnectMS == nil || snap.TLSMS == nil || snap.FirstByteMS != nil || snap.ReadMS != nil {
			t.Fatalf("tls snapshot = %+v", snap)
		}
	})

	t.Run("tls completes", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(release)
		c := &Client{Config: staticConfig{url: srv.URL}, HTTP: srv.Client()}
		timings := NewTimings()
		ctx, cancel := context.WithCancel(WithTimings(t.Context(), timings))
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.Do(ctx, http.MethodPost, "/v1/claims/touch", map[string]string{}, nil)
		}()
		snap := waitPhaseAndCancel(t, timings, PhaseFirstByte, cancel, done)
		if snap.Phase != PhaseFirstByte || snap.ConnectMS == nil || snap.TLSMS == nil || snap.FirstByteMS == nil || snap.ReadMS != nil {
			t.Fatalf("tls completes snapshot = %+v", snap)
		}
	})

	t.Run("first_byte", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(release)
		c := &Client{Config: staticConfig{url: srv.URL}, HTTP: srv.Client()}
		timings := NewTimings()
		ctx, cancel := context.WithCancel(WithTimings(t.Context(), timings))
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.Do(ctx, http.MethodPost, "/v1/claims/touch", map[string]string{}, nil)
		}()
		snap := waitPhaseAndCancel(t, timings, PhaseFirstByte, cancel, done)
		if snap.Phase != PhaseFirstByte || snap.ConnectMS == nil || snap.FirstByteMS == nil || snap.ReadMS != nil {
			t.Fatalf("first_byte snapshot = %+v", snap)
		}
	})

	t.Run("read", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":`))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(release)
		c := &Client{Config: staticConfig{url: srv.URL}, HTTP: srv.Client()}
		timings := NewTimings()
		ctx, cancel := context.WithCancel(WithTimings(t.Context(), timings))
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.Do(ctx, http.MethodPost, "/v1/claims/touch", map[string]string{}, nil)
		}()
		snap := waitPhaseAndCancel(t, timings, PhaseRead, cancel, done)
		if snap.Phase != PhaseRead || snap.ConnectMS == nil || snap.FirstByteMS == nil || snap.ReadMS == nil {
			t.Fatalf("read snapshot = %+v", snap)
		}
	})
}

func TestRequestTimingsWithHedgeAndSentOnce(t *testing.T) {
	t.Run("both fail keeps attempt 1 frozen at its own error time", func(t *testing.T) {
		var mu sync.Mutex
		now := time.Unix(200, 0)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			mu.Lock()
			now = now.Add(d)
			mu.Unlock()
		}
		var calls atomic.Int32
		h := hedge{
			primary: tripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.WroteRequest != nil {
					tr.WroteRequest(httptrace.WroteRequestInfo{})
				}
				advance(3 * time.Millisecond)
				return nil, errors.New("primary failed")
			}),
			backup: tripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				advance(40 * time.Millisecond)
				return nil, errors.New("backup failed")
			}),
			delay: time.Hour,
		}
		c := &Client{Config: staticConfig{url: "https://hub"}, HTTP: &http.Client{Transport: h}}
		timings := newTimingsWithClock(clock)
		ctx := WithTimings(t.Context(), timings)
		if err := c.Do(ctx, http.MethodPost, "/v1/sessions", SessionRequest{}, nil); err == nil {
			t.Fatal("expected failure")
		}
		snap := timings.Snapshot()
		if snap == nil || calls.Load() != 2 || snap.Attempt != 1 || snap.Phase != PhaseFirstByte || snap.FirstByteMS == nil || *snap.FirstByteMS != 3 {
			t.Fatalf("calls=%d snapshot=%+v", calls.Load(), snap)
		}
	})

	t.Run("backup winning body read reports attempt 2", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"partial":`))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(release)
		var calls atomic.Int32
		h := hedge{
			primary: tripFunc(stalled),
			backup: tripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return srv.Client().Transport.RoundTrip(r)
			}),
			delay: 15 * time.Millisecond,
		}
		c := &Client{Config: staticConfig{url: srv.URL}, HTTP: &http.Client{Transport: h}}
		timings := NewTimings()
		ctx, cancel := context.WithCancel(WithTimings(t.Context(), timings))
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.Do(ctx, http.MethodPost, "/v1/sessions", SessionRequest{}, nil)
		}()
		snap := waitPhaseAndCancel(t, timings, PhaseRead, cancel, done)
		if calls.Load() != 1 || snap.Attempt != 2 || snap.Phase != PhaseRead || snap.ReadMS == nil {
			t.Fatalf("calls=%d snapshot=%+v", calls.Load(), snap)
		}
	})

	t.Run("sentOnce returns to local after reading answer", func(t *testing.T) {
		h := hedge{
			primary: tripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 502, Body: io.NopCloser(strings.NewReader("bad")), Header: http.Header{}}, nil
			}),
			backup: tripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("backup must not run for sentOnce")
				return nil, nil
			}),
			delay: time.Millisecond,
		}
		c := &Client{Config: staticConfig{url: "https://hub"}, HTTP: &http.Client{Transport: h}}
		timings := NewTimings()
		_, err := c.Reconcile(WithTimings(t.Context(), timings), ReconcileRequest{})
		if err == nil {
			t.Fatal("expected 502 error")
		}
		snap := timings.Snapshot()
		if snap == nil || snap.Attempt != 1 || snap.Phase != PhaseLocal || snap.ReadMS == nil {
			t.Fatalf("sentOnce snapshot = %+v", snap)
		}
	})

	t.Run("sentOnce transport error freezes attempt 1", func(t *testing.T) {
		var mu sync.Mutex
		now := time.Unix(300, 0)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		h := hedge{
			primary: tripFunc(func(r *http.Request) (*http.Response, error) {
				if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.WroteRequest != nil {
					tr.WroteRequest(httptrace.WroteRequestInfo{})
				}
				mu.Lock()
				now = now.Add(5 * time.Millisecond)
				mu.Unlock()
				return nil, errors.New("sentOnce failed")
			}),
			backup: tripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("backup must not run for sentOnce")
				return nil, nil
			}),
			delay: time.Millisecond,
		}
		c := &Client{Config: staticConfig{url: "https://hub"}, HTTP: &http.Client{Transport: h}}
		timings := newTimingsWithClock(clock)
		_, err := c.Reconcile(WithTimings(t.Context(), timings), ReconcileRequest{})
		if err == nil {
			t.Fatal("expected sentOnce error")
		}
		mu.Lock()
		now = now.Add(25 * time.Millisecond)
		mu.Unlock()
		snap := timings.Snapshot()
		if snap == nil || snap.Attempt != 1 || snap.Phase != PhaseFirstByte || snap.FirstByteMS == nil || *snap.FirstByteMS != 5 || snap.LocalMS == nil || *snap.LocalMS != 25 {
			t.Fatalf("sentOnce error snapshot = %+v", snap)
		}
	})

	t.Run("Client.Do failing body read resumes local_ms and keeps read phase", func(t *testing.T) {
		var mu sync.Mutex
		now := time.Unix(400, 0)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			mu.Lock()
			now = now.Add(d)
			mu.Unlock()
		}
		rt := tripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body: &failingBody{read: func() error {
					advance(4 * time.Millisecond)
					return errors.New("body read failed")
				}},
			}, nil
		})
		c := &Client{Config: staticConfig{url: "https://hub"}, HTTP: &http.Client{Transport: rt}}
		timings := newTimingsWithClock(clock)
		advance(7 * time.Millisecond)
		if err := c.Do(WithTimings(t.Context(), timings), http.MethodPost, "/v1/claims/touch", map[string]string{}, nil); err == nil {
			t.Fatal("expected read error")
		}
		advance(11 * time.Millisecond)
		snap := timings.Snapshot()
		if snap == nil || snap.Phase != PhaseRead || snap.ReadMS == nil || *snap.ReadMS != 4 || snap.LocalMS == nil || *snap.LocalMS != 18 {
			t.Fatalf("failing body snapshot = %+v", snap)
		}
	})
}

type failingBody struct{ read func() error }

func (b *failingBody) Read([]byte) (int, error) { return 0, b.read() }
func (b *failingBody) Close() error             { return nil }

func TestRequestTimingsConcurrentCallbacksDoNotRaceOrBlock(t *testing.T) {
	timings := NewTimings()
	timings.BeginRequest()
	a := timings.StartAttempt(1)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			span := id % spanCount
			a.begin(span)
			_ = timings.Snapshot()
			a.finish(span, false)
		}(i)
	}
	wg.Wait()
	snap := timings.Snapshot()
	if snap == nil || snap.Attempt != 1 || snap.LocalMS == nil {
		t.Fatalf("unexpected concurrent snapshot: %+v", snap)
	}
}

func requireLocalTimings(t *testing.T, snap *RequestTimings, total int64, want map[string]int64) {
	t.Helper()
	if snap == nil || snap.LocalMS == nil || *snap.LocalMS != total || snap.Local == nil {
		t.Fatalf("want local timings with local_ms=%d, got %+v", total, snap)
	}
	raw, err := json.Marshal(snap.Local)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]int64
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(fields, want) {
		t.Fatalf("local breakdown = %s, want %v", raw, want)
	}
	var sum int64
	for name, value := range fields {
		if strings.HasSuffix(name, "_ms") {
			sum += value
		}
	}
	if sum != total {
		t.Fatalf("local durations sum to %d, want local_ms=%d", sum, total)
	}
}

func TestRequestTimingsLocalBreakdownCountsUnclassifiedTime(t *testing.T) {
	now := time.Unix(100, 0)
	timings := newTimingsWithClock(func() time.Time { return now })
	now = now.Add(3 * time.Millisecond)
	invalid := localSpanCount + 1
	timings.BeginLocal(invalid)
	timings.SwitchLocal(invalid, LocalRepo)
	timings.EndLocal(invalid)
	requireLocalTimings(t, timings.Snapshot(), 3, map[string]int64{"other_ms": 3})
}

func TestRequestTimingsLocalBreakdownUsesExclusiveWholeMilliseconds(t *testing.T) {
	now := time.Unix(100, 0)
	timings := newTimingsWithClock(func() time.Time { return now })
	advance := func(d time.Duration) { now = now.Add(d) }

	advance(300 * time.Microsecond)
	timings.BeginLocal(LocalInput)
	advance(1700 * time.Microsecond)
	timings.EndLocal(LocalInput)
	timings.BeginLocal(LocalRepo)
	advance(2600 * time.Microsecond)
	timings.EndLocal(LocalRepo)

	// A lock inside process lookup inside state work steals time from both enclosing
	// categories. A nested lock span keeps the category active until both spans end.
	timings.BeginLocal(LocalState)
	advance(1400 * time.Microsecond)
	timings.BeginLocal(LocalClientProc)
	advance(2200 * time.Microsecond)
	timings.BeginLocal(LocalLockWait)
	advance(600 * time.Microsecond)
	timings.BeginLocal(LocalLockWait)
	advance(1200 * time.Microsecond)
	requireLocalTimings(t, timings.Snapshot(), 10, map[string]int64{
		"input_ms": 1, "repo_ms": 2, "state_ms": 1, "client_proc_ms": 2, "lock_wait_ms": 1, "other_ms": 3,
	})
	timings.EndLocal(LocalLockWait)
	advance(400 * time.Microsecond)
	timings.EndLocal(LocalLockWait)
	advance(500 * time.Microsecond)
	timings.EndLocal(LocalClientProc)
	advance(1100 * time.Microsecond)

	timings.BeginLocal(LocalGitStatusStart)
	advance(600 * time.Microsecond)
	timings.SwitchLocal(LocalGitStatusStart, LocalGitStatusRun)
	advance(3900 * time.Microsecond)
	timings.EndLocal(LocalGitStatusRun)

	timings.BeginLocal(LocalGitLinks)
	advance(1400 * time.Microsecond)
	timings.EndLocal(LocalGitLinks)
	timings.BeginLocal(LocalGitDiff)
	advance(2400 * time.Microsecond)
	timings.EndLocal(LocalGitDiff)
	advance(400 * time.Microsecond)
	timings.EndLocal(LocalState)

	// A second git-status attempt fails to start and increments the count without opening
	// another run span. Its sub-millisecond start time is present on the wire as zero.
	timings.BeginLocal(LocalGitStatusStart)
	advance(200 * time.Microsecond)
	timings.EndLocal(LocalGitStatusStart)
	advance(900 * time.Microsecond)

	requireLocalTimings(t, timings.Snapshot(), 21, map[string]int64{
		"input_ms": 1, "repo_ms": 2, "state_ms": 2, "client_proc_ms": 2, "lock_wait_ms": 2,
		"git_status_count": 2, "git_status_start_ms": 0, "git_status_run_ms": 3,
		"git_links_count": 1, "git_links_ms": 1, "git_diff_count": 1, "git_diff_ms": 2,
		"other_ms": 6,
	})
}

func TestRequestTimingsLocalBreakdownClipsToLocalIntervalsAcrossFallback(t *testing.T) {
	now := time.Unix(100, 0)
	timings := newTimingsWithClock(func() time.Time { return now })
	advance := func(ms int) { now = now.Add(time.Duration(ms) * time.Millisecond) }

	timings.BeginLocal(LocalState)
	advance(3)
	timings.BeginRequest()
	failed := timings.StartAttempt(1)
	failed.begin(spanTLS)
	advance(5)

	// This repository lookup starts during the request. Only its tail after the
	// failure belongs to local_ms.
	timings.BeginLocal(LocalRepo)
	advance(7)
	failed.freeze()
	timings.resumeLocal(false)
	advance(4)
	timings.EndLocal(LocalRepo)

	// A busy attempt must still suppress the snapshot even when local timing is available.
	failed.mu.Lock()
	busy := timings.Snapshot()
	failed.mu.Unlock()
	if busy != nil {
		t.Fatalf("expected no snapshot under attempt lock, got %+v", busy)
	}
	snap := timings.Snapshot()
	requireLocalTimings(t, snap, 7, map[string]int64{"repo_ms": 4, "state_ms": 3, "other_ms": 0})
	if snap.Phase != PhaseTLS || snap.Attempt != 1 || snap.TLSMS == nil || *snap.TLSMS != 12 {
		t.Fatalf("failed request snapshot = %+v", snap)
	}

	// A fallback resets the network metrics while keeping the local breakdown.
	timings.BeginRequest()
	snap = timings.Snapshot()
	requireLocalTimings(t, snap, 7, map[string]int64{"repo_ms": 4, "state_ms": 3, "other_ms": 0})
	if snap.Phase != PhaseLocal || snap.Attempt != 0 || snap.TLSMS != nil {
		t.Fatalf("fallback reset snapshot = %+v", snap)
	}

	answered := timings.StartAttempt(1)
	timings.SelectWinner(answered)
	timings.BeginLocal(LocalGitDiff)
	timings.beginRead()
	advance(8)
	timings.EndLocal(LocalGitDiff)
	timings.endRead()
	timings.resumeLocal(true)
	advance(5)
	timings.EndLocal(LocalState)

	snap = timings.Snapshot()
	requireLocalTimings(t, snap, 12, map[string]int64{
		"repo_ms": 4, "state_ms": 8, "git_diff_count": 1, "git_diff_ms": 0, "other_ms": 0,
	})
	if snap.Phase != PhaseLocal || snap.Attempt != 1 || snap.TLSMS != nil || snap.ReadMS == nil || *snap.ReadMS != 8 {
		t.Fatalf("completed fallback snapshot = %+v", snap)
	}
}
