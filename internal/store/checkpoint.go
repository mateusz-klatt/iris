package store

import (
	"context"
	"errors"
	"os"
	"time"
)

const (
	// defaultCheckpointWALBytes starts a background PASSIVE checkpoint once the WAL reaches
	// roughly SQLite's 1,000-page mark (~4 MiB), outside Store.mu (#974).
	defaultCheckpointWALBytes = 4 << 20
	// writerAutocheckpointPages triggers SQLite's automatic checkpoint on the writer.
	// Under steady writes, the worker copies most frames ahead of time and can leave
	// a tail for the writer to copy and sync at commit before the WAL can reset.
	// A pinned read snapshot can still prevent progress beyond this threshold.
	writerAutocheckpointPages = 4000
	// defaultCheckpointRetry bounds how soon the worker rechecks after a possible committed
	// tail, a partial checkpoint, or a transient failure.
	defaultCheckpointRetry = time.Second
)

func (s *Store) startCheckpointer() {
	ctx, cancel := context.WithCancel(context.Background())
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

func walFileSize(path string) int64 {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		return -1 // A failed observation must not be mistaken for a reset.
	}
	return info.Size()
}

func (s *Store) passiveCheckpoint(ctx context.Context) (busy, logged, checkpointed int, err error) {
	// A wake can win the select alongside cancellation. Check admission
	// for each pass, then let SQLite finish a sync already in progress.
	if err = ctx.Err(); err != nil {
		return
	}
	err = s.checkpointDB.QueryRowContext(context.WithoutCancel(ctx), "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &logged, &checkpointed)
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
	scheduleRetry := func() {
		if retryCh == nil {
			retryTimer = time.NewTimer(s.checkpointRetry)
			retryCh = retryTimer.C
		}
	}

	for ctx.Err() == nil {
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
		if size < 0 {
			// A failed Stat can hide the only wake for a tail above the threshold.
			needsCatchup = needsCatchup || lastSize >= s.checkpointWALBytes
			scheduleRetry()
			continue
		}
		if size < lastSize {
			nextPromptBytes = s.checkpointWALBytes
			needsCatchup = false
			stopTimer()
		} else if !timerFired && size >= s.checkpointWALBytes {
			// A commit can publish frames that were already counted in the file size.
			// Only wakes can flag such a tail; an idle timer must not rearm itself.
			needsCatchup = true
		}
		lastSize = size

		if size < nextPromptBytes && (!timerFired || !needsCatchup) {
			if needsCatchup {
				scheduleRetry()
			}
			continue
		}

		stopTimer()
		busy, logged, checkpointed, err := s.passiveCheckpoint(ctx)
		sizeAfter := s.walSize()
		// When no reader or competing checkpointer blocked PASSIVE, but concurrent writes appended
		// a short tail while main.db synced, one bounded catch-up pass lets the next commit reset
		// the WAL early.
		if err == nil && busy == 0 && logged > 0 && checkpointed == logged && sizeAfter > size {
			size = sizeAfter
			busy, logged, checkpointed, err = s.passiveCheckpoint(ctx)
			sizeAfter = s.walSize()
		}
		lastSize = max(size, sizeAfter)
		nextPromptBytes = lastSize + s.checkpointWALBytes
		needsCatchup = err != nil || busy != 0 || logged < 0 || checkpointed < logged || sizeAfter < 0 || sizeAfter > size
		if needsCatchup {
			scheduleRetry()
		}
	}
}
