package store

import (
	"context"
	"sync"
	"time"
)

const (
	// tokenUseInterval is how long a token's uses may stay in memory only. A hub that is killed
	// loses at most that much of last_used_ms and requests.
	tokenUseInterval = time.Minute
	// tokenUseWriteWait is the longest that a request waits for the writer to store them.
	tokenUseWriteWait = 50 * time.Millisecond
)

// tokenUses counts how often each bearer token was accepted since its count was last written.
// It is keyed by digest, so a new token under an old name never gets the old one's count.
type tokenUses struct {
	mu    sync.Mutex
	since map[[32]byte]tokenUse
}

type tokenUse struct {
	requests, lastMS int64
	nextWriteTick    int64
}

// countTokenUse records one use and reports whether it is time to write this token's count. Only
// one request per interval is told so, also when its write then fails.
func (s *Store) countTokenUse(digest [32]byte) bool {
	now, tick := s.clock.Now().UnixMilli(), s.clock.Tick()
	s.tokenUses.mu.Lock()
	defer s.tokenUses.mu.Unlock()
	use := s.tokenUses.since[digest]
	use.requests++
	use.lastMS = now
	due := tick >= use.nextWriteTick
	if due {
		use.nextWriteTick = tick + tokenUseInterval.Milliseconds()
	}
	if s.tokenUses.since == nil {
		s.tokenUses.since = map[[32]byte]tokenUse{}
	}
	s.tokenUses.since[digest] = use
	return due
}

// storeTokenUses writes every count that is still in memory.
func (s *Store) storeTokenUses(ctx context.Context) {
	s.tokenUses.mu.Lock()
	var digests [][32]byte
	for digest, use := range s.tokenUses.since {
		if use.requests > 0 {
			digests = append(digests, digest)
		}
	}
	s.tokenUses.mu.Unlock()
	if len(digests) > 0 {
		s.writeTokenUses(ctx, digests...)
	}
}

// writeTokenUses moves the counts of these tokens to the database in one transaction. Counting is
// bookkeeping, so a busy or failing writer fails no caller: the counts go back to memory, and the
// next write takes them along.
func (s *Store) writeTokenUses(ctx context.Context, digests ...[32]byte) {
	ctx, cancel := context.WithTimeout(ctx, tokenUseWriteWait)
	defer cancel()
	taken := map[[32]byte]int64{}
	err := s.transact(ctx, "write_token_uses", func(t *transaction) error {
		for _, digest := range digests {
			s.tokenUses.mu.Lock()
			use := s.tokenUses.since[digest]
			taken[digest] = use.requests
			use.requests = 0
			s.tokenUses.since[digest] = use
			s.tokenUses.mu.Unlock()
			if _, err := t.execQuiet("UPDATE HostToken SET last_used_ms=?,requests=requests+? WHERE digest=?", use.lastMS, taken[digest], digest[:]); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		return
	}
	s.tokenUses.mu.Lock()
	defer s.tokenUses.mu.Unlock()
	for digest, requests := range taken {
		use := s.tokenUses.since[digest]
		use.requests += requests
		s.tokenUses.since[digest] = use
	}
}
