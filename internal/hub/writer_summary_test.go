package hub

import (
	"bytes"
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestWriterSummaryLogUsesFixedFieldsAndWholeMilliseconds(t *testing.T) {
	var out bytes.Buffer
	h := &Hub{Log: log.New(&out, "", 0)}
	h.logWriterSummary(store.WriterSummary{
		Operation: "heartbeat", Acquired: 20, Canceled: 2, DeadlineExceeded: 3,
		Slow: 4, Committed: 15, WithDeadline: 12, Late: 1, WaitOver100MS: 9, WaitOver500MS: 5,
		Wait:          store.WriterDuration{Total: 5000*time.Millisecond + 900*time.Microsecond, Max: 800 * time.Millisecond},
		AbandonedWait: store.WriterDuration{Total: 300 * time.Millisecond, Max: 90 * time.Millisecond},
		Held:          store.WriterDuration{Total: 4200 * time.Millisecond, Max: 880 * time.Millisecond},
		Begin:         store.WriterDuration{Total: 11 * time.Millisecond, Max: 4 * time.Millisecond},
		Body:          store.WriterDuration{Total: 130 * time.Millisecond, Max: 23 * time.Millisecond},
		Commit:        store.WriterDuration{Total: 4000 * time.Millisecond, Max: 862 * time.Millisecond},
	}, 61*time.Second)
	want := "writer summary: operation=heartbeat interval_ms=61000 acquired=20 canceled=2 deadline_exceeded=3" +
		" slow=4 committed=15 with_deadline=12 late=1 wait_over_100ms=9 wait_over_500ms=5" +
		" wait_total_ms=5000 wait_max_ms=800 abandoned_wait_total_ms=300 abandoned_wait_max_ms=90" +
		" held_total_ms=4200 held_max_ms=880 begin_total_ms=11 begin_max_ms=4" +
		" body_total_ms=130 body_max_ms=23 commit_total_ms=4000 commit_max_ms=862\n"
	if got := out.String(); got != want {
		t.Fatalf("writer summary = %q, want %q", got, want)
	}
}

func TestWriterSummariesExcludeStartupAndLimitOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, server := idleMemoryHubClock(t, &generationClock{now: time.Unix(1800000000, 0)})
		id := register(t, server, 1)["execution_id"].(string)
		// A reconcile before the first interval belongs to no report.
		if _, err := h.store.Call(t.Context(), "reconcile", store.Request{ExecutionID: id, Generation: 1, Kind: "before"}); err != nil {
			t.Fatal(err)
		}
		var out summaryLog
		h.Log = log.New(&out, "", 0)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stop := h.StartWriterSummaries(ctx)
		defer stop()
		if got := h.store.DrainWriterSummaries(); len(got) != 0 {
			t.Fatalf("startup counts remained after StartWriterSummaries returned: %v", got)
		}
		if got := h.store.DrainShellReads(); len(got) != 0 {
			t.Fatalf("startup reads remained after StartWriterSummaries returned: %v", got)
		}
		advance := func() {
			time.Sleep(time.Minute)
			synctest.Wait()
		}
		advance()
		for range 3 {
			if _, err := h.store.Call(t.Context(), "heartbeat", store.Request{ExecutionID: id, Generation: 1, Source: "shim"}); err != nil {
				t.Fatal(err)
			}
		}
		const private = "private-input"
		if _, err := h.store.Call(t.Context(), "reconcile", store.Request{
			ExecutionID: id, Generation: 1, Kind: "before", Status: map[string]string{private: " M"},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.Call(t.Context(), private, store.Request{}); err == nil {
			t.Fatal("unknown operation succeeded")
		}
		if _, err := h.store.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
		if out.String() != "" {
			t.Fatalf("startup, empty window or individual writes logged: %s", &out)
		}
		advance()
		got := out.String()
		if strings.Count(got, "\n") != 5 || strings.Contains(got, private) || strings.Contains(got, id) {
			t.Fatalf("unbounded output or private data: %s", got)
		}
		for _, fields := range []string{
			"reconcile interval_ms=60000 acquired=1 ",
			"heartbeat interval_ms=60000 acquired=3 ",
			"sweep_history interval_ms=60000 acquired=1 ",
			"other interval_ms=60000 ",
		} {
			if !strings.Contains(got, "writer summary: operation="+fields) {
				t.Fatalf("missing %q in %s", fields, got)
			}
		}
		// The call carries no host credential, so the read path refuses it.
		if want := "shell read summary: interval_ms=60000 hit=0 request=0 credential=1 no_session=0 identity=0" +
			" lease=0 stale=0 checkout=0 other_checkout=0 shared=0 claim=0 baseline=0 status=0 path=0" +
			" expiry=0 read_error=0\n"; !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
		advance()
		if out.String() != got {
			t.Fatalf("repeated a drained window: %s", &out)
		}
		cancel()
		synctest.Wait()
		if _, err := h.store.Call(t.Context(), "status", store.Request{}); err != nil {
			t.Fatal(err)
		}
		advance()
		if out.String() != got {
			t.Fatalf("reported after parent cancellation: %s", &out)
		}
	})
}

// Advancing virtual time does not synchronize a read with the next log write.
type summaryLog struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	delay time.Duration
}

func (l *summaryLog) Write(p []byte) (int, error) {
	time.Sleep(l.delay)
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *summaryLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func TestWriterSummariesStopWaitsForLogAndCountsElapsedTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := idleMemoryHub(t)
		out := summaryLog{delay: time.Second}
		h.Log = log.New(&out, "", 0)
		stop := h.StartWriterSummaries(t.Context())
		defer stop()
		for _, elapsed := range []time.Duration{time.Minute, 61 * time.Second} {
			if _, err := h.store.Call(t.Context(), "status", store.Request{}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(elapsed)
			synctest.Wait()
		}
		// The second write to the log is still in progress when serve fails.
		stop()
		if got := out.String(); strings.Count(got, "\n") != 2 || !strings.Contains(got, "interval_ms=61000 ") {
			t.Fatalf("stop did not join both reports with their actual elapsed time: %s", got)
		}
	})
}
