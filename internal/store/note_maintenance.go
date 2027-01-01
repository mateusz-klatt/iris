package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"
)

// Isolated scopes wait for recovery, and draining scopes are logically
// deleted. Filter them before LIMIT so they cannot hold a sweep open.
const noteCompactionCandidate = `SELECT n.id,n.head_sequence,n.last_recorded_ms,n.floor_ms
 FROM ScopedNote n
 LEFT JOIN RepositoryNoteScope r ON r.repository_id=n.repository_id
 LEFT JOIN AccountNoteScope a ON a.account_id=n.account_id
 WHERE COALESCE(r.isolated,a.isolated,1)=0 AND COALESCE(r.pending,a.pending,'purge')='' AND `

type noteCompaction struct {
	head          noteHead
	completeCount bool
}

func scanCompactionHead(row *sql.Row) (noteHead, error) {
	var head noteHead
	err := row.Scan(&head.id, &head.sequence, &head.recordedMS, &head.floorMS)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return head, err
}

// nextNoteCompaction can also run in a read snapshot to avoid waking the
// writer when idle. The writer must select again with its own current policy.
func (t *transaction) nextNoteCompaction(w noteWindow, countPending bool) (noteCompaction, error) {
	if countPending {
		head, err := scanCompactionHead(t.row(noteCompactionCandidate+
			`n.count_generation<? ORDER BY n.count_generation,n.id LIMIT 1`, w.countGeneration))
		// Recovery must apply any deferred count floor before reopening an
		// isolated scope. The global sweep only covers accessible notes.
		return noteCompaction{head: head, completeCount: err == nil && head.id == ""}, err
	}
	// The cleanup marker is the oldest retained recorded time above the
	// note's floor. Compare it to the durable cutoff, not the wall clock.
	head, err := scanCompactionHead(t.row(noteCompactionCandidate+
		`n.next_cleanup_ms<=? ORDER BY n.next_cleanup_ms,n.id LIMIT 1`, w.cutoffMS))
	return noteCompaction{head: head}, err
}

// compactNextNote uses policy read in this writer transaction. Each pass
// prunes at most one note or records durable completion of a count sweep.
func (t *transaction) compactNextNote(w noteWindow, countPending bool) (bool, error) {
	work, err := t.nextNoteCompaction(w, countPending)
	if err != nil {
		return false, err
	}
	if work.completeCount {
		_, err := t.execQuiet(`UPDATE NotePolicy SET count_pending=0 WHERE id=1 AND count_pending=1 AND count_generation=?`, w.countGeneration)
		return err == nil, err
	}
	if work.head.id == "" {
		return false, nil
	}
	history, err := t.noteHistory(work.head, w)
	if err != nil {
		return false, err
	}
	err = t.compactNote(history)
	return err == nil, err
}

// A repository retirement normally ends with the transaction deleting its
// last handoff. If an older hub used the repository in between, an empty
// retirement may remain for explicit forget. Selecting it again could block
// other drains. An empty purge still needs to reopen, and isolation cannot
// stop a drain that was committed before a restore.
const nextNoteDrainSQL = `SELECT repository_id,0,pending FROM RepositoryNoteScope s
 WHERE pending<>'' AND (pending='purge' OR EXISTS(SELECT 1 FROM ScopedNote WHERE repository_id=s.repository_id))
 UNION ALL
 SELECT account_id,1,pending FROM AccountNoteScope s
 WHERE pending<>'' AND (pending='purge' OR EXISTS(SELECT 1 FROM ScopedNote WHERE account_id=s.account_id))
 ORDER BY 1,2 LIMIT 1`

type noteDrain struct {
	owner   noteOwner
	pending string
}

func (t *transaction) nextNoteDrain() (noteDrain, error) {
	var drain noteDrain
	err := t.row(nextNoteDrainSQL).Scan(&drain.owner.id, &drain.owner.preferences, &drain.pending)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return drain, err
}

// drainNextNote removes at most one note and its revisions. The audit was
// fixed when the scope became pending, so a resumed drain never changes it.
func (t *transaction) drainNextNote() (bool, error) {
	drain, err := t.nextNoteDrain()
	if err != nil || drain.owner.id == "" {
		return false, err
	}
	table, ownerColumn := "RepositoryNoteScope", "repository_id"
	if drain.owner.preferences {
		table, ownerColumn = "AccountNoteScope", "account_id"
	}
	if _, err := t.execQuiet(`DELETE FROM ScopedNote WHERE id=(
 SELECT id FROM ScopedNote WHERE `+ownerColumn+`=? ORDER BY kind,name LIMIT 1)`, drain.owner.id); err != nil {
		return false, err
	}
	if drain.pending == "purge" {
		_, err = t.execQuiet(`UPDATE `+table+` SET pending='',generation=? WHERE `+ownerColumn+`=? AND pending='purge'
 AND NOT EXISTS(SELECT 1 FROM ScopedNote WHERE `+ownerColumn+`=?)`,
			id(""), drain.owner.id, drain.owner.id)
	} else if !drain.owner.preferences {
		err = t.finishNoteRetirement(drain.owner.id)
	}
	return err == nil, err
}

