package store

import (
	"database/sql"
	"errors"
)

// A stale generation remains outstanding while its scope is isolated or
// draining. Filter it before LIMIT so it cannot starve the other scopes.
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
		if err != nil || head.id != "" {
			return noteCompaction{head: head}, err
		}
		var complete bool
		if err := t.row(`SELECT NOT EXISTS(SELECT 1 FROM ScopedNote WHERE count_generation<?)`,
			w.countGeneration).Scan(&complete); err != nil || complete {
			return noteCompaction{completeCount: complete}, err
		}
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

// Empty retirements remain pending for the repository or account lifecycle
// finalizer. Purges must also be selected when already empty so they reopen.
// Isolation cannot stop a drain that was committed before a restore.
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
	}
	return err == nil, err
}
