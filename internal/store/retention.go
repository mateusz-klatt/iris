package store

import (
	"context"
	"fmt"
	"io"
	"time"
)

// Retention horizons (ADR 006). A client keeps a retry key for at most ten minutes, so a day of
// idempotency records always covers a retry. That day is one of the retry clock (ADR 047), so a
// wall clock that jumps cannot end it early. The other horizons are wall time.
const (
	eventHorizon     = 7 * 24 * time.Hour
	eventSettled     = time.Hour
	operationHorizon = 24 * time.Hour
	finishedHorizon  = 30 * 24 * time.Hour
)

// The deletions of the retry records a day old, of agents and of console accounts, whose connectors
// are included.
const (
	expireOperations        = `DELETE FROM Operation WHERE retry_ms<?`
	expireConsoleOperations = `DELETE FROM ConsoleOperation WHERE retry_ms<?`
)

// An Execution is history while mail, a claim or another Execution names it, so it stays.
//
// removableExecutions lists what is left. It reads each referring table once: Ack, Claim and
// parent_id have no index by Execution, so a lookup per Execution would scan them every time.
const removableExecutions = `SELECT x.id FROM Execution x WHERE x.state<>'active' AND x.last_seen_ms<?
 AND x.id NOT IN (SELECT sender_execution_id FROM Message)
 AND x.id NOT IN (SELECT execution_id FROM Delivery WHERE execution_id IS NOT NULL)
 AND x.id NOT IN (SELECT execution_id FROM Ack)
 AND x.id NOT IN (SELECT execution_id FROM Claim)
 AND x.id NOT IN (SELECT parent_id FROM Execution WHERE parent_id IS NOT NULL)`

// executionRemovable asks the same about one Execution.
const executionRemovable = `SELECT EXISTS(SELECT 1 FROM Execution x WHERE x.id=? AND x.state<>'active' AND x.last_seen_ms<?
 AND NOT EXISTS (SELECT 1 FROM Message WHERE sender_execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Delivery WHERE execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Ack WHERE execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Claim WHERE execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Execution c WHERE c.parent_id=x.id))`

const retireAgents = `UPDATE Agent SET retired_ms=?1
 WHERE retired_ms IS NULL AND client<>'human' AND latest_terminal_state='ended' AND latest_terminal_ms<=?2
 AND NOT EXISTS (SELECT 1 FROM Execution x WHERE x.agent_id=Agent.id AND x.state='active')
 AND NOT EXISTS (SELECT 1 FROM Delivery d WHERE d.recipient_agent_id=Agent.id
  AND NOT EXISTS (SELECT 1 FROM Ack WHERE delivery_id=d.id))
 AND NOT EXISTS (SELECT 1 FROM Execution x JOIN Claim c ON c.execution_id=x.id WHERE x.agent_id=Agent.id
  AND c.revoked_ms IS NULL AND (c.expires_ms IS NULL OR c.expires_ms>?1))`

const purgeRetiredAgents = `DELETE FROM Agent WHERE retired_ms IS NOT NULL
 AND NOT EXISTS (SELECT 1 FROM Execution WHERE agent_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM Delivery WHERE recipient_agent_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM Event WHERE agent_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM Operation WHERE principal_agent_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM Vote WHERE opener_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM VoteBallot WHERE agent_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM ConsoleOperation o, json_each(o.recipient_ids_json) j
  WHERE o.tombstone=0 AND o.message_id IS NOT NULL AND o.result_json IS NOT NULL AND j.value=Agent.id)`

const removableRepositories = `SELECT r.id FROM Repository r
 WHERE r.empty_since_ms<=? AND r.id IN (SELECT id FROM RetentionEmptyRepository)
 AND NOT EXISTS (SELECT 1 FROM Agent WHERE repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Execution WHERE repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Claim WHERE repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Waiter WHERE repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM ConsoleOperation WHERE origin_repository_id=r.id)
 AND r.id NOT IN (SELECT j.value
  FROM (SELECT result_json FROM Operation UNION ALL SELECT result_json FROM ConsoleOperation) o,
  json_tree(CASE WHEN json_valid(o.result_json) THEN o.result_json END) j
  WHERE j.key='repository_id' AND j.type='text')`

// Sweep prunes aged coordination history, retires qualifying ended mailboxes and removes
// repositories that have been empty long enough (ADR 006). It preserves mail and the records
// it still names. Each step commits on its own, so the writer is free between them: the
// history, every removable Execution, then mailboxes with their repositories, then connector
// credentials. A failed step leaves the committed ones in place, and the next sweep continues.
func (s *Store) Sweep(ctx context.Context) (map[string]int64, error) {
	removed := map[string]int64{}
	now := s.clock.Now()
	if err := s.sweepHistory(ctx, now, removed); err != nil {
		return nil, err
	}
	cutoff := now.Add(-finishedHorizon).UnixMilli()
	if err := s.sweepExecutions(ctx, cutoff, removed); err != nil {
		return nil, err
	}
	if err := s.sweepMailboxes(ctx, now.UnixMilli(), cutoff, removed); err != nil {
		return nil, err
	}
	// Connector cleanup runs in short transactions of its own too (ADR 045).
	if err := s.sweepConnectors(ctx); err != nil {
		return nil, err
	}
	return removed, nil
}

