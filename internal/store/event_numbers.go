package store

import (
	"crypto/sha256"
	"fmt"
)

// eventNumbersVersion is the schema version that adds per-agent event sequences (ADR 048).
const eventNumbersVersion = 51

// agentStream derives an agent's own UUID-shaped stream ID from the hub's stream ID and the
// agent ID without storing another column. A marked restore rotates the hub's stream ID and
// with it every agent's stream ID. Using per-agent streams lets existing clients treat a
// session moving to another agent as fresh attention without changing client code (ADR 048).
func agentStream(hubStream, agentID string) string {
	sum := sha256.Sum256([]byte(hubStream + "\x00" + agentID))
	sum[6] = (sum[6] & 0x0f) | 0x80 // version 8
	sum[8] = (sum[8] & 0x3f) | 0x80 // RFC variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

const (
	eventMarksSQL = `SELECT event_seq,pruned_through FROM Agent WHERE id=?`

	repairEventSeqSQL   = `UPDATE Event SET agent_seq=seq WHERE agent_id IS NOT NULL AND agent_seq IS NULL`
	repairAgentMarksSQL = `UPDATE Agent SET
 event_seq=MAX(event_seq,COALESCE((SELECT seq FROM sqlite_sequence WHERE name='Event'),0)),
 pruned_through=MAX(pruned_through,COALESCE((SELECT MIN(seq) FROM Event)-1,(SELECT seq FROM sqlite_sequence WHERE name='Event'),0))`

	// eventFloorSQL is how far all monitors of an agent have read.
	eventFloorSQL = `WITH floor(agent_id,seq) AS MATERIALIZED (
 SELECT e.agent_id,MIN(c.seq) FROM Cursor c JOIN Execution e ON e.id=c.execution_id
 WHERE e.state='active' GROUP BY e.agent_id)
`

	// agedEventSQL is whether an Event may go: it is older than ?1, or older than ?2 and no monitor
	// waits for it.
	agedEventSQL = `(created_ms<?1 OR (created_ms<?2 AND (agent_id IS NULL
 OR agent_seq<=(SELECT seq FROM floor WHERE floor.agent_id=Event.agent_id))))`

	// sweepListEventsSQL reads every Event, so it runs without the writer (#974). The two statements
	// that change something look up the Events of its list, ?3, and check each one again, because a
	// monitor can have gone back since.
	sweepListEventsSQL = eventFloorSQL + `SELECT json_group_array(seq) FROM Event WHERE ` + agedEventSQL
	listedEventSQL     = `seq IN (SELECT value FROM json_each(?3)) AND ` + agedEventSQL

	sweepPruneMarksSQL = eventFloorSQL + `UPDATE Agent SET pruned_through=gone.through FROM (
 SELECT agent_id,MAX(agent_seq) AS through FROM Event NOT INDEXED WHERE agent_id IS NOT NULL AND ` + listedEventSQL + `
 GROUP BY agent_id) AS gone
WHERE gone.agent_id=Agent.id AND gone.through>Agent.pruned_through`

	sweepDeleteEventsSQL = eventFloorSQL + `DELETE FROM Event WHERE ` + listedEventSQL

	prunePrefixMarksSQL = `UPDATE Agent SET pruned_through=gone.through FROM (
 SELECT agent_id,MAX(agent_seq) AS through FROM Event WHERE agent_id IS NOT NULL AND seq<=? GROUP BY agent_id
) AS gone WHERE gone.agent_id=Agent.id AND gone.through>Agent.pruned_through`
)

func (t *transaction) eventMarks(agent string) (high, pruned int64, err error) {
	err = t.row(eventMarksSQL, agent).Scan(&high, &pruned)
	return high, pruned, err
}

// repairEventNumbers repairs events and agent marks written by an older hub that ran between
// starts of this binary. Because Meta.boot_epoch increments on every Open, a mismatch against
// FeatureEpoch('event_numbers') detects any intervening older start in the same transaction.
func (t *transaction) repairEventNumbers() error {
	var metaEpoch, featureEpoch int64
	if err := t.row("SELECT (SELECT boot_epoch FROM Meta WHERE id=1),(SELECT boot_epoch FROM FeatureEpoch WHERE feature='event_numbers')").Scan(&metaEpoch, &featureEpoch); err != nil {
		return err
	}
	if metaEpoch == featureEpoch {
		return nil
	}
	if _, err := t.exec(repairEventSeqSQL); err != nil {
		return err
	}
	_, err := t.exec(repairAgentMarksSQL)
	return err
}

func (t *transaction) saveEventNumbersEpoch() error {
	_, err := t.exec("UPDATE FeatureEpoch SET boot_epoch=(SELECT boot_epoch FROM Meta WHERE id=1) WHERE feature='event_numbers'")
	return err
}
