package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func storedUses(t *testing.T, db *sql.DB, name string) (requests int64, last sql.NullInt64) {
	t.Helper()
	if err := db.QueryRow("SELECT requests,last_used_ms FROM HostToken WHERE name=?", name).Scan(&requests, &last); err != nil {
		t.Fatal(err)
	}
	return requests, last
}

func useToken(t *testing.T, s *Store, secret string, times int) {
	t.Helper()
	for range times {
		if _, err := s.AuthenticateToken(t.Context(), secret); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTokenUsesAreWrittenOnceAMinute(t *testing.T) {
	s, clock, _ := testStore(t)
	secret, err := s.AddToken(t.Context(), "laptop")
	if err != nil {
		t.Fatal(err)
	}
	first := clock.Now().UnixMilli()
	useToken(t, s, secret, 1)
	if n, last := storedUses(t, s.db, "laptop"); n != 1 || last.Int64 != first {
		t.Fatalf("the first use was not written at once: %d, %v", n, last)
	}
	clock.advance(tokenUseInterval - time.Millisecond)
	useToken(t, s, secret, 3)
	if n, last := storedUses(t, s.db, "laptop"); n != 1 || last.Int64 != first {
		t.Fatalf("a use within the interval was written: %d, %v", n, last)
	}
	clock.advance(time.Millisecond)
	useToken(t, s, secret, 1)
	if n, last := storedUses(t, s.db, "laptop"); n != 5 || last.Int64 != clock.Now().UnixMilli() {
		t.Fatalf("the interval's uses were not written together: %d, %v", n, last)
	}
	useToken(t, s, secret, 2)
	inventory, err := s.TokenInventory(t.Context())
	if err != nil || inventory["tokens"].([]map[string]any)[0]["requests"] != int64(7) {
		t.Fatal("the inventory lacks uses that were in memory", inventory, err)
	}
}

func TestTokenUsesSurviveAnOrderlyStop(t *testing.T) {
	file := filepath.Join(t.TempDir(), "uses.db")
	s, err := Open(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := s.AddToken(t.Context(), "laptop")
	if err != nil {
		t.Fatal(err)
	}
	useToken(t, s, secret, 4)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(file, nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if n, _ := storedUses(t, s.db, "laptop"); n != 4 {
		t.Fatalf("%d uses after a restart, want 4", n)
	}
}

// Checking a token must not wait for the writer or the console's reads: that is what made hooks
// miss their deadline.
func TestTokenCheckWaitsForNeitherWriterNorConsole(t *testing.T) {
	s, clock, _ := testStore(t)
	secret, err := s.AddToken(t.Context(), "laptop")
	if err != nil {
		t.Fatal(err)
	}
	useToken(t, s, secret, 1)
	for range s.readDB.Stats().MaxOpenConnections {
		c, err := s.readDB.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
	}
	s.mu.Lock()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	before := s.TransactionCount()
	_, err = s.AuthenticateToken(ctx, secret)
	transactions := s.TransactionCount() - before
	// A due count gives up on the busy writer, stays in memory and refuses nobody.
	clock.advance(tokenUseInterval)
	_, dueErr := s.AuthenticateToken(ctx, secret)
	s.mu.Unlock()
	if err != nil || transactions != 1 || dueErr != nil {
		t.Fatalf("check with a busy writer: %v, %d transactions; with a due count: %v", err, transactions, dueErr)
	}
	list, err := s.ListTokens(t.Context())
	if err != nil || list[0]["requests"] != int64(3) {
		t.Fatal("a count that met a busy writer was lost", list, err)
	}
}

func TestTokenRevocationHoldsWhileUsesArePending(t *testing.T) {
	s, _, _ := testStore(t)
	old, err := s.AddToken(t.Context(), "laptop")
	if err != nil {
		t.Fatal(err)
	}
	useToken(t, s, old, 3)
	if _, err = s.RevokeToken(t.Context(), "laptop"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AuthenticateToken(t.Context(), old); err == nil {
		t.Fatal("a revoked token was accepted while its uses were in memory")
	}
	if _, err = s.AddToken(t.Context(), "laptop"); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListTokens(t.Context())
	if err != nil || list[0]["requests"] != int64(0) || list[0]["last_used_ms"] != nil {
		t.Fatal("the old token's uses were counted for its replacement", list, err)
	}
}

func TestTokenUsesAreCountedOnceUnderConcurrency(t *testing.T) {
	s, _, _ := testStore(t)
	secret, err := s.AddToken(t.Context(), "laptop")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				if _, err := s.AuthenticateToken(t.Context(), secret); err != nil {
					t.Error(err)
				}
				s.storeTokenUses(t.Context())
			}
		})
	}
	wg.Wait()
	list, err := s.ListTokens(t.Context())
	if err != nil || list[0]["requests"] != int64(160) {
		t.Fatal(list, err)
	}
}
