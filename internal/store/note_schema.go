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
// disabled. An older hub can consume a restore marker or merge projects
// without turning off sharing, even on an otherwise unchanged stream.
// Only an older epoch on the same stream identifies a missed boot without a
// restore. Review sharing in that case, preserving any existing isolation.
func (t *transaction) reconcileNoteStream(restored bool) error {
	var matches, older bool
	if err := t.row(`SELECT coalesce(f.boot_epoch=m.boot_epoch,0),
 coalesce(f.boot_epoch>=0 AND f.boot_epoch<m.boot_epoch,0)
 FROM NotePolicy p JOIN Meta m USING(id)
 LEFT JOIN NoteStream n ON n.id=m.id AND n.stream_id=m.stream_id
 LEFT JOIN FeatureEpoch f ON n.id IS NOT NULL AND f.feature='notes'
 WHERE p.id=1`).Scan(&matches, &older); err != nil {
		return err
	}
	// Startup advances Meta once later in this same transaction. An aborted
	// start cannot leave this stamp ahead of the actual boot epoch.
	if _, err := t.execQuiet(`INSERT OR REPLACE INTO FeatureEpoch(feature,boot_epoch)
 SELECT 'notes',boot_epoch+1 FROM Meta WHERE id=1`); err != nil {
		return err
	}
	if matches && !restored {
		return nil
	}
	isolate := restored || !older
	for _, q := range []string{
		`UPDATE NotePolicy SET recovery_pending=1 WHERE id=1 AND ?`,
		`UPDATE RepositoryNoteScope SET isolated=isolated OR ?,mcp_read=0,mcp_update=0,sharing_review=1,generation=lower(hex(randomblob(16)))`,
		`UPDATE AccountNoteScope SET isolated=isolated OR ?,generation=lower(hex(randomblob(16)))`,
		`INSERT OR REPLACE INTO NoteStream SELECT id,stream_id FROM Meta WHERE id=1 AND ?`,
	} {
		if _, err := t.execQuiet(q, isolate); err != nil {
			return err
		}
	}
	return nil
}
