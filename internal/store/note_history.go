package store

import (
	"time"

	"github.com/mateusz-klatt/iris/internal/notehistory"
)

// The caller checks access and the deployment clock in this transaction.
// The history layer only receives an already selected note and the policy
// from that same snapshot. No time, actor or scope comes from note text.
type noteWindow struct {
	observedMS, cutoffMS, countGeneration int64
	limit                                 int
}

type noteHead struct {
	id                            string
	sequence, recordedMS, floorMS int64
}

type noteHistory struct {
	head      noteHead
	window    noteWindow
	nowMS     int64
	revisions []notehistory.Revision // newest first, metadata only
}

// A claimed source is distinct from the authenticated author. Neither the
// credential reference nor the execution handle belongs in the response.
type noteAuthor struct {
	kind, id, display                       string
	agentID, executionID, client, connector string
}

type noteEdit struct {
	fromMS, untilMS *int64
	body            *string // nil withdraws
	sourceCommit    string
	author          noteAuthor
}

func (h noteHead) conflict() error {
	return &Error{"conflict", "the note has changed", map[string]any{"note_id": h.id, "head_sequence": h.sequence}}
}

func noteTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func expiredNoteHistory(floor int64) error {
	return &Error{"history_expired", "earlier history is unavailable", map[string]any{"earliest": noteTime(floor)}}
}

// A policy tightening applies before the physical sweep reaches this note.
// Read all retained metadata, since even a very old row may win at the floor.
func (t *transaction) noteHistory(head noteHead, window noteWindow) (noteHistory, error) {
	// A sweep can skip an isolated note. The uncorrelated subquery finds
	// the tightest limit since its last compaction once for this note.
	// Apply it only to the existing rows. A new edit uses the live limit.
	limit := window.limit
	rows, err := t.rows(`SELECT sequence,recorded_ms,valid_from_ms,valid_until_ms,
 (SELECT COALESCE(MIN(recent_limit),?2) FROM NoteCountLimit
  WHERE count_generation>(SELECT count_generation FROM ScopedNote WHERE id=?1))
 FROM NoteRevision WHERE note_id=?1 ORDER BY sequence DESC`, head.id, window.limit)
	if err != nil {
		return noteHistory{}, err
	}
	defer func() { _ = rows.Close() }()
	var revisions []notehistory.Revision
	for rows.Next() {
		var r notehistory.Revision
		rows.Scan(&r.Sequence, &r.RecordedMS, &r.ValidFromMS, &r.ValidUntilMS, &limit)
		revisions = append(revisions, r)
	}
	if err := rows.Err(); err != nil {
		return noteHistory{}, err
	}
	head.floorMS = notehistory.Floor(revisions, head.floorMS, window.cutoffMS, min(limit, window.limit))
	now := notehistory.EffectiveNow(window.observedMS, head.floorMS, head.recordedMS)
	return noteHistory{head, window, now, revisions}, nil
}

type noteSelection struct {
	validMS, recordedMS int64
	revision            notehistory.Revision
	found               bool
}

func (h noteHistory) selectAt(valid, recorded *int64) (noteSelection, error) {
	q := noteSelection{validMS: h.nowMS, recordedMS: h.nowMS}
	if valid != nil {
		q.validMS = *valid
	}
	if recorded != nil {
		q.recordedMS = *recorded
	}
	if max(q.validMS, q.recordedMS) > h.nowMS {
		return noteSelection{}, fail("bad_request", "note time is in the future")
	}
	if min(q.validMS, q.recordedMS) < h.head.floorMS {
		return noteSelection{}, expiredNoteHistory(h.head.floorMS)
	}
	q.revision, q.found = notehistory.Select(h.revisions, q.validMS, q.recordedMS)
	return q, nil
}

// saveNote has checked the head, scope, quota and author under the writer
// lock. Include the proposed revision in the count limit. A rejected
// correction leaves even the durable floor unchanged.
func (t *transaction) appendNoteRevision(h noteHistory, edit noteEdit) (noteHead, error) {
	start := h.nowMS
	if edit.fromMS != nil {
		start = *edit.fromMS
	}
	if start > h.nowMS || (edit.untilMS != nil && (*edit.untilMS <= start || *edit.untilMS > h.nowMS)) {
		return noteHead{}, fail("bad_request", "invalid note interval")
	}
	r := notehistory.Revision{Sequence: h.head.sequence + 1, RecordedMS: h.nowMS, ValidFromMS: start, ValidUntilMS: edit.untilMS}
	h.revisions = append([]notehistory.Revision{r}, h.revisions...)
	floor := notehistory.Floor(h.revisions, h.head.floorMS, h.window.cutoffMS, h.window.limit)
	if start < floor {
		return noteHead{}, expiredNoteHistory(floor)
	}
	h.head.sequence, h.head.recordedMS, h.head.floorMS = r.Sequence, r.RecordedMS, floor
	a := edit.author
	if _, err := t.execQuiet(`INSERT INTO NoteRevision(note_id,sequence,recorded_ms,valid_from_ms,valid_until_ms,body,
 author_kind,author_id,author_display,agent_id,execution_id,client,connector_name,source_commit)
 VALUES(?,?,?,?,?,?,?,?,?,nullif(?,''),nullif(?,''),nullif(?,''),nullif(?,''),nullif(?,''))`,
		h.head.id, r.Sequence, r.RecordedMS, start, r.ValidUntilMS, edit.body, a.kind, a.id, a.display,
		a.agentID, a.executionID, a.client, a.connector, edit.sourceCommit); err != nil {
		return noteHead{}, err
	}
	if err := t.compactNote(h); err != nil {
		return noteHead{}, err
	}
	return h.head, nil
}

// compactNote rewrites metadata, never a revision. The head can point past
// every surviving row. next_cleanup_ms is the next recorded instant for the
// durable age cutoff to reach, independent of changes to the age limit.
func (t *transaction) compactNote(h noteHistory) error {
	kept := notehistory.Retain(h.revisions, h.head.floorMS)
	var boundary int64
	var next *int64
	for _, r := range kept {
		if r.RecordedMS <= h.head.floorMS {
			boundary = r.Sequence
		} else {
			next = &r.RecordedMS
		}
	}
	if len(kept) < len(h.revisions) {
		if _, err := t.execQuiet(`DELETE FROM NoteRevision WHERE note_id=? AND recorded_ms<=? AND sequence<>?`, h.head.id, h.head.floorMS, boundary); err != nil {
			return err
		}
	}
	_, err := t.execQuiet(`UPDATE ScopedNote SET head_sequence=?,last_recorded_ms=?,floor_ms=?,next_cleanup_ms=?,count_generation=? WHERE id=?`,
		h.head.sequence, h.head.recordedMS, h.head.floorMS, next, h.window.countGeneration, h.head.id)
	return err
}
