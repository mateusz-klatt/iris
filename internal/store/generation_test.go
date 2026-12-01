package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestAbsentGenerationRetryMarkerPreservesLegacyRequestEncoding(t *testing.T) {
	// Retry hashes include the Request's JSON. Adding an absent diagnostic must
	// not invalidate retry records written by an older hub for claims or mail.
	raw, err := json.Marshal(Request{ExecutionID: "ex_original", Generation: 1, Key: "unchanged"})
	if err != nil || strings.Contains(string(raw), "retry_generation") {
		t.Fatalf("absent diagnostic changed legacy request encoding: %s, %v", raw, err)
	}
}

func TestGenerationObserverNamesCommittedReplacementCauses(t *testing.T) {
	for _, tc := range []struct {
		reason, source, label string
		retry                 int64
	}{
		{"ended", "hook", "hook", 0},
		{"lease_expired", "mcp", "mcp", 1},
		{"recovery_expired", "shim", "shim", 0},
		{"prior_lost", "watch", "watch", 0},
		{"lease_expired", "", "legacy", 0},
	} {
		t.Run(tc.reason+"/"+tc.label, func(t *testing.T) {
			s, clock, file := testStore(t)
			var changes []GenerationChange
			ctx := WithGenerationObserver(context.Background(), func(change GenerationChange) { changes = append(changes, change) })
			registration := Request{Client: "claude", Host: "host", SessionID: "session", Cwd: "/repo", Source: tc.source}
			call := func(op string, req Request) map[string]any {
				t.Helper()
				out, err := s.Call(ctx, op, req)
				if err != nil {
					t.Fatalf("%s: %v", op, err)
				}
				return out
			}
			first := call("sessions", registration)
			ex := first["execution_id"].(string)
			call("sessions", registration)
			if len(changes) != 0 {
				t.Fatalf("initial or resumed session looked like a bump: %+v", changes)
			}
			authority := Request{ExecutionID: ex, Generation: 1, Source: "watch"}
			switch tc.reason {
			case "ended":
				call("end", authority)
			case "lease_expired":
				call("heartbeat", authority)
				clock.advance(61 * time.Second)
			case "recovery_expired":
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				s.lock = nil
				reopened, err := Open(file, clock)
				if err != nil {
					t.Fatal(err)
				}
				s = reopened
				defer func() { _ = reopened.Close() }()
				// A successful reattachment keeps its generation and stays quiet.
				if recovered := call("heartbeat", authority); recovered["execution_id"] != ex || recovered["generation"] != int64(1) {
					t.Fatalf("reattachment changed identity: %v", recovered)
				}
				if len(changes) != 0 {
					t.Fatalf("reattachment logged a bump: %+v", changes)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				s, err = Open(file, clock)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = s.Close() }()
				clock.advance(121 * time.Second)
			case "prior_lost":
				if _, err := s.db.Exec("UPDATE Execution SET boot_epoch=boot_epoch-1 WHERE id=?", ex); err != nil {
					t.Fatal(err)
				}
			}
			registration.RetryGeneration = tc.retry
			second := call("sessions", registration)
			proof := "absent"
			if tc.retry > 0 {
				proof = "stale_retry"
			}
			want := GenerationChange{ExecutionID: second["execution_id"].(string), PreviousExecutionID: ex, Reason: tc.reason, Source: tc.label, Proof: proof, Generation: 2, PreviousGeneration: 1, RetryGeneration: max(tc.retry, 0)}
			if len(changes) != 1 || changes[0] != want {
				t.Fatalf("replacement diagnostic: got %+v, want %+v", changes, want)
			}
			call("sessions", registration)
			if len(changes) != 1 {
				t.Fatalf("retry duplicated a bump: %+v", changes)
			}
			// The floor cannot give authority to a stale exact generation.
			registration.Generation = 1
			_, err := s.Call(ctx, "sessions", registration)
			var lost *Error
			if !errors.As(err, &lost) || lost.Code != "lost" || len(changes) != 1 {
				t.Fatalf("retry floor affected stale authority: %v, changes %+v", err, changes)
			}
		})
	}
}

