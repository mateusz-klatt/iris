package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRequestTimingsJSONDistinguishesStartedZeroFromOmitted(t *testing.T) {
	timings := NewTimings()
	timings.BeginRequest()
	a := timings.StartAttempt(1)
	a.begin(spanConnect)
	a.finish(spanConnect)
	// Duplicate begin/finish calls are harmless no-ops.
	a.begin(spanConnect)
	a.begin(spanConnect)
	a.finish(spanConnect)
	a.finish(spanConnect)
	timings.SelectWinner(a)

	snap := timings.Snapshot()
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["phase"] != PhaseConnect || fields["attempt"] != float64(1) {
		t.Fatalf("unexpected phase/attempt: %s", raw)
	}
	if _, ok := fields["local_ms"]; !ok {
		t.Fatalf("expected started local_ms in %s", raw)
	}
	if _, ok := fields["connect_ms"]; !ok {
		t.Fatalf("expected started connect_ms (0 is kept) in %s", raw)
	}
	for _, omitted := range []string{"dns_ms", "tls_ms", "first_byte_ms", "read_ms"} {
		if _, ok := fields[omitted]; ok {
			t.Fatalf("unstarted %s must be omitted from %s", omitted, raw)
		}
	}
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
		resolver := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		dialer := &net.Dialer{Resolver: resolver}
		tr := &http.Transport{DialContext: dialer.DialContext}
		defer tr.CloseIdleConnections()
		c := &Client{Config: staticConfig{url: "https://stalled.invalid:1"}, HTTP: &http.Client{Transport: tr}}
		timings := NewTimings()
		ctx, cancel := context.WithTimeout(WithTimings(t.Context(), timings), 40*time.Millisecond)
		defer cancel()
		_ = c.Do(ctx, http.MethodGet, "/v1/status", nil, nil)
		snap := timings.Snapshot()
		if snap.Phase != PhaseDNS || snap.DNSMS == nil || snap.ConnectMS != nil || snap.TLSMS != nil || snap.FirstByteMS != nil || snap.ReadMS != nil {
			t.Fatalf("dns snapshot = %+v", snap)
		}
	})

	t.Run("connect", func(t *testing.T) {
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		defer tr.CloseIdleConnections()
		c := &Client{Config: staticConfig{url: "http://127.0.0.1:1"}, HTTP: &http.Client{Transport: tr}}
		timings := NewTimings()
		ctx, cancel := context.WithTimeout(WithTimings(t.Context(), timings), 40*time.Millisecond)
		defer cancel()
		_ = c.Do(ctx, http.MethodGet, "/v1/status", nil, nil)
		snap := timings.Snapshot()
		if snap.Phase != PhaseConnect || snap.ConnectMS == nil || snap.TLSMS != nil || snap.FirstByteMS != nil || snap.ReadMS != nil {
			t.Fatalf("connect snapshot = %+v", snap)
		}
	})

	t.Run("tls", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		release := make(chan struct{})
		defer close(release)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			<-release
		}()
		c := &Client{Config: staticConfig{url: "https://" + ln.Addr().String()}, HTTP: &http.Client{Transport: newTransport()}}
		timings := NewTimings()
		ctx, cancel := context.WithTimeout(WithTimings(t.Context(), timings), 60*time.Millisecond)
		defer cancel()
		_ = c.Do(ctx, http.MethodGet, "/v1/status", nil, nil)
		snap := timings.Snapshot()
		if snap.Phase != PhaseTLS || snap.ConnectMS == nil || snap.TLSMS == nil || snap.FirstByteMS != nil || snap.ReadMS != nil {
			t.Fatalf("tls snapshot = %+v", snap)
		}
	})

	t.Run("first_byte", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		c := &Client{Config: staticConfig{url: srv.URL}, HTTP: srv.Client()}
		timings := NewTimings()
		ctx, cancel := context.WithTimeout(WithTimings(t.Context(), timings), 60*time.Millisecond)
		defer cancel()
		_ = c.Do(ctx, http.MethodPost, "/v1/claims/touch", map[string]string{}, nil)
		snap := timings.Snapshot()
		if snap.Phase != PhaseFirstByte || snap.ConnectMS == nil || snap.FirstByteMS == nil || snap.ReadMS != nil {
			t.Fatalf("first_byte snapshot = %+v", snap)
		}
	})

	t.Run("read", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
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
		c := &Client{Config: staticConfig{url: srv.URL}, HTTP: srv.Client()}
		timings := NewTimings()
		ctx, cancel := context.WithTimeout(WithTimings(t.Context(), timings), 80*time.Millisecond)
		defer cancel()
		_ = c.Do(ctx, http.MethodPost, "/v1/claims/touch", map[string]string{}, nil)
		snap := timings.Snapshot()
		if snap.Phase != PhaseRead || snap.ConnectMS == nil || snap.FirstByteMS == nil || snap.ReadMS == nil {
			t.Fatalf("read snapshot = %+v", snap)
		}
	})
}

func TestRequestTimingsWithHedgeAndSentOnce(t *testing.T) {
	t.Run("both fail keeps attempt 1", func(t *testing.T) {
		var calls atomic.Int32
		h := hedge{
			primary: tripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("primary failed")
			}),
			backup: tripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("backup failed")
			}),
			delay: time.Millisecond,
		}
		c := &Client{Config: staticConfig{url: "https://hub"}, HTTP: &http.Client{Transport: h}}
		timings := NewTimings()
		ctx := WithTimings(t.Context(), timings)
		if err := c.Do(ctx, http.MethodPost, "/v1/sessions", SessionRequest{}, nil); err == nil {
			t.Fatal("expected failure")
		}
		snap := timings.Snapshot()
		if calls.Load() != 2 || snap.Attempt != 1 {
			t.Fatalf("calls=%d snapshot=%+v", calls.Load(), snap)
		}
	})

	t.Run("backup winning body read reports attempt 2", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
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
		ctx, cancel := context.WithTimeout(WithTimings(t.Context(), timings), 120*time.Millisecond)
		defer cancel()
		_ = c.Do(ctx, http.MethodPost, "/v1/sessions", SessionRequest{}, nil)
		snap := timings.Snapshot()
		if calls.Load() != 1 || snap.Attempt != 2 || snap.Phase != PhaseRead || snap.ReadMS == nil {
			t.Fatalf("calls=%d snapshot=%+v", calls.Load(), snap)
		}
	})

	t.Run("sentOnce uses attempt 1", func(t *testing.T) {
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
		if snap.Attempt != 1 || snap.Phase != PhaseRead || snap.ReadMS == nil {
			t.Fatalf("sentOnce snapshot = %+v", snap)
		}
	})
}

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
			a.finish(span)
		}(i)
	}
	wg.Wait()
	snap := timings.Snapshot()
	if snap.Attempt != 1 || snap.LocalMS == nil {
		t.Fatalf("unexpected concurrent snapshot: %+v", snap)
	}
}
