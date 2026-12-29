package store

import (
	"context"
	"fmt"
)

// The retry clock (ADR 047) dates retry records and decides how old they are. It counts only the
// time that the hub has been running, so no step of the wall clock changes a record's age. Time that
// the hub could not count makes a record look younger than it is, never older: a record that lives
// too long costs little, while one that is dropped too early lets a repeat do the work again.

// firstRetryClockSQL gives the clock its first value, the only one taken from the wall clock. Any
// number would do. This one keeps the values readable as times.
const firstRetryClockSQL = `INSERT INTO RetryClock(id,saved_ms) SELECT 1,MAX(?,floor_ms) FROM ConnectorRequestExpiry WHERE id=1`

// resumeRetryClockSQL is the later of the saved value and the newest record's time, so after a crash
// the clock is not behind a record that was stored.
const resumeRetryClockSQL = `SELECT MAX(saved_ms,
 IFNULL((SELECT MAX(retry_ms) FROM Operation),saved_ms),
 IFNULL((SELECT MAX(retry_ms) FROM ConsoleOperation),saved_ms)) FROM RetryClock WHERE id=1`

// dateRecordsSQL dates the records of a table that have no retry time.
const dateRecordsSQL = "UPDATE %s SET retry_ms=? WHERE retry_ms IS NULL"

// startRetryClock resumes the clock and then dates the records without a time: those from before
// migration 044 and those that an older hub stored after a rollback. They count as new, because
// nothing says how much running time has passed since.
func (t *transaction) startRetryClock() error {
	s := t.s
	if err := t.row(resumeRetryClockSQL).Scan(&s.retryClockMS); err != nil {
		return err
	}
	s.retryClockTick = s.clock.Tick()
	for _, table := range []string{"Operation", "ConsoleOperation"} {
		if _, err := t.execQuiet(fmt.Sprintf(dateRecordsSQL, table), s.retryClockMS); err != nil {
			return err
		}
	}
	return nil
}

// retryNow is the retry clock in milliseconds: the value this start resumed from and the monotonic
// time since. Neither of the two changes after the start, so reading them takes no lock.
func (t *transaction) retryNow() int64 {
	return t.s.retryClockMS + t.s.clock.Tick() - t.s.retryClockTick
}

// saveClocks saves the retry clock and the connector clock, so a restart keeps the time that they
// counted. A start resumes from the saved value or a later one, so that value never goes down.
func (t *transaction) saveClocks() error {
	if _, err := t.execQuiet("UPDATE RetryClock SET saved_ms=? WHERE id=1", t.retryNow()); err != nil {
		return err
	}
	_, err := t.persistConnectorClock()
	return err
}

// SaveClocks saves both clocks when the hub stops. Without it the next start resumes them as after
// a crash, which loses the time counted since the last sweep or record.
func (s *Store) SaveClocks(ctx context.Context) error {
	return s.transact(ctx, "save_clocks", (*transaction).saveClocks)
}
