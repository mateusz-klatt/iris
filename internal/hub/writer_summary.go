package hub

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

// StartWriterSummaries discards startup work before serve launches the sweep
// and search workers. The returned function stops reporting and joins the
// worker even if serving failed before the parent context ended.
func (h *Hub) StartWriterSummaries(ctx context.Context) func() {
	h.store.DrainWriterSummaries()
	h.store.DrainShellReads()
	start := time.Now()
	ctx, cancel := context.WithCancel(ctx)
	timer := time.NewTimer(time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				now := time.Now()
				for _, summary := range h.store.DrainWriterSummaries() {
					h.logWriterSummary(summary, now.Sub(start))
				}
				if reads := h.store.DrainShellReads(); len(reads) > 0 {
					h.logShellReads(reads, now.Sub(start))
				}
				start = now
				// A slow log sink extends the next interval. Never catch up
				// with a burst of reports.
				timer.Reset(time.Minute)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (h *Hub) logShellReads(reads []store.ShellReadCount, interval time.Duration) {
	var counts strings.Builder
	for _, read := range reads {
		fmt.Fprintf(&counts, " %s=%d", read.Outcome, read.Count)
	}
	h.logger().Printf("shell read summary: interval_ms=%d%s", interval.Milliseconds(), counts.String())
}

func (h *Hub) logWriterSummary(s store.WriterSummary, interval time.Duration) {
	h.logger().Printf("writer summary: operation=%s interval_ms=%d acquired=%d canceled=%d deadline_exceeded=%d"+
		" slow=%d committed=%d with_deadline=%d late=%d wait_over_100ms=%d wait_over_500ms=%d"+
		" wait_total_ms=%d wait_max_ms=%d abandoned_wait_total_ms=%d abandoned_wait_max_ms=%d"+
		" held_total_ms=%d held_max_ms=%d begin_total_ms=%d begin_max_ms=%d"+
		" body_total_ms=%d body_max_ms=%d commit_total_ms=%d commit_max_ms=%d",
		s.Operation, interval.Milliseconds(), s.Acquired, s.Canceled, s.DeadlineExceeded,
		s.Slow, s.Committed, s.WithDeadline, s.Late, s.WaitOver100MS, s.WaitOver500MS,
		s.Wait.Total.Milliseconds(), s.Wait.Max.Milliseconds(), s.AbandonedWait.Total.Milliseconds(), s.AbandonedWait.Max.Milliseconds(),
		s.Held.Total.Milliseconds(), s.Held.Max.Milliseconds(), s.Begin.Total.Milliseconds(), s.Begin.Max.Milliseconds(),
		s.Body.Total.Milliseconds(), s.Body.Max.Milliseconds(), s.Commit.Total.Milliseconds(), s.Commit.Max.Milliseconds())
}
