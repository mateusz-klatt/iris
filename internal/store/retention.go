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

// Keep a direct predecessor for reply replay, and any earlier shim evidence
// needed by an active descendant. Recovering rows are active until expiry.
const heirNeedsIt = `(x.state='lost' AND (
 EXISTS (SELECT 1 FROM Execution c WHERE c.prior_execution_id=x.id AND c.state='active' AND c.repository_id=x.repository_id)
 OR EXISTS (WITH RECURSIVE heirs(id,state) AS (
   SELECT x.id,x.state UNION ALL
   SELECT c.id,c.state FROM heirs h JOIN Execution p ON p.id=h.id
   JOIN Execution c ON ` + shimLineageLink + `
   WHERE c.state='active' OR (c.state='lost' AND c.hook_seen_ms=0)
 ) SELECT 1 FROM heirs WHERE state='active')))`

// An Execution is history while mail, a claim or another Execution names it, so it stays.
//
// removableExecutions lists what is left. It reads each referring table once: Ack, Claim and
// parent_id have no index by Execution, so a lookup per Execution would scan them every time.
const removableExecutions = `SELECT x.id FROM Execution x WHERE x.id IS NOT NULL AND x.state<>'active' AND x.last_seen_ms<?
 AND x.id NOT IN (SELECT sender_execution_id FROM Message)
 AND x.id NOT IN (SELECT execution_id FROM Delivery WHERE execution_id IS NOT NULL)
 AND x.id NOT IN (SELECT execution_id FROM Ack)
 AND x.id NOT IN (SELECT execution_id FROM Claim)
 AND x.id NOT IN (SELECT parent_id FROM Execution WHERE parent_id IS NOT NULL)
 AND NOT ` + heirNeedsIt

// executionRemovable asks the same about one Execution.
const executionRemovable = `SELECT EXISTS(SELECT 1 FROM Execution x WHERE x.id=? AND x.state<>'active' AND x.last_seen_ms<?
 AND NOT EXISTS (SELECT 1 FROM Message WHERE sender_execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Delivery WHERE execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Ack WHERE execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Claim WHERE execution_id=x.id)
 AND NOT EXISTS (SELECT 1 FROM Execution c WHERE c.parent_id=x.id)
 AND NOT ` + heirNeedsIt + `)`

// usedSince says that the Execution x lives, was seen after the cutoff or sent mail.
const usedSince = `(x.state='active' OR x.last_seen_ms>?1 OR EXISTS (SELECT 1 FROM Message WHERE sender_execution_id=x.id))`

// silentRepositories lists the repositories that only their old mailboxes keep: nobody has set them up,
// they hold no mail, and nobody has worked there since the cutoff. How the last session went makes no
// difference, and neither does whether it is still stored. A retired mailbox still says when that was, so
// a repository stays on the list until a sweep has removed it.
//
// The conditions about mail are those of the view RetentionEmptyRepository. With fewer, mailboxes would
// retire in a repository that then stays.
const silentRepositories = `SELECT r.id FROM Repository r
 WHERE ` + notSetUp + ` AND ` + settledNotes + `
 AND EXISTS (SELECT 1 FROM Agent WHERE repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Agent WHERE repository_id=r.id AND (client='human' OR latest_terminal_ms>?1))
 AND NOT EXISTS (SELECT 1 FROM Claim WHERE repository_id=r.id AND (revoked_ms IS NULL OR revoked_ms>?1))
 AND NOT EXISTS (SELECT 1 FROM Waiter WHERE repository_id=r.id AND expires_ms>?1)
 AND NOT EXISTS (SELECT 1 FROM Message WHERE repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Agent a JOIN Delivery d ON d.recipient_agent_id=a.id WHERE a.repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Agent a JOIN Execution x ON x.agent_id=a.id WHERE a.repository_id=r.id AND ` + usedSince + `)
 AND NOT EXISTS (SELECT 1 FROM Execution x WHERE x.repository_id=r.id AND ` + usedSince + `)`

// retireAgents retires every mailbox of the silent repositories, and in the others each one whose last
// session ended long enough ago.
const retireAgents = `UPDATE Agent SET retired_ms=?1
 WHERE retired_ms IS NULL AND (repository_id IN (SELECT value FROM json_each(?3))
 OR (client<>'human' AND latest_terminal_state='ended' AND latest_terminal_ms<=?2
 AND NOT EXISTS (SELECT 1 FROM Execution x WHERE x.agent_id=Agent.id AND x.state='active')
 AND NOT EXISTS (SELECT 1 FROM Delivery d WHERE d.recipient_agent_id=Agent.id
  AND NOT EXISTS (SELECT 1 FROM Ack WHERE delivery_id=d.id))
 AND NOT EXISTS (SELECT 1 FROM Execution x JOIN Claim c ON c.execution_id=x.id WHERE x.agent_id=Agent.id
  AND c.revoked_ms IS NULL AND (c.expires_ms IS NULL OR c.expires_ms>?1))))`

