package store

import (
	"context"
	"database/sql"
	"sync"
)

const (
	// ADR 048 decision 3 bounds each agent search step to at most 1,000 visible messages
	// or 4 MiB of subject and body text on a read snapshot outside Store.mu, with at most
	// two concurrent agent searches across the hub and at most one per agent.
	defaultAgentSearchMaxMessages = 1000
	defaultAgentSearchMaxBytes    = 4 << 20
	maxConcurrentAgentSearches    = 2
)

type agentSearchLimiter struct {
	mu     sync.Mutex
	active int
	busy   map[string]bool
	wake   chan struct{}
}

func (l *agentSearchLimiter) acquire(ctx context.Context, agentID string) (func(), error) {
	for {
		l.mu.Lock()
		if l.active < maxConcurrentAgentSearches && !l.busy[agentID] {
			if l.busy == nil {
				l.busy = make(map[string]bool)
			}
			l.active++
			l.busy[agentID] = true
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				delete(l.busy, agentID)
				l.active--
				if l.wake != nil {
					close(l.wake)
					l.wake = nil
				}
				l.mu.Unlock()
			}, nil
		}
		if l.wake == nil {
			l.wake = make(chan struct{})
		}
		wait := l.wake
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
}

func (s *Store) callAgentHistory(ctx context.Context, operation string, raw Request) (map[string]any, error) {
	r, _ := raw.withoutRemoteCredentials()
	if operation == "history" {
		r.Key = ""
	}
	var e execution
	var cursor historyCursor
	// Step 1 (ADR 048 decision 3): verify authorization, run stall-credit/expiry, check
	// Execution liveness, validate cursor syntax, and record legacy bearer usage in a short
	// write transaction before releasing Store.mu for the mail scan.
	err := s.transact(ctx, callWriteOperation(operation), func(t *transaction) error {
		principal, authorized := ctx.Value(authorizationKey{}).(Principal)
		if authorized {
			if err := t.authorize(principal, operation, r); err != nil {
				return err
			}
		}
		if err := t.expire(); err != nil {
			return err
		}
		if operation == "thread" && r.Key == "" {
			return fail("bad_request", "thread id is required")
		}
		var err error
		e, err = t.live(r.ExecutionID, 0)
		if err != nil {
			return err
		}
		cursor, err = parseHistoryCursor(e.AgentID, r)
		if err != nil {
			return err
		}
		if use := machineUseFrom(ctx); use != nil {
			t.recordLegacyUse(*use)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	searchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.reads, cancel)
	defer stop()

	match := literalMatch(r.Q)
	var mem *sql.DB
	if match != "" {
		release, err := s.agentSearches.acquire(searchCtx, e.AgentID)
		if err != nil {
			return nil, err
		}
		defer release()
		mem, err = openSQLite(s.driverName, ":memory:", 1, "PRAGMA temp_store=MEMORY", "CREATE VIRTUAL TABLE SearchBatch USING fts5(subject,body)")
		if err != nil {
			return nil, err
		}
		defer func() { _ = mem.Close() }()
		// Validate MATCH syntax up front so malformed input (such as an embedded NUL)
		// returns bad_request even when the agent has zero visible messages.
		if _, err = querySearchBatch(searchCtx, mem, match); err != nil {
			return nil, err
		}
	}

	var out map[string]any
	err = s.readTransact(searchCtx, func(t *transaction) error {
		if principal, ok := searchCtx.Value(authorizationKey{}).(Principal); ok {
			if err := t.authorize(principal, operation, r); err != nil {
				return err
			}
		}
		var err error
		out, err = t.readAgentHistory(e, r, cursor, match, mem)
		return err
	})
	return out, err
}

func querySearchBatch(ctx context.Context, mem *sql.DB, match string) (map[int]bool, error) {
	rawRows, err := mem.QueryContext(ctx, "SELECT rowid FROM SearchBatch WHERE SearchBatch MATCH ?", match)
	if err != nil {
		return nil, matchError(err)
	}
	rows := &queryRows{Rows: rawRows}
	defer func() { _ = rows.Close() }()
	hits := make(map[int]bool)
	for rows.Next() {
		var id int
		rows.Scan(&id)
		hits[id] = true
	}
	err = matchError(rows.Err())
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	return hits, nil
}

func indexAndMatchSearchBatch(ctx context.Context, mem *sql.DB, match string, entries []historyEntry) (map[int]bool, error) {
	if _, err := mem.ExecContext(ctx, "BEGIN"); err != nil {
		return nil, err
	}
	for i, e := range entries {
		if _, err := mem.ExecContext(ctx, "INSERT INTO SearchBatch(rowid,subject,body) VALUES(?,?,?)", i+1, e.subject, e.body); err != nil {
			return nil, err
		}
	}
	if _, err := mem.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, err
	}
	return querySearchBatch(ctx, mem, match)
}
