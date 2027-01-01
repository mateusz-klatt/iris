package store

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNoteQuotaAdmission(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	req := noteActor(h.open(t, "alpha"))
	req.Task, req.Text, req.Stream, req.CreationGeneration = "next", "text", "obsolete", "stale"
	writes := 0
	ctx := WithLockObserver(WithAuthorization(t.Context(), h.home), func(time.Duration, time.Duration) { writes++ })
	// Invalid actors are refused before admission. A stale stream, however,
	// can be diagnosed only in the writer and counts as an attempt.
	lost := req
	lost.Generation++
	for range 7 {
		refuseNote(t, s, ctx, "handoffs/record", lost, "lost")
	}
	for range 6 {
		refuseNote(t, s, ctx, "handoffs/record", req, "stale_stream")
		h.clock.advance(1500 * time.Millisecond)
	}
	checkWait := func(seconds int64) {
		t.Helper()
		e := refuseNote(t, s, ctx, "handoffs/record", req, "rate_limited")
		if e.Details.(map[string]any)["retry_after_s"] != seconds {
			t.Fatal("incorrect retry", e.Details)
		}
	}
	checkWait(51)
	h.clock.advance(50999 * time.Millisecond)
	checkWait(1)
	if writes != 6 {
		t.Fatalf("queued %d writers, expected six", writes)
	}
	h.clock.advance(time.Millisecond)
	refuseNote(t, s, ctx, "handoffs/record", req, "stale_stream")
	checkWait(2)
	if writes != 7 {
		t.Fatalf("writer count at rolling minute: %d", writes)
	}
	browser := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, h.member))
	req.ExecutionID, req.Generation, req.RepositoryID = "", 0, h.repos["alpha"]
	for range 8 {
		refuseNote(t, s, browser, "handoffs/record", req, "stale_stream")
	}
}

func TestNoteQuotaBoundsAndConcurrency(t *testing.T) {
	var l noteWriteLimits
	c := &fakeClock{}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			err := l.charge(c, "grant:one")
			if err == nil {
				accepted.Add(1)
			} else if err.(*Error).Code != "rate_limited" {
				t.Errorf("unexpected refusal: %v", err)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 6 {
		t.Fatalf("concurrent grants took %d slots", accepted.Load())
	}
	for i := 1; i < maxNoteWriters; i++ {
		if err := l.charge(c, fmt.Sprintf("execution:%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	machineTestError(t, l.charge(c, "grant:two"), "temporarily_unavailable", "")
	machineTestError(t, l.charge(c, "grant:one"), "rate_limited", "")
	c.advance(time.Minute)
	if err := l.charge(c, "grant:two"); err != nil || len(l.slots) != 1 {
		t.Fatalf("expired actors retained: %v (%d)", err, len(l.slots))
	}
}
