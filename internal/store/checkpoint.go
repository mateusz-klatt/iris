package store

import (
	"context"
	"os"
	"time"
)

const (
	// defaultCheckpointWALBytes starts a background PASSIVE checkpoint once the WAL reaches
	// roughly SQLite's 1,000-page mark (~4 MiB), outside Store.mu (#974).
	defaultCheckpointWALBytes = 4 << 20
	// writerSafetyAutocheckpointPages keeps SQLite's synchronous automatic checkpoint on the
	// writer connection at a 4x higher ceiling (~16 MiB) so the WAL cannot grow without bound
	// if the background worker fails or falls behind.
	writerSafetyAutocheckpointPages = 4000
	// defaultCheckpointRetry bounds how soon the worker rechecks after a partial checkpoint
	// or a transient checkpoint failure.
	defaultCheckpointRetry = time.Second
)

func (s *Store) startCheckpointer(walPath string) {
	ctx, cancel := context.WithCancel(context.Background())
	s.walPath = walPath
	s.checkpointWake = make(chan struct{}, 1)
	s.stopCheckpoint = cancel
	s.checkpointDone = make(chan struct{})
	s.wakeCheckpointer()
	go s.runCheckpointer(ctx)
}

func (s *Store) stopCheckpointer() {
	if s.stopCheckpoint != nil {
		s.stopCheckpoint()
		<-s.checkpointDone
	}
}

func (s *Store) wakeCheckpointer() {
	if s.checkpointWake == nil {
		return
	}
	select {
	case s.checkpointWake <- struct{}{}:
	default:
	}
}

func (s *Store) walSize() int64 {
	var size int64
	if info, err := os.Stat(s.walPath); err == nil {
		size = info.Size()
	}
	return size
}

func (s *Store) passiveCheckpoint() (busy, logged, checkpointed int, err error) {
	err = s.checkpointDB.QueryRowContext(context.Background(), "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &logged, &checkpointed)
	return busy, logged, checkpointed, err
}

func (s *Store) runCheckpointer(ctx context.Context) {
	defer close(s.checkpointDone)
	var (
		lastSize        int64
		nextPromptBytes = s.checkpointWALBytes
		needsCatchup    bool
		retryCh         <-chan time.Time
		retryTimer      *time.Timer
	)
	stopTimer := func() {
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
			retryCh = nil
		}
	}
	defer stopTimer()

	for {
		timerFired := false
		select {
		case <-ctx.Done():
			return
		case <-s.checkpointWake:
		case <-retryCh:
			retryTimer = nil
			retryCh = nil
			timerFired = true
		}
		size := s.walSize()
		if size < lastSize {
			nextPromptBytes = s.checkpointWALBytes
			needsCatchup = false
			stopTimer()
		} else if size > lastSize && lastSize >= s.checkpointWALBytes {
			needsCatchup = true
		}
		lastSize = size

		if size < nextPromptBytes && (!timerFired || !needsCatchup) {
			if needsCatchup && retryCh == nil {
				retryTimer = time.NewTimer(s.checkpointRetry)
				retryCh = retryTimer.C
			}
			continue
		}

		stopTimer()
		busy, logged, checkpointed, err := s.passiveCheckpoint()
		sizeAfter := s.walSize()
		// When no reader or competing checkpointer blocked PASSIVE, but concurrent writes appended
		// a short tail while main.db synced, one bounded catch-up pass lets the next commit reset
		// the WAL early.
		if err == nil && busy == 0 && logged > 0 && checkpointed == logged && sizeAfter > size {
			size = sizeAfter
			busy, logged, checkpointed, err = s.passiveCheckpoint()
			sizeAfter = s.walSize()
		}
		lastSize = max(size, sizeAfter)
		nextPromptBytes = lastSize + s.checkpointWALBytes
		needsCatchup = err != nil || busy != 0 || logged < 0 || checkpointed < logged || sizeAfter > size
		if needsCatchup {
			retryTimer = time.NewTimer(s.checkpointRetry)
			retryCh = retryTimer.C
		}
	}
}
