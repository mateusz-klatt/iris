package store

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func requireWriterSummaries(t *testing.T, s *Store, want ...WriterSummary) {
	t.Helper()
	got := s.DrainWriterSummaries()
	if len(got) != len(want) {
		t.Fatalf("drained %+v, want %+v", got, want)
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Fatalf("missing summary %+v in %+v", w, got)
		}
	}
}

func TestWriterSummariesAbandonedWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := testStore(t)
		s.DrainWriterSummaries() // Discard startup work.
		before := s.TransactionCount()
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, tc := range []struct {
			wait time.Duration
			err  error
		}{
			{600 * time.Millisecond, context.DeadlineExceeded},
			{200 * time.Millisecond, context.Canceled},
		} {
			ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
			if tc.err == context.Canceled {
				time.AfterFunc(tc.wait, cancel)
			}
			var observed int
			ctx = WithLockObserver(ctx, func(wait, held time.Duration) {
				observed++
				if wait != tc.wait || held != 0 {
					t.Errorf("observer got wait %v and hold %v, want %v and zero", wait, held, tc.wait)
				}
			})
			err := s.transact(ctx, "heartbeat", func(*transaction) error {
				t.Fatal("abandoned transaction ran")
				return nil
			})
			cancel()
			if !errors.Is(err, tc.err) || observed != 1 || s.TransactionCount() != before {
				t.Fatalf("queued writer returned %v, observations %d, transactions %d -> %d", err, observed, before, s.TransactionCount())
			}
		}
		// Draining must work while the original writer still owns the lock.
		requireWriterSummaries(t, s, WriterSummary{
			Operation: "heartbeat", Canceled: 1, DeadlineExceeded: 1,
			AbandonedWait: WriterDuration{Total: 800 * time.Millisecond, Max: 600 * time.Millisecond},
		})
		requireWriterSummaries(t, s)
	})
}

func TestWriterSummariesThresholdsAndObserver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := testStore(t)
		s.DrainWriterSummaries()
		const ms = time.Millisecond
		var observed bool
		for _, tc := range []struct {
			op         string
			wait, hold time.Duration
		}{
			{"reconcile", 100 * ms, 500 * ms},
			{"reconcile_scoped", 500 * ms, 0},
			{"reconcile", 500*ms + 1, 0},
			{"reconcile_scoped", 100*ms + 1, 500*ms + 1},
		} {
			ctx := t.Context()
			if tc.hold > 500*ms {
				ctx = WithLockObserver(ctx, func(wait, held time.Duration) {
					requireWriterUnlocked(t, s)
					observed = true
					if wait != tc.wait || held != tc.hold {
						t.Errorf("observer got %v, %v, want %v, %v", wait, held, tc.wait, tc.hold)
					}
					// The callback can already drain the transaction it observes.
					heldTimes := WriterDuration{Total: 1000*ms + 1, Max: 500*ms + 1}
					requireWriterSummaries(t, s, WriterSummary{
						Operation: "reconcile", Acquired: 4, Committed: 4, Slow: 1,
						WaitOver100MS: 3, WaitOver500MS: 1,
						Wait: WriterDuration{Total: 1200*ms + 2, Max: 500*ms + 1},
						Held: heldTimes, Body: heldTimes,
					})
				})
			}
			s.mu.Lock()
			time.AfterFunc(tc.wait, s.mu.Unlock)
			if err := s.transact(ctx, tc.op, func(*transaction) error {
				time.Sleep(tc.hold)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if !observed {
			t.Fatal("missing lock observation")
		}
		requireWriterSummaries(t, s)
	})
}

func TestWriterSummariesCommitBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, file := testStore(t)
		fault := installFaultDriver(t, s, file)
		s.DrainWriterSummaries()
		const ms = time.Millisecond
		fault.onBegin = func() { time.Sleep(10 * ms) }
		fault.onCommit = func() { time.Sleep(70 * ms) }
		fault.onRollback = func() { time.Sleep(20 * ms) }
		// COMMIT ends at 100 ms. Connection cleanup finishes at 120 ms.
		for _, budget := range []time.Duration{0, 100*ms - 1, 100 * ms, 100*ms + 1} {
			ctx := t.Context()
			want := WriterSummary{
				Operation: "sweep_history", Acquired: 1, Committed: 1,
				Begin:  WriterDuration{Total: 10 * ms, Max: 10 * ms},
				Body:   WriterDuration{Total: 20 * ms, Max: 20 * ms},
				Commit: WriterDuration{Total: 70 * ms, Max: 70 * ms},
				Held:   WriterDuration{Total: 120 * ms, Max: 120 * ms},
			}
			if budget != 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, budget)
				defer cancel()
				want.WithDeadline = 1
				if budget < 100*ms {
					want.Late = 1
				}
			}
			if err := s.transact(ctx, "sweep_history", func(*transaction) error {
				time.Sleep(20 * ms)
				return nil
			}); err != nil {
				t.Fatalf("budget %v: %v", budget, err)
			}
			requireWriterSummaries(t, s, want)
		}
	})
}

func TestWriterSummariesFailedPhases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, file := testStore(t)
		fault := installFaultDriver(t, s, file)
		s.DrainWriterSummaries()
		const ms = time.Millisecond
		fault.onBegin = func() { time.Sleep(10 * ms) }
		fault.onCommit = func() { time.Sleep(510 * ms) }
		fault.at = 1
		fault.discover = true // Fail any COMMIT, including one past its deadline.
		for _, phase := range []string{"begin", "body", "commit"} {
			ctx, cancel := context.WithTimeout(t.Context(), 100*ms)
			err := s.transact(ctx, "heartbeat", func(*transaction) error {
				time.Sleep(30 * ms)
				if phase == "body" {
					cancel()
					return ctx.Err()
				}
				return nil
			})
			cancel()
			wantErr := errStorageFault
			if phase == "body" {
				wantErr = context.Canceled
			}
			if !errors.Is(err, wantErr) {
				t.Fatalf("%s returned %v, want %v", phase, err, wantErr)
			}
		}
		requireWriterSummaries(t, s, WriterSummary{
			Operation: "heartbeat", Acquired: 3, Slow: 1,
			Begin:  WriterDuration{Total: 30 * ms, Max: 10 * ms},
			Body:   WriterDuration{Total: 60 * ms, Max: 30 * ms},
			Commit: WriterDuration{Total: 510 * ms, Max: 510 * ms},
			Held:   WriterDuration{Total: 600 * ms, Max: 550 * ms},
		})
	})
}

func TestWriterSummariesBoundedLabels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := testStore(t)
		s.DrainWriterSummaries()
		for _, op := range []string{"reconcile_scoped", "reconcile", "heartbeat", "sweep_history", "messages", "heartbeat/private", "user input"} {
			if err := s.transact(t.Context(), op, func(*transaction) error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
		requireWriterSummaries(t, s,
			WriterSummary{Operation: "reconcile", Acquired: 2, Committed: 2},
			WriterSummary{Operation: "heartbeat", Acquired: 1, Committed: 1},
			WriterSummary{Operation: "sweep_history", Acquired: 1, Committed: 1},
			WriterSummary{Operation: "other", Acquired: 3, Committed: 3},
		)
		requireWriterSummaries(t, s)
	})
}

func TestWriterSummariesConcurrentDrains(t *testing.T) {
	s, _, _ := testStore(t)
	s.DrainWriterSummaries()
	const workers, writes = 4, 12
	results := make(chan []WriterSummary, workers*writes)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range writes {
				if err := s.transact(t.Context(), "heartbeat", func(*transaction) error { return nil }); err != nil {
					t.Error(err)
					return
				}
				results <- s.DrainWriterSummaries()
			}
		})
	}
	wg.Wait()
	close(results)
	var total int64
	for batch := range results {
		for _, row := range batch {
			if row.Operation != "heartbeat" || row.Acquired == 0 || row.Committed != row.Acquired {
				t.Fatalf("split or empty transaction counts: %+v", row)
			}
			total += row.Committed
		}
	}
	if total != workers*writes {
		t.Fatalf("drained %d commits, want %d", total, workers*writes)
	}
	requireWriterSummaries(t, s)
}