type noteDayConfirmation struct {
	stream                       string
	previousDayMS, observedDayMS int64
}

type noteDayJump struct{ previousDayMS, observedDayMS int64 }

func (e *noteDayJump) Error() string {
	return fmt.Sprintf("note day %s follows committed day %s by more than the retention limit; confirmation required",
		time.UnixMilli(e.observedDayMS).UTC().Format(time.DateOnly), time.UnixMilli(e.previousDayMS).UTC().Format(time.DateOnly))
}

// A read can detect a proposed day without queuing a writer. The writer
// observes again and checks the same three values for an operator request.
func (t *transaction) noteDayTarget(p notePolicy, confirmation *noteDayConfirmation) (int64, bool, error) {
	if confirmation != nil && confirmation.stream != t.s.stream {
		return 0, false, fail("stale_stream", "hub stream changed")
	}
	if p.recoveryPending {
		if confirmation != nil {
			return 0, false, &Error{"conflict", "note policy is awaiting recovery", map[string]any{"reason": "recovery_pending"}}
		}
		return 0, false, nil
	}
	var now, wall int64
	if confirmation == nil {
		now = t.s.noteNow(p.dayMS)
	} else {
		wall, now = t.s.inspectNoteClock(p.dayMS)
	}
	day := time.UnixMilli(now).UTC().Truncate(24 * time.Hour).UnixMilli()
	guarded := day-p.dayMS > int64(p.Days)*noteDayMS
	// An observed jump survives a wall-clock correction in this process.
	// An owner may confirm it only while the actual clock is on that day.
	if confirmation != nil && (confirmation.previousDayMS != p.dayMS || confirmation.observedDayMS != day || wall < day || !guarded) {
		return 0, false, &Error{"conflict", "note day changed", map[string]any{"reason": "day_changed"}}
	}
	if day <= p.dayMS {
		return 0, false, nil
	}
	if guarded && confirmation == nil {
		return 0, false, &noteDayJump{p.dayMS, day}
	}
	return day, true, nil
}

// advanceNoteDay is also used after caller authorization in the operator
// transaction. A refused confirmation writes nothing and clears no recovery.
func (t *transaction) advanceNoteDay(confirmation *noteDayConfirmation) (bool, error) {
	p, err := t.notePolicy()
	if err != nil {
		return false, err
	}
	day, advance, err := t.noteDayTarget(p, confirmation)
	if err != nil || !advance {
		return false, err
	}
	cutoff := max(p.cutoffMS, day-int64(p.Days)*noteDayMS)
	_, err = t.execQuiet(`UPDATE NotePolicy SET committed_day_ms=?,age_cutoff_ms=? WHERE id=1`, day, cutoff)
	return err == nil, err
}

func (s *Store) advanceNotesAutomatically(ctx context.Context) error {
	var advance bool
	err := s.readTransact(ctx, func(t *transaction) error {
		p, err := t.notePolicy()
		if err == nil {
			_, advance, err = t.noteDayTarget(p, nil)
		}
		return err
	})
	if err != nil || !advance {
		return err
	}
	return s.transact(ctx, "notes_advance_day", func(t *transaction) error {
		_, err := t.advanceNoteDay(nil)
		return err
	})
}

func (p notePolicy) cleanupWindow() noteWindow {
	return noteWindow{observedMS: p.dayMS, cutoffMS: p.cutoffMS, countGeneration: p.countGeneration, limit: p.Versions}
}

func (s *Store) noteMaintenancePending(ctx context.Context) (bool, error) {
	var pending bool
	err := s.readTransact(ctx, func(t *transaction) error {
		drain, err := t.nextNoteDrain()
		if err != nil || drain.owner.id != "" {
			pending = drain.owner.id != ""
			return err
		}
		policy, err := t.notePolicy()
		if err != nil {
			return err
		}
		work, err := t.nextNoteCompaction(policy.cleanupWindow(), policy.countPending)
		pending = work.head.id != "" || work.completeCount
		return err
	})
	return pending, err
}

// Each writer turn completes one bounded action. Yield between actions and
// leave a backlog for the next tick rather than monopolizing the writer.
const noteMaintenanceBatch = 16

