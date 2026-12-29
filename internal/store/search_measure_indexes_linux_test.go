//go:build linux

package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sync"
	"time"
)

func measureCatalog(ctx context.Context, s *Store) ([]int, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT n FROM MeasureRepo ORDER BY n")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		ids = append(ids, n)
	}
	return ids, rows.Err()
}

func measureCreateFTS(t *transaction, n int) error {
	_, err := t.execQuiet("CREATE VIRTUAL TABLE " + measureFTS(n) +
		" USING fts5(subject,body,content='Message',content_rowid='rowid')")
	return err
}

// Start the probes once a batch holds the writer. Each goes through the
// writer queue and a real transaction with one short catalog query. The
// times include no client, network, hook logic or changes to the database.
func measureQueueProbes(ctx context.Context, s *Store, count int) func() ([]time.Duration, error) {
	var ready, done sync.WaitGroup
	ready.Add(count)
	times := make([]time.Duration, count)
	errs := make([]error, count)
	for i := range count {
		done.Go(func() {
			probe := withLockObserver(ctx, lockObserver{beforeLock: ready.Done, afterUnlock: func(time.Duration, time.Duration) {}})
			start := time.Now()
			errs[i] = s.transact(probe, "test_write", func(t *transaction) error {
				var one int
				return t.row("SELECT 1 FROM MeasureRepo LIMIT 1").Scan(&one)
			})
			times[i] = time.Since(start)
		})
	}
	ready.Wait()
	return func() ([]time.Duration, error) {
		done.Wait()
		return times, errors.Join(errs...)
	}
}

type measureBackfill struct {
	synthetic bool
	burst     []time.Duration
	probes    []time.Duration
}

func measureFillRepo(ctx context.Context, s *Store, n, batch int) ([]measureSpan, error) {
	var m measureBackfill
	return m.fill(ctx, s, n, batch)
}

type measureCursor struct {
	at int64
	id string
}

// Seek to the first excluded row on the time index. Use the same half-open
// interval for postings and flags in this transaction. A global FTS5 rebuild
// would include every message in every repository.
func (c *measureCursor) advance(t *transaction, n int, repo string, limit int) (bool, error) {
	where := "repository_id=? AND indexed=0 AND (created_ms,message_id)>=(?,?)"
	args := []any{repo, c.at, c.id}
	err := t.row("SELECT created_ms,message_id FROM MessageScope WHERE "+where+
		" ORDER BY created_ms,message_id LIMIT 1 OFFSET ?", repo, c.at, c.id, limit).Scan(&c.at, &c.id)
	last := errors.Is(err, sql.ErrNoRows)
	if !last {
		if err != nil {
			return false, err
		}
		where += " AND (created_ms,message_id)<(?,?)"
		args = append(args, c.at, c.id)
	}
	if _, err := t.execQuiet("INSERT INTO "+measureFTS(n)+"(rowid,subject,body) "+
		"SELECT m.rowid,m.subject,m.body FROM (SELECT message_id FROM MessageScope WHERE "+where+
		") AS scope CROSS JOIN Message m ON m.id=scope.message_id", args...); err != nil {
		return false, err
	}
	_, err = t.execQuiet("UPDATE MessageScope SET indexed=1 WHERE "+where, args...)
	return last, err
}