// sweepHistory prunes events, retry records and finished claims, and saves the clocks.
func (s *Store) sweepHistory(ctx context.Context, now time.Time, removed map[string]int64) error {
	return s.transact(ctx, func(t *transaction) error {
		ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
		retryCutoff := t.retryNow() - operationHorizon.Milliseconds()
		if _, err := t.exec(sweepPruneMarksSQL, ms(eventHorizon), ms(eventSettled)); err != nil {
			return err
		}
		steps := []struct {
			name, query string
			args        []any
		}{
			{"events", sweepDeleteEventsSQL, []any{ms(eventHorizon), ms(eventSettled)}},
			{"operations", expireOperations, []any{retryCutoff}},
			{"operations", expireConsoleOperations, []any{retryCutoff}},
			{"claims", `DELETE FROM Claim WHERE COALESCE(revoked_ms,expires_ms)<?`, []any{ms(finishedHorizon)}},
		}
		for _, step := range steps {
			res, err := t.exec(step.query, step.args...)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected() // modernc's sqlite always reports it
			removed[step.name] += n
		}
		// Each sweep saves the clocks, so a crash loses about an hour of counted time at most. The
		// save commits with the deletions: a clock that cannot be saved deletes nothing either.
		return t.saveClocks()
	})
}

// sweepExecutions removes every Execution that nothing names any more. It lists them without
// holding the writer and then deletes one per transaction: SQLite looks for references to a
// deleted Execution in every table that can name it, and scans those without an index, so many
// deletions in one transaction kept every session waiting for seconds (#974).
func (s *Store) sweepExecutions(ctx context.Context, cutoff int64, removed map[string]int64) error {
	var gone []string
	err := s.readTransact(ctx, func(t *transaction) error {
		rows, err := t.rows(removableExecutions, cutoff)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			rows.Scan(&id)
			gone = append(gone, id)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	for _, id := range gone {
		err := s.transact(ctx, func(t *transaction) error {
			// A session can have started to use the Execution since it was listed.
			var removable bool
			if err := t.row(executionRemovable, id, cutoff).Scan(&removable); err != nil || !removable {
				return err
			}
			for _, table := range []string{"Cursor", "Waiter", "ShellSnapshot", "ReducedShellSnapshot", "Event"} {
				if _, err := t.exec("DELETE FROM "+table+" WHERE execution_id=?", id); err != nil {
					return err
				}
			}
			if _, err := t.exec("DELETE FROM Execution WHERE id=?", id); err != nil {
				return err
			}
			removed["executions"]++
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// sweepMailboxes retires ended mailboxes and removes long empty repositories. Eligibility,
// deletion and the console's notification commit together, so a registration or incoming mail
// that commits first keeps its mailbox.
func (s *Store) sweepMailboxes(ctx context.Context, now, cutoff int64, removed map[string]int64) error {
	return s.transact(ctx, func(t *transaction) error {
		res, err := t.exec(retireAgents, now, cutoff)
		if err != nil {
			return err
		}
		removed["agents"], _ = res.RowsAffected()
		if _, err = t.exec(`UPDATE Repository SET contact_agent_id=NULL WHERE contact_agent_id IN
 (SELECT id FROM Agent WHERE retired_ms IS NOT NULL)`); err != nil {
			return err
		}
		if _, err = t.exec(purgeRetiredAgents); err != nil {
			return err
		}
		if err = t.recordEmptyRepositories(now); err != nil {
			return err
		}

		// Grant and alias removal does not change eligibility. The same set is
		// therefore safe to use until the final repository delete.
		repos := set{removableRepositories, []any{cutoff}}
		if err = t.revokeRepositoryConsoleAccess(repos); err != nil {
			return err
		}
		if _, err = t.exec("DELETE FROM RepositoryAlias WHERE repository_id IN ("+repos.q+")", repos.args...); err != nil {
			return err
		}
		res, err = t.exec("DELETE FROM Repository WHERE id IN ("+repos.q+")", repos.args...)
		if err != nil {
			return err
		}
		removed["repositories"], _ = res.RowsAffected()
		// Account readers use scoped revisions. The legacy console reads the Event
		// cursor, so give it one change to observe for the committed cleanup.
		if removed["agents"]+removed["repositories"] > 0 {
			return t.event("", "", "changed", "")
		}
		return nil
	})
}

// RunSweeps sweeps at once and then every interval until ctx ends. The first sweep after a
// deploy can remove a lot, so its counts are written to log; later ones write only what they
// removed, and a failed sweep is reported and retried at the next tick.
func (s *Store) RunSweeps(ctx context.Context, every time.Duration, log io.Writer) {
	report := func(first bool) {
		removed, err := s.Sweep(ctx)
		switch {
		case ctx.Err() != nil:
			// The hub is stopping; a sweep it cut short is not a failure to report.
		case err != nil:
			_, _ = fmt.Fprintf(log, "iris: retention sweep failed: %v\n", err)
		case first || removed["events"]+removed["operations"]+removed["claims"]+removed["executions"]+removed["agents"]+removed["repositories"] > 0:
			_, _ = fmt.Fprintf(log, "iris: retention sweep removed %d events, %d idempotency records, %d finished claims, %d Executions, retired %d Agents and removed %d repositories\n", removed["events"], removed["operations"], removed["claims"], removed["executions"], removed["agents"], removed["repositories"])
		}
	}
	report(true)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			report(false)
		}
	}
}
