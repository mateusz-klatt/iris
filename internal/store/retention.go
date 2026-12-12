package store

import (
	"context"
	"fmt"
	"io"
	"time"
)

// Retention horizons (ADR 006). A client keeps a retry key for at most ten minutes, so a day of
// idempotency records always covers a retry.
const (
	eventHorizon     = 7 * 24 * time.Hour
	eventSettled     = time.Hour
	operationHorizon = 24 * time.Hour
	finishedHorizon  = 30 * 24 * time.Hour
)

// expireConnectorRetries deletes connector retry records a day old on the connector clock, which
// their lookup uses, so a wall clock that was behind when one was stored cannot drop it early.
const expireConnectorRetries = `DELETE FROM ConsoleOperation INDEXED BY console_operation_connector_time
 WHERE ` + connectorKeyIn + ` AND ` + connectorKeyAt + `<? AND key GLOB ?`

// expireConsoleRetries deletes the other retry records of the console, by the wall clock. A key
// with a time after the connector clock is one of those: a send persists that clock, so only a
// console, before the namespace was reserved, or a hub older than that stored it.
const expireConsoleRetries = `DELETE FROM ConsoleOperation WHERE created_ms<? AND (key NOT GLOB ? OR ` + connectorKeyAt + `>?)`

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
// it still names. A failed coordination sweep leaves the database and stream notifications
// untouched. Connector cleanup follows in batches that each commit on their own.
func (s *Store) Sweep(ctx context.Context) (map[string]int64, error) {
	removed := map[string]int64{}
	err := s.transact(ctx, func(t *transaction) error {
		now := t.s.clock.Now()
		ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
		connectorNow := t.connectorNow()
		steps := []struct {
			name, query string
			args        []any
		}{
			{"events", `DELETE FROM Event WHERE created_ms<? OR (created_ms<? AND seq<=(SELECT MIN(c.seq) FROM Cursor c JOIN Execution e ON e.id=c.execution_id WHERE e.state='active'))`, []any{ms(eventHorizon), ms(eventSettled)}},
			{"operations", `DELETE FROM Operation WHERE created_ms<?`, []any{ms(operationHorizon)}},
			{"operations", expireConsoleRetries, []any{ms(operationHorizon), connectorKeyGlob, connectorNow}},
			{"operations", expireConnectorRetries, []any{connectorNow - operationHorizon.Milliseconds(), connectorKeyGlob}},
			{"claims", `DELETE FROM Claim WHERE COALESCE(revoked_ms,expires_ms)<?`, []any{ms(finishedHorizon)}},
		}
		for _, step := range steps {
			res, err := t.exec(step.query, step.args...)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected() // modernc's sqlite always reports it
			removed[step.name] += n
			// The connector clock that made these records old enough is persisted in the
			// transaction that deletes them. Otherwise a stop before the connector cleanup below
			// could restart the clock behind them, and an identical retry would send again.
			if step.query == expireConnectorRetries && n > 0 {
				if _, err = t.persistConnectorClock(); err != nil {
					return err
				}
			}
		}
		// An Execution is history while mail or another Execution names it, so it stays.
		const gone = `SELECT id FROM Execution x WHERE x.state<>'active' AND x.last_seen_ms<?
 AND NOT EXISTS (SELECT 1 FROM Message WHERE sender_execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Delivery WHERE execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Ack WHERE execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Claim WHERE execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Execution c WHERE c.parent_id=x.id)`
		cutoff := ms(finishedHorizon)
		for _, table := range []string{"Cursor", "Waiter", "ShellSnapshot", "ReducedShellSnapshot", "Event"} {
			if _, err := t.exec("DELETE FROM "+table+" WHERE execution_id IN ("+gone+")", cutoff); err != nil {
				return err
			}
		}
		res, err := t.exec("DELETE FROM Execution WHERE id IN ("+gone+")", cutoff)
		if err != nil {
			return err
		}
		removed["executions"], _ = res.RowsAffected()

		res, err = t.exec(retireAgents, now.UnixMilli(), cutoff)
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
		if err = t.recordEmptyRepositories(now.UnixMilli()); err != nil {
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
	if err != nil {
		return nil, err
	}
	// Connector cleanup runs afterwards in short transactions of its own (ADR 045), so a backlog
	// never holds the writer for long. A failure there leaves the committed sweep above in place.
	if err = s.sweepConnectors(ctx); err != nil {
		return nil, err
	}
	return removed, nil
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