func (m *measureBackfill) fill(ctx context.Context, s *Store, n, batch int) ([]measureSpan, error) {
	var repo string
	if err := s.db.QueryRowContext(ctx, "SELECT repo FROM MeasureRepo WHERE n=?", n).Scan(&repo); err != nil {
		return nil, err
	}
	// In small synthetic cases leave at least one row beyond the initial
	// batch so arrivals can straddle the cursor.
	arrivals := m.synthetic && n == 1
	limit := batch
	if arrivals {
		var size int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM MessageScope WHERE repository_id=?", repo).Scan(&size); err != nil {
			return nil, err
		}
		if size < 2 {
			return nil, errors.New("need two initial scope rows for the cursor check")
		}
		limit = min(limit, size-1)
	}
	var spans []measureSpan
	cursor := measureCursor{at: math.MinInt64}
	for {
		var drain func() ([]time.Duration, error)
		var last bool
		span, err := measureWrite(ctx, s, func(t *transaction) error {
			switch {
			case arrivals:
				drain = measureQueueProbes(ctx, s, 30)
			case m.synthetic && len(m.probes) < 30:
				drain = measureQueueProbes(ctx, s, 1)
			}
			var batchErr error
			last, batchErr = cursor.advance(t, n, repo, limit)
			return batchErr
		})
		if drain != nil {
			times, probeErr := drain()
			if probeErr != nil {
				return nil, probeErr
			}
			if arrivals {
				m.burst = times
			} else {
				m.probes = append(m.probes, times...)
			}
		}
		if err != nil {
			return nil, err
		}
		spans = append(spans, span)
		if arrivals {
			if last || cursor.at <= 1 || cursor.at >= 9_000_000_000_000 {
				return nil, errors.New("synthetic arrivals do not straddle the backfill cursor")
			}
			for _, behind := range []bool{true, false} {
				if err := measureArrival(ctx, s, behind); err != nil {
					return nil, err
				}
			}
			arrivals = false
			limit = batch
		}
		if last {
			return spans, nil
		}
	}
}

// A read of an external-content table without MATCH sees all of Message.
// Check the actual indexed document numbers against scope instead.
func measureCheckDocs(ctx context.Context, s *Store, n int) (int, error) {
	table := measureFTS(n)
	var expected, marked, actual int
	err := s.db.QueryRowContext(ctx, "SELECT count(*), count(d.id), "+
		"(SELECT count(*) FROM "+table+"_docsize) FROM MessageScope ms "+
		"LEFT JOIN Message m ON m.id=ms.message_id LEFT JOIN "+table+"_docsize d ON d.id=m.rowid AND ms.indexed=1 "+
		"WHERE ms.repository_id=(SELECT repo FROM MeasureRepo WHERE n=?)", n).Scan(&expected, &marked, &actual)
	if err != nil {
		return 0, err
	}
	if expected != marked || marked != actual {
		return 0, errors.New("repository index differs from scope")
	}
	return actual, nil
}

func measureBuild(ctx context.Context, s *Store, batch int, synthetic bool) (any, error) {
	if batch < 1 {
		return nil, errors.New("invalid backfill batch size")
	}
	start := time.Now()
	ids, err := measureCatalog(ctx, s)
	if err != nil {
		return nil, err
	}
	var creates, batches []measureSpan
	for _, n := range ids {
		span, err := measureWrite(ctx, s, func(t *transaction) error { return measureCreateFTS(t, n) })
		if err != nil {
			return nil, err
		}
		creates = append(creates, span)
	}
	m := measureBackfill{synthetic: synthetic}
	for _, n := range ids {
		spans, err := m.fill(ctx, s, n, batch)
		if err != nil {
			return nil, err
		}
		batches = append(batches, spans...)
	}
	wall := time.Since(start)
	docs := 0
	for _, n := range ids {
		count, err := measureCheckDocs(ctx, s, n)
		if err != nil {
			return nil, err
		}
		docs += count
	}
	out := map[string]any{
		"batch_limit": batch, "indexes": len(ids), "indexed_rows": docs, "wall_ms": wall.Milliseconds(),
		"create": measureSpans(creates), "backfill": measureSpans(batches),
	}
	if synthetic {
		for _, token := range []string{"measurearrivalearly", "measurearrivallate"} {
			if err := measureCheckHit(ctx, s, measureFTS(1), token, 1); err != nil {
				return nil, err
			}
		}
		out["writer_probe_ms"] = measureStats(m.probes)
		out["burst_30_ms"] = measureStats(m.burst)
	}
	return out, nil
}

// Model the invalidation work of a return from an older writer. This measures
// the single drop/reset transaction separately from opening the store.
func measureDrop(ctx context.Context, s *Store) (any, error) {
	ids, err := measureCatalog(ctx, s)
	if err != nil {
		return nil, err
	}
	span, err := measureWrite(ctx, s, func(t *transaction) error {
		for _, n := range ids {
			if _, err := t.execQuiet("DROP TABLE " + measureFTS(n)); err != nil {
				return err
			}
		}
		_, err := t.execQuiet("UPDATE MessageScope SET indexed=0 WHERE indexed=1")
		return err
	})
	if err != nil {
		return nil, err
	}
	return measureSpans([]measureSpan{span}), nil
}
