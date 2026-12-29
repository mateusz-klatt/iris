package store

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestSlowWriteReportsPhasesAfterUnlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, file := testStore(t)
		fault := installFaultDriver(t, s, file)
		fault.onBegin = func() { time.Sleep(50 * time.Millisecond) }
		fault.onCommit = func() { time.Sleep(80 * time.Millisecond) }
		fault.onRollback = func() { time.Sleep(150 * time.Millisecond) }

		var observed []SlowWrite
		s.SetSlowWriteObserver(func(timing SlowWrite) {
			requireWriterUnlocked(t, s)
			observed = append(observed, timing)
		})
		defer s.SetSlowWriteObserver(nil)

		s.mu.Lock()
		result := make(chan error, 1)
		var wait, held time.Duration
		ctx := WithLockObserver(t.Context(), func(w, h time.Duration) {
			requireWriterUnlocked(t, s)
			wait, held = w, h
		})
		go func() {
			result <- s.transact(ctx, "sweep_history", func(*transaction) error {
				time.Sleep(300 * time.Millisecond)
				return nil
			})
		}()
		synctest.Wait()
		time.Sleep(70 * time.Millisecond)
		s.mu.Unlock()
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		want := SlowWrite{
			Operation: "sweep_history", Wait: 70 * time.Millisecond, Held: 580 * time.Millisecond,
			Begin: 50 * time.Millisecond, Body: 300 * time.Millisecond, Commit: 80 * time.Millisecond,
		}
		if len(observed) != 1 || observed[0] != want {
			t.Fatalf("got %+v, want exactly %+v", observed, want)
		}
		if wait != want.Wait || held != want.Held {
			t.Fatalf("existing lock observer saw wait %s and held %s, want %s and %s", wait, held, want.Wait, want.Held)
		}
	})
}

func TestSlowWriteIgnoresQueueWaitAndExactThreshold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := testStore(t)
		s.SetSlowWriteObserver(func(timing SlowWrite) {
			t.Errorf("logged a write that held the lock for at most 500 ms: %+v", timing)
		})
		defer s.SetSlowWriteObserver(nil)

		s.mu.Lock()
		result := make(chan error, 1)
		go func() {
			result <- s.transact(t.Context(), "test_write", func(*transaction) error {
				time.Sleep(500 * time.Millisecond)
				return nil
			})
		}()
		synctest.Wait()
		time.Sleep(time.Second)
		s.mu.Unlock()
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	})
}

func TestSlowWriteReportsFailureWithoutInputText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, file := testStore(t)
		fault := installFaultDriver(t, s, file)
		fault.onBegin = func() { time.Sleep(510 * time.Millisecond) }
		fault.onRollback = func() { time.Sleep(20 * time.Millisecond) }
		var observed []SlowWrite
		s.SetSlowWriteObserver(func(timing SlowWrite) {
			requireWriterUnlocked(t, s)
			observed = append(observed, timing)
		})
		defer s.SetSlowWriteObserver(nil)

		expectError(t, s, "untrusted operation with private text", Request{}, "not_found")
		want := SlowWrite{Operation: "unknown", Held: 530 * time.Millisecond, Begin: 510 * time.Millisecond, Failed: true}
		if len(observed) != 1 || observed[0] != want {
			t.Fatalf("got %+v, want exactly %+v", observed, want)
		}

		fault.onBegin = nil
		fault.discover = true
		fault.onCommit = func() { time.Sleep(520 * time.Millisecond) }
		if _, err := s.Call(t.Context(), "expire", Request{}); !errors.Is(err, errStorageFault) {
			t.Fatalf("commit returned %v, want injected driver fault", err)
		}
		want = SlowWrite{Operation: "expire", Held: 540 * time.Millisecond, Commit: 520 * time.Millisecond, Failed: true}
		if len(observed) != 2 || observed[1] != want {
			t.Fatalf("got %+v, want second event %+v", observed, want)
		}
	})
}
