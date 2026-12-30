package hubclient

import (
	"context"
	"net/http/httptrace"
	"testing"
	"time"
)

func TestReconcileDialTraceStopsAtFirstConnection(t *testing.T) {
	now := time.Unix(100, 0)
	timings := newTimingsWithClock(func() time.Time { return now })
	timings.BeginRequest()
	a := timings.StartAttempt(1)
	tr := httptrace.ContextClientTrace(a.withTrace(context.Background()))
	tr.DNSStart(httptrace.DNSStartInfo{})
	now = now.Add(hedgeDelay)
	tr.DNSStart(httptrace.DNSStartInfo{})
	now = now.Add(5 * time.Millisecond)
	tr.DNSDone(httptrace.DNSDoneInfo{})
	tr.ConnectStart("tcp", "hub")
	now = now.Add(8 * time.Millisecond)
	tr.ConnectDone("tcp", "hub", nil)
	tr.WroteRequest(httptrace.WroteRequestInfo{})
	now = now.Add(37 * time.Millisecond)
	// A pending lookup and late callbacks on the discarded connection
	// must not extend DNS time or hide the wait for the hub's answer.
	tr.DNSDone(httptrace.DNSDoneInfo{Err: context.Canceled})
	tr.DNSStart(httptrace.DNSStartInfo{})
	now = now.Add(10 * time.Millisecond)
	tr.DNSDone(httptrace.DNSDoneInfo{Err: context.Canceled})
	got := timings.Snapshot()
	if got.Attempt != 1 || got.Phase != PhaseFirstByte {
		t.Fatalf("attempt %d phase %s, want attempt 1 waiting for the first byte", got.Attempt, got.Phase)
	}
	for _, span := range []struct {
		phase string
		ms    *int64
		want  int64
	}{
		{PhaseDNS, got.DNSMS, hedgeDelay.Milliseconds() + 13},
		{PhaseConnect, got.ConnectMS, 8},
		{PhaseFirstByte, got.FirstByteMS, 47},
	} {
		if span.ms == nil {
			t.Errorf("missing duration for %s", span.phase)
		} else if *span.ms != span.want {
			t.Errorf("%s took %d ms, want %d ms", span.phase, *span.ms, span.want)
		}
	}
}
