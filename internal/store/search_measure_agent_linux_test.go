//go:build linux

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// measureAgentLimits times one bounded step, starting at the search limiter.
// Session lookup and authorization are outside the measurement. On an offline
// clone we sample two busy mailboxes serially and return only combined figures.
func measureAgentLimits(ctx context.Context, s *Store, c searchMeasureConfig) (any, error) {
	if c.Mode == "backup" {
		// searchFixture assigns the first c.Repos numbers to the write
		// probes. Their mail can outnumber every mailbox in a small backup.
		rows, err := s.readDB.QueryContext(ctx, `SELECT a.id,a.repository_id FROM Delivery d
   JOIN Agent a ON a.id=d.recipient_agent_id
   JOIN MeasureRepo r ON r.repo=a.repository_id
   WHERE r.n>?
   GROUP BY d.recipient_agent_id ORDER BY count(*) DESC,d.recipient_agent_id LIMIT 2`, c.Repos)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var agents []execution
		for rows.Next() {
			var e execution
			if err := rows.Scan(&e.AgentID, &e.Repo); err != nil {
				return nil, err
			}
			agents = append(agents, e)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(agents) == 0 {
			return []any{}, nil
		}
		return measureAgentGroup(ctx, s, agents, 0, 0)
	}
	var results []any
	for _, width := range []int{128, 16 << 10} {
		series, err := measureAgentSeries(ctx, width)
		if err != nil {
			return nil, err
		}
		results = append(results, series...)
	}
	return results, nil
}

// Use a separate store so these rows cannot change the measured index sizes.
// Each message appears in two mailboxes, once as sent and once as received.
func measureAgentSeries(ctx context.Context, width int) ([]any, error) {
	dir, err := os.MkdirTemp(os.Getenv("TMPDIR"), "agents-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	var space unix.Statfs_t
	if err := unix.Statfs(dir, &space); err != nil {
		return nil, err
	}
	// Leave room for the largest mailbox, the shared index and WAL checkpoints.
	if space.Bavail*uint64(space.Bsize) < uint64(2*20000*width+(128<<20)) {
		return nil, errors.New("insufficient scratch space for agent measurements")
	}
	s, err := Open(filepath.Join(dir, "agents.db"), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = s.Close() }()
	if _, err = s.db.ExecContext(ctx, `INSERT INTO Repository(id,root_commit) VALUES ('r','sample');
   INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot)
   VALUES ('a','sender','r','sample','codex','/sample',1),('b','reader','r','sample','codex','/sample',2);
   INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,deadline_tick_ms,state,client_pid,client_pid_start_ms,single_session)
   VALUES ('e','a','r','sample','codex','sample',1,'/sample','main',1,0,'lost',0,0,0)`); err != nil {
		return nil, err
	}
	agents := []execution{{AgentID: "a", Repo: "r"}, {AgentID: "b", Repo: "r"}, {AgentID: "a", Repo: "r"}}
	const sentence = "The build completed and all checks passed. "
	body := strings.Repeat(sentence, 1+width/len(sentence))[:width]
	var results []any
	inserted := 0
	for _, n := range []int{100, 1000, 5000, 20000} {
		for inserted < n {
			upper := min(inserted+250, n)
			err := s.transact(ctx, "test_write", func(t *transaction) error {
				if _, err := t.exec(`WITH RECURSIVE seq(i) AS (SELECT ? UNION ALL SELECT i+1 FROM seq WHERE i<?)
     INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id)
     SELECT 'm'||i,'e',?,?,i,'r','t' FROM seq`, inserted+1, upper, agentMeasureSubject, body); err != nil {
					return err
				}
				_, err := t.exec(`INSERT INTO Delivery(id,message_id,recipient_agent_id)
    SELECT 'd'||rowid,id,'b' FROM Message WHERE rowid>? AND rowid<=?`, inserted, upper)
				return err
			})
			if err != nil {
				return nil, err
			}
			inserted = upper
		}
		result, err := measureAgentGroup(ctx, s, agents, n, width)
		if err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	return results, nil
}

const agentMeasureSubject = "Build report"

type agentStepMeasure struct {
	wait, scan      time.Duration
	messages, bytes int
	active          int
	more            bool
	err             error
}

// On synthetic data two different agents can run side by side. A second
// request by the sender has to wait on the same per-agent limiter as Iris.
func measureAgentGroup(ctx context.Context, s *Store, agents []execution, n, width int) (any, error) {
	runtime.GC()
	var start, mem runtime.MemStats
	runtime.ReadMemStats(&start)
	peak := start.HeapAlloc
	samples := make(chan agentStepMeasure, len(agents))
	run := func(e execution) {
		var m agentStepMeasure
		m.err = m.search(ctx, s, e)
		samples <- m
	}
	if n == 0 {
		go func() {
			for _, e := range agents {
				run(e)
			}
		}()
	} else {
		for _, e := range agents {
			go run(e)
		}
	}
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	var waits, scans []time.Duration
	var messages, size, maxActive int
	var firstErr error
	for len(scans) < len(agents) {
		select {
		case <-tick.C:
		case m := <-samples:
			if m.err != nil && firstErr == nil {
				firstErr = m.err
			}
			if firstErr == nil && (m.messages > defaultAgentSearchMaxMessages || m.bytes > defaultAgentSearchMaxBytes || m.active > maxConcurrentAgentSearches) {
				firstErr = errors.New("agent search exceeded its limits")
			}
			if n > 0 && firstErr == nil {
				want := min(n, defaultAgentSearchMaxMessages, defaultAgentSearchMaxBytes/(width+len(agentMeasureSubject)))
				if m.messages != want || m.bytes != want*(width+len(agentMeasureSubject)) || m.more != (want < n) {
					firstErr = errors.New("agent search did not respect its scan budget")
				}
			}
			waits = append(waits, m.wait)
			scans = append(scans, m.scan)
			messages += m.messages
			size += m.bytes
			maxActive = max(maxActive, m.active)
		}
		runtime.ReadMemStats(&mem)
		peak = max(peak, mem.HeapAlloc)
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return map[string]any{
		"synthetic_mailbox_messages": n, "synthetic_body_bytes": width,
		"searches": len(scans), "peak_searches": maxActive, "scan_ms": measureStats(scans), "wait_ms": measureStats(waits),
		"scanned_messages": messages, "scanned_bytes": size,
		"sampled_peak_heap_bytes": peak, "sampled_heap_growth_bytes": peak - start.HeapAlloc,
		"allocated_bytes": mem.TotalAlloc - start.TotalAlloc,
	}, nil
}

func (m *agentStepMeasure) search(ctx context.Context, s *Store, e execution) error {
	start := time.Now()
	release, err := s.agentSearches.acquire(ctx, e.AgentID)
	if err != nil {
		return err
	}
	defer release()
	m.wait = time.Since(start)
	s.agentSearches.mu.Lock()
	m.active = s.agentSearches.active
	s.agentSearches.mu.Unlock()
	start = time.Now()
	mem, err := openSQLite(s.driverName, ":memory:", 1, "PRAGMA temp_store=MEMORY", "CREATE VIRTUAL TABLE SearchBatch USING fts5(subject,body)")
	if err != nil {
		return err
	}
	defer func() { _ = mem.Close() }()
	r := Request{Q: "irisprobeabsentterm676"}
	cursor, err := parseHistoryCursor(e.AgentID, r)
	if err != nil {
		return err
	}
	match := literalMatch(r.Q)
	if _, err = querySearchBatch(ctx, mem, match); err != nil {
		return err
	}
	err = s.readTransact(ctx, func(t *transaction) error {
		result, err := t.readAgentHistory(e, r, cursor, match, mem)
		if err == nil {
			m.more = result["next"] != ""
		}
		return err
	})
	m.scan = time.Since(start)
	if err != nil {
		return err
	}
	return mem.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(length(CAST(subject AS BLOB))+length(CAST(body AS BLOB))),0) FROM SearchBatch`).Scan(&m.messages, &m.bytes)
}