func (s *Store) sweepNotes(ctx context.Context) (draining bool, err error) {
	for i := 0; i < noteMaintenanceBatch; i++ {
		pending, err := s.noteMaintenancePending(ctx)
		if err != nil || !pending {
			return false, err
		}
		var changed bool
		err = s.transact(ctx, "notes_maintenance", func(t *transaction) error {
			var err error
			changed, err = t.drainNextNote()
			if err != nil || changed {
				return err
			}
			policy, err := t.notePolicy()
			if err != nil {
				return err
			}
			changed, err = t.compactNextNote(policy.cleanupWindow(), policy.countPending)
			return err
		})
		if err != nil || !changed {
			return false, err
		}
	}
	err = s.readTransact(ctx, func(t *transaction) error {
		drain, err := t.nextNoteDrain()
		draining = drain.owner.id != ""
		return err
	})
	return draining, err
}

const noteAuditBatch = 64

func (t *transaction) noteAuditCutoff() (int64, bool, error) {
	policy, err := t.notePolicy()
	if err != nil || policy.recoveryPending {
		return 0, false, err
	}
	now := t.s.noteNow(policy.dayMS)
	return now - 30*noteDayMS, now < policy.dayMS+noteDayMS, nil
}

// The content-free deletion audit has its own 30-day lifetime. Pause while
// the clock is awaiting maintenance or verified recovery, and recheck in
// the writer before deleting a bounded batch.
func (s *Store) expireNoteAudit(ctx context.Context) error {
	var due bool
	err := s.readTransact(ctx, func(t *transaction) error {
		cutoff, valid, err := t.noteAuditCutoff()
		if err != nil || !valid {
			return err
		}
		return t.row(`SELECT EXISTS(SELECT 1 FROM NoteDeletion WHERE deleted_ms<=?)`, cutoff).Scan(&due)
	})
	if err != nil || !due {
		return err
	}
	return s.transact(ctx, "notes_expire_audit", func(t *transaction) error {
		cutoff, valid, err := t.noteAuditCutoff()
		if err != nil || !valid {
			return err
		}
		_, err = t.execQuiet(`DELETE FROM NoteDeletion WHERE rowid IN (
 SELECT rowid FROM NoteDeletion WHERE deleted_ms<=? ORDER BY deleted_ms,rowid LIMIT ?)`, cutoff, noteAuditBatch)
		return err
	})
}

type noteDayDiagnostic struct {
	jump noteDayJump
	at   time.Time
}

func (d *noteDayDiagnostic) shouldLog(now time.Time, err error) bool {
	jump, ok := err.(*noteDayJump)
	if !ok {
		return true
	}
	if d.jump == *jump && now.Sub(d.at) < time.Hour {
		return false
	}
	d.jump, d.at = *jump, now
	return true
}

// RunNoteMaintenance checks at startup and on UTC minute boundaries,
// including midnight. A failed operation is retried no sooner than a minute
// later. A pending drain resumes after a shorter pause between bursts.
// Turning off note reads and edits does not stop retention or a drain.
func (s *Store) RunNoteMaintenance(ctx context.Context, interval time.Duration, log io.Writer) {
	nextDay := time.Now()
	nextCleanup := nextDay
	var diagnostic noteDayDiagnostic
	for ctx.Err() == nil {
		now := time.Now()
		if !now.Before(nextDay) {
			// Use the wall clock to align to the UTC boundary, while keeping
			// the deadline monotonic if the wall clock is later corrected.
			nextDay = now.Add(interval - now.Sub(now.Truncate(interval)))
			if err := s.advanceNotesAutomatically(ctx); err != nil && ctx.Err() == nil {
				now = time.Now()
				if diagnostic.shouldLog(now, err) {
					_, _ = fmt.Fprintf(log, "iris: note day maintenance: %v\n", err)
				}
				nextDay = now.Add(interval)
			}
		}
		// A sweep carried across midnight must leave an overdue day check
		// runnable immediately, regardless of the cleanup retry time.
		now = time.Now()
		if !now.Before(nextCleanup) && now.Before(nextDay) && ctx.Err() == nil {
			draining, err := s.sweepNotes(ctx)
			delay := interval
			if draining && err == nil {
				delay = time.Second
			} else {
				err = errors.Join(err, s.expireNoteAudit(ctx))
			}
			nextCleanup = time.Now().Add(delay)
			if err != nil && ctx.Err() == nil {
				_, _ = fmt.Fprintf(log, "iris: note cleanup failed: %v\n", err)
			}
		}
		timer := time.NewTimer(min(time.Until(nextDay), time.Until(nextCleanup)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