const purgeRetiredAgents = `DELETE FROM Agent WHERE retired_ms IS NOT NULL
 AND NOT EXISTS (SELECT 1 FROM Execution WHERE agent_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM Delivery WHERE recipient_agent_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM Event WHERE agent_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM Operation WHERE principal_agent_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM Vote WHERE opener_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM VoteBallot WHERE agent_id=Agent.id)
 AND NOT EXISTS (SELECT 1 FROM ConsoleOperation o, json_each(o.recipient_ids_json) j
  WHERE o.tombstone=0 AND o.message_id IS NOT NULL AND o.result_json IS NOT NULL AND j.value=Agent.id)`

// notSetUp says that nobody has set up the repository r: it has the default policies and no contact, no
// account was given access, and no operator has limited the sharing of its handoffs. A limit that waits
// for a review was set by the hub.
const notSetUp = `r.case_policy='folded' AND r.conflict_action='deny' AND r.auto_claim_scope='repository' AND r.contact_agent_id IS NULL
 AND NOT EXISTS (SELECT 1 FROM ConsoleRepositoryAccess WHERE repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM RepositoryNoteScope WHERE repository_id=r.id AND mcp_update=0 AND sharing_review=0)`

// removableRepositories lists the empty repositories that nothing names any more, if they have been empty
// since the cutoff or are among the silent ones. One that has been empty for so long goes even if somebody
// has set it up, unless it has handoffs (ADR 057).
const removableRepositories = `SELECT r.id FROM Repository r
 WHERE (r.empty_since_ms<=?1 OR r.id IN (SELECT value FROM json_each(?2))) AND ` + unusedRepository + `
 AND ` + settledNotes + `
 AND (NOT EXISTS (SELECT 1 FROM ScopedNote WHERE repository_id=r.id) OR ` + notSetUp + `)
 AND NOT EXISTS (SELECT 1 FROM ConsoleOperation WHERE origin_repository_id=r.id)
 AND r.id NOT IN (SELECT j.value
  FROM (SELECT result_json FROM Operation UNION ALL SELECT result_json FROM ConsoleOperation) o,
  json_tree(CASE WHEN json_valid(o.result_json) THEN o.result_json END) j
  WHERE j.key='repository_id' AND j.type='text')`

// Sweep prunes aged coordination history, retires qualifying mailboxes and removes
// repositories that have been empty or silent long enough (ADR 006). It preserves mail and the records
// it still names. Each step commits on its own, so the writer is free between them. A failed
// step leaves the committed ones in place, and the next sweep continues.
//
// Mailboxes retire before their last Executions go. In the other order, a session that registers
// between the two steps would find no ended Execution to refuse it, and take over the old mailbox.
func (s *Store) Sweep(ctx context.Context) (map[string]int64, error) {
	removed := map[string]int64{}
	if err := s.sweepHistory(ctx, removed); err != nil {
		return nil, err
	}
	cutoff, err := s.retireMailboxes(ctx, removed)
	if err != nil {
		return nil, err
	}
	if err := s.sweepExecutions(ctx, cutoff, removed); err != nil {
		return nil, err
	}
	if err := s.sweepRepositories(ctx, removed); err != nil {
		return nil, err
	}
	// Connector cleanup runs in short transactions of its own too (ADR 045).
	if err := s.sweepConnectors(ctx); err != nil {
		return nil, err
	}
	return removed, nil
}

