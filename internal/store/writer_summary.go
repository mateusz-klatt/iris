package store

import (
	"context"
	"sync"
	"time"
)

// WriterDuration keeps elapsed time at full precision until the hub formats it.
type WriterDuration struct {
	Total, Max time.Duration
}

func (d *WriterDuration) add(elapsed time.Duration) {
	d.Total += elapsed
	d.Max = max(d.Max, elapsed)
}

// WriterSummary counts completed attempts to take the writer. Canceled and
// DeadlineExceeded cover only callers that left the queue without acquiring it.
// Wait and its thresholds cover acquisitions, including failed writes.
type WriterSummary struct {
	Operation                            string
	Acquired, Canceled, DeadlineExceeded int64
	WaitOver100MS, WaitOver500MS, Slow   int64
	// WithDeadline and Late count successful commits with a known store deadline.
	Committed, WithDeadline, Late                  int64
	Wait, AbandonedWait, Held, Begin, Body, Commit WriterDuration
}

// A caller that left the queue must never wait for the writer to report it.
// The summary lock protects only counters. No I/O or callbacks run under it.
type writerSummaries struct {
	mu     sync.Mutex
	groups [4]WriterSummary
}

// group is called under mu. Keep the labels fixed even for unknown operations.
func (w *writerSummaries) group(operation string) *WriterSummary {
	switch operation {
	case "reconcile", "reconcile_scoped":
		return &w.groups[0]
	case "heartbeat":
		return &w.groups[1]
	case "sweep_history":
		return &w.groups[2]
	default:
		return &w.groups[3]
	}
}

func (w *writerSummaries) abandoned(operation string, wait time.Duration, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	g := w.group(operation)
	g.AbandonedWait.add(wait)
	if err == context.DeadlineExceeded {
		g.DeadlineExceeded++
	} else {
		g.Canceled++
	}
}

func (w *writerSummaries) acquired(ctx context.Context, timing SlowWrite, finished time.Time) {
	deadline, known := ctx.Deadline()
	w.mu.Lock()
	defer w.mu.Unlock()
	g := w.group(timing.Operation)
	g.Acquired++
	g.Wait.add(timing.Wait)
	g.Held.add(timing.Held)
	g.Begin.add(timing.Begin)
	g.Body.add(timing.Body)
	g.Commit.add(timing.Commit)
	if timing.Wait > 100*time.Millisecond {
		g.WaitOver100MS++
	}
	if timing.Wait > slowWriteThreshold {
		g.WaitOver500MS++
	}
	if timing.Held > slowWriteThreshold {
		g.Slow++
	}
	if !timing.Failed {
		g.Committed++
		if known {
			g.WithDeadline++
			if finished.After(deadline) {
				g.Late++
			}
		}
	}
}

// DrainWriterSummaries starts a new interval and returns only the previous
// interval's nonempty groups. A write in progress belongs to a later interval.
func (s *Store) DrainWriterSummaries() []WriterSummary {
	w := &s.writerStats
	w.mu.Lock()
	groups := w.groups
	w.groups = [4]WriterSummary{}
	w.mu.Unlock()

	var result []WriterSummary
	for i, name := range [...]string{"reconcile", "heartbeat", "sweep_history", "other"} {
		g := groups[i]
		if g.Acquired+g.Canceled+g.DeadlineExceeded != 0 {
			g.Operation = name
			result = append(result, g)
		}
	}
	return result
}
