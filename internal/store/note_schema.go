package store

import (
	_ "embed"
	"time"
)

const noteSchemaVersion = 55

//go:embed migrations/055.sql
var noteSchema string

const firstNotePolicySQL = `INSERT OR IGNORE INTO NotePolicy(id,committed_day_ms,age_cutoff_ms) VALUES(1,?,?)`

func (t *transaction) createNoteSchema(now time.Time) error {
	if _, err := t.execQuiet(noteSchema); err != nil {
		return err
	}
	// A missing binding is safe to initialize only for a new policy. A
	// previous policy can survive a schema rewind. Leave its binding alone.
	if _, err := t.execQuiet(`INSERT INTO NoteStream(id,stream_id)
 SELECT id,stream_id FROM Meta WHERE NOT EXISTS (SELECT 1 FROM NotePolicy)`); err != nil {
		return err
	}
	day := now.UTC().Truncate(24 * time.Hour)
	_, err := t.execQuiet(firstNotePolicySQL, day.UnixMilli(), day.AddDate(0, 0, -30).UnixMilli())
	return err
}

// reconcileNoteStream runs after startup decides the stream, even with notes
// disabled. An older hub can consume a restore marker without isolating notes.
// Never rebind the scopes until isolation and the clock pause have succeeded.
func (t *transaction) reconcileNoteStream(restored bool) error {
	var matches bool
	if err := t.row(`SELECT EXISTS(SELECT 1 FROM NoteStream n JOIN Meta m
 ON n.id=m.id AND n.stream_id=m.stream_id WHERE n.id=1) FROM NotePolicy WHERE id=1`).Scan(&matches); err != nil {
		return err
	}
	if matches && !restored {
		return nil
	}
	for _, q := range []string{
		`UPDATE NotePolicy SET recovery_pending=1 WHERE id=1`,
		`UPDATE RepositoryNoteScope SET isolated=1,mcp_read=0,mcp_update=0,sharing_review=1,generation=lower(hex(randomblob(16)))`,
		`UPDATE AccountNoteScope SET isolated=1,generation=lower(hex(randomblob(16)))`,
		`INSERT OR REPLACE INTO NoteStream SELECT id,stream_id FROM Meta WHERE id=1`,
	} {
		if _, err := t.execQuiet(q); err != nil {
			return err
		}
	}
	return nil
}