// sweepHistory prunes events, retry records, finished claims and past waits, and saves the clocks. It
// lists the events without holding the writer, because that means reading all of them.
//
// A wait goes with its session, too. But mail can keep a session for good, and its wait would keep the
// repository of the claim that refused it.
func (s *Store) sweepHistory(ctx context.Context, removed map[string]int64) error {
	var events string
	err := s.readTransact(ctx, func(t *transaction) error {
		now := t.s.clock.Now()
		return t.row(sweepListEventsSQL, now.Add(-eventHorizon).UnixMilli(), now.Add(-eventSettled).UnixMilli()).Scan(&events)
	})
	if err != nil {
		return err
	}
	return s.transact(ctx, "sweep_history", func(t *transaction) error {
		// One reading serves the marks and the deletions. With two, an event that came of age in
		// between would be deleted without its mark, and a monitor would miss it without a reset.
		now := t.s.clock.Now()
		ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
		retryCutoff := t.retryNow() - operationHorizon.Milliseconds()
		if _, err := t.exec(sweepPruneMarksSQL, ms(eventHorizon), ms(eventSettled), events); err != nil {
			return err
		}
		steps := []struct {
			name, query string
			args        []any
		}{
			{"events", sweepDeleteEventsSQL, []any{ms(eventHorizon), ms(eventSettled), events}},
			{"operations", expireOperations, []any{retryCutoff}},
			{"operations", expireConsoleOperations, []any{retryCutoff}},
			{"claims", `DELETE FROM Claim WHERE COALESCE(revoked_ms,expires_ms)<?`, []any{ms(finishedHorizon)}},
			{"waits", `DELETE FROM Waiter WHERE expires_ms<?`, []any{ms(finishedHorizon)}},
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

// retireMailboxes retires ended mailboxes and those of silent repositories, and dates the repositories
// this leaves empty. The checks, the changes and the console's notification commit together, so a
// registration or incoming mail that commits first keeps its mailbox. It returns the time by which a
// session had to end.
func (s *Store) retireMailboxes(ctx context.Context, removed map[string]int64) (cutoff int64, err error) {
	err = s.transact(ctx, "retire_mailboxes", func(t *transaction) error {
		// Read with the writer in hand: after a long wait, an earlier time could precede the
		// moment a repository became empty.
		now := t.s.clock.Now().UnixMilli()
		cutoff = now - finishedHorizon.Milliseconds()
		silent, err := t.silentRepositories(cutoff)
		if err != nil {
			return err
		}
		res, err := t.exec(retireAgents, now, cutoff, silent)
		if err != nil {
			return err
		}
		removed["agents"], _ = res.RowsAffected() // modernc's sqlite always reports it
		if _, err = t.exec(`UPDATE Repository SET contact_agent_id=NULL WHERE contact_agent_id IN
 (SELECT id FROM Agent WHERE retired_ms IS NOT NULL)`); err != nil {
			return err
		}
		if err = t.recordEmptyRepositories(now); err != nil {
			return err
		}
		return t.announceCleanup(removed["agents"])
	})
	return cutoff, err
}

// silentRepositories returns the ids of the silent repositories as a JSON array.
func (t *transaction) silentRepositories(cutoff int64) (ids string, err error) {
	err = t.row("SELECT json_group_array(id) FROM ("+silentRepositories+")", cutoff).Scan(&ids)
	return ids, err
}

// announceCleanup gives the legacy console, which reads the Event cursor, one change to observe
// for a committed cleanup of n rows. Account readers use scoped revisions.
func (t *transaction) announceCleanup(n int64) error {
	if n == 0 {
		return nil
	}
	return t.event("", "", "changed", "")
}

// sweepExecutions removes every Execution that nothing names any more. It lists them without
// holding the writer and then deletes one per transaction: SQLite looks for references to a
// deleted Execution in every table that can name it, and scans those without an index, so many
// deletions in one transaction kept every session waiting for seconds (#974).
//
// The cutoff is the one the mailboxes retired by. A later one could remove the last Execution of
// a session whose mailbox was just too young to retire, and leave that mailbox to be taken over.
// An Execution ages from its last sign of life and a mailbox from its end, so a session that ended
// some time after its last sign of life can still lose the Execution first.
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
		err := s.transact(ctx, "sweep_executions", func(t *transaction) error {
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

// sweepRepositories deletes the retired mailboxes that nothing refers to any more, and then the
// repositories that have been empty long enough or are silent, with their aliases and console grants.
func (s *Store) sweepRepositories(ctx context.Context, removed map[string]int64) error {
	return s.transact(ctx, "sweep_repositories", func(t *transaction) error {
		cutoff := t.s.clock.Now().Add(-finishedHorizon).UnixMilli()
		// Which repositories are silent is asked again here: since their mailboxes retired, somebody can
		// have been given access to one or have changed its settings. It is asked before the mailboxes
		// go, because they say when the repository was last used.
		silent, err := t.silentRepositories(cutoff)
		if err != nil {
			return err
		}
		if _, err := t.exec(purgeRetiredAgents); err != nil {
			return err
		}
		// Working out the set reads every retry record, so it is done once, and what follows
		// takes the repositories from this list.
		var empty string
		if err := t.row("SELECT json_group_array(id) FROM ("+removableRepositories+")", cutoff, silent).Scan(&empty); err != nil {
			return err
		}
		n, err := t.removeRepositories(set{"SELECT value FROM json_each(?)", []any{empty}}, noteActorSystem)
		if err != nil {
			return err
		}
		removed["repositories"] = n
		return t.announceCleanup(n)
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
		case first || removed["events"]+removed["operations"]+removed["claims"]+removed["waits"]+removed["executions"]+removed["agents"]+removed["repositories"] > 0:
			_, _ = fmt.Fprintf(log, "iris: retention sweep removed %d events, %d idempotency records, %d finished claims, %d past waits, %d Executions, retired %d Agents and removed %d repositories\n", removed["events"], removed["operations"], removed["claims"], removed["waits"], removed["executions"], removed["agents"], removed["repositories"])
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