func TestRolledBackGenerationNeverReachesObserver(t *testing.T) {
	s, _, file := testStore(t)
	authority, _ := session(t, s, 1)
	call(t, s, "end", authority)
	var changes []GenerationChange
	ctx := WithGenerationObserver(context.Background(), func(change GenerationChange) { changes = append(changes, change) })
	registration := Request{Client: "codex", Host: "host", SessionID: "1", Cwd: "/repo/w1", Source: "hook"}
	fault := installFaultDriver(t, s, file)
	fault.discover = true // Fail the commit after the replacement was prepared.
	if _, err := s.Call(ctx, "sessions", registration); !errors.Is(err, errStorageFault) {
		t.Fatalf("commit failure: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("rolled-back replacement was reported: %+v", changes)
	}
	fault.discover = false
	fault.count = 0
	second, err := s.Call(ctx, "sessions", registration)
	if err != nil || len(changes) != 1 || changes[0].Generation != 2 || changes[0].ExecutionID != second["execution_id"] {
		t.Fatalf("committed retry: %v, %v, changes %+v", second, err, changes)
	}
}

func TestGenerationLostBeforeRestartDoesNotBlameTheNewEpoch(t *testing.T) {
	s, clock, file := testStore(t)
	registration := Request{Client: "claude", Host: "host", SessionID: "session", Cwd: "/repo", Source: "watch"}
	first := call(t, s, "sessions", registration)
	clock.advance(61 * time.Second)
	// Commit lease expiry in the original epoch before the hub restarts.
	call(t, s, "status", Request{})
	expectError(t, s, "validate", Request{ExecutionID: first["execution_id"].(string), Generation: 1}, "lost")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.lock = nil
	reopened, err := Open(file, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	var changes []GenerationChange
	ctx := WithGenerationObserver(context.Background(), func(change GenerationChange) { changes = append(changes, change) })
	second, err := reopened.Call(ctx, "sessions", registration)
	if err != nil || second["generation"] != int64(2) || second["execution_id"] == first["execution_id"] {
		t.Fatalf("replacement after restart: %v, err %v", second, err)
	}
	if len(changes) != 1 || changes[0].Reason != "prior_lost" || changes[0].PreviousExecutionID != first["execution_id"] || changes[0].ExecutionID != second["execution_id"] {
		t.Fatalf("a later epoch mismatch misidentified an earlier lease loss: %+v", changes)
	}
}

func TestGenerationObserverCanReadAndRenewTheCommittedSession(t *testing.T) {
	s, _, _ := testStore(t)
	authority, _ := session(t, s, 1)
	call(t, s, "end", authority)
	observed := false
	ctx := WithGenerationObserver(context.Background(), func(change GenerationChange) {
		requireWriterUnlocked(t, s)
		status := call(t, s, "status", Request{})
		if status["counts"].(map[string]int)["Execution"] != 2 {
			t.Fatalf("observer did not see the committed replacement: %v", status)
		}
		fresh := Request{ExecutionID: change.ExecutionID, Generation: change.Generation, Source: "watch"}
		if valid := call(t, s, "validate", fresh); valid["execution_id"] != change.ExecutionID {
			t.Fatalf("observer did not see current authority: %v", valid)
		}
		if lease := call(t, s, "heartbeat", fresh); lease["lease_ms"] != int64(60000) {
			t.Fatalf("observer blocked renewal: %v", lease)
		}
		observed = true
	})
	_, err := s.Call(ctx, "sessions", Request{Client: "codex", Host: "host", SessionID: "1", Cwd: "/repo/w1", Source: "hook"})
	if err != nil || !observed {
		t.Fatalf("observer could not use the committed session: %v, observed %v", err, observed)
	}
}

func requireWriterUnlocked(t *testing.T, s *Store) {
	t.Helper()
	select {
	case s.mu.slot() <- struct{}{}:
		s.mu.Unlock()
	default:
		t.Fatal("observer ran with the writer lock held")
	}
}

func TestLeaseExpiryObserverSeesOnlyCommittedLeaseLosses(t *testing.T) {
	s, clock, _ := testStore(t)
	lease, _ := session(t, s, 1)
	recovering, _ := session(t, s, 2)
	oldBoot, _ := session(t, s, 3)
	lease.Source = "watch"
	call(t, s, "heartbeat", lease)
	clock.advance(59 * time.Second)
	call(t, s, "expire", Request{})
	if _, err := s.db.Exec("UPDATE Execution SET boot_epoch=boot_epoch-1 WHERE id IN (?,?)", recovering.ExecutionID, oldBoot.ExecutionID); err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.Exec("UPDATE Execution SET recovery_deadline=? WHERE id=?", clock.Now().Add(time.Second).UnixMilli(), recovering.ExecutionID); err != nil {
		t.Fatal(err)
	}
	clock.advance(2 * time.Second)
	var observed []LeaseExpiry
	s.SetLeaseExpiryObserver(func(event LeaseExpiry) {
		observed = append(observed, event)
		requireWriterUnlocked(t, s)
		for _, ex := range []Request{lease, recovering, oldBoot} {
			expectError(t, s, "validate", ex, "lost")
		}
	})
	expectError(t, s, "heartbeat", lease, "lost")
	if len(observed) != 0 {
		t.Fatalf("rolled-back expiry was observed: %+v", observed)
	}
	call(t, s, "expire", Request{})
	call(t, s, "expire", Request{})
	want := LeaseExpiry{ExecutionID: lease.ExecutionID, HeartbeatMode: true, RenewalAgeMS: 61000, OverdueMS: 1000, ExpireGapMS: 2000}
	if len(observed) != 1 || observed[0] != want {
		t.Fatalf("observed %+v, want exactly %+v", observed, want)
	}
}

func TestWriterQueueCancellationDropsWorkAndReportsOnlyWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := testStore(t)
		before := s.TransactionCount()
		s.mu.Lock()
		defer s.mu.Unlock()
		var waited, held time.Duration
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		ctx = WithLockObserver(ctx, func(wait, hold time.Duration) { waited, held = wait, hold })
		done := make(chan error, 1)
		go func() {
			_, err := s.Call(ctx, "status", Request{})
			done <- err
		}()
		synctest.Wait()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("queued transaction returned %v", err)
			}
		default:
			t.Fatal("transaction waited for the writer after its deadline")
		}
		if waited != 3*time.Second || held != 0 || s.TransactionCount() != before {
			t.Fatalf("canceled writer reported wait %s, hold %s, transactions %d -> %d", waited, held, before, s.TransactionCount())
		}
	})
}
