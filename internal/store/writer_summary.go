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

// ShellReadCount is how many reconciles the read path ended with one outcome:
// "hit", or the reason that sent the call to the writer. The names are fixed.
type ShellReadCount struct {
	Outcome string
	Count   int64
}

// The lock protects only counters, as in writerSummaries.
type shellReadCounts struct {
	mu     sync.Mutex
	counts [len(shellReadNames)]int64
}

func (c *shellReadCounts) add(outcome shellReadOutcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counts[outcome]++
}

// DrainShellReads starts a new interval and returns every outcome of the
// previous one in a fixed order, or nothing if the read path was not asked.
func (s *Store) DrainShellReads() []ShellReadCount {
	c := &s.shellReads
	c.mu.Lock()
	counts := c.counts
	c.counts = [len(shellReadNames)]int64{}
	c.mu.Unlock()

	var total int64
	result := make([]ShellReadCount, len(counts))
	for i, count := range counts {
		total += count
		result[i] = ShellReadCount{Outcome: shellReadNames[i], Count: count}
	}
	if total == 0 {
		return nil
	}
	return result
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
