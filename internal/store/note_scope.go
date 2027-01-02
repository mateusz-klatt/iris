package store

import (
	"context"
	"strings"
)

// The console supplies a project ID for handoffs. A preference request
// cannot name an account, even when the caller is an operator.
func (r NoteRequest) validScopeForm(operation string) bool {
	scope, action, _ := strings.Cut(operation, "/")
	want := NoteRequest{}
	if scope == "handoffs" {
		if r.RepositoryID == "" {
			return false
		}
		want.RepositoryID = r.RepositoryID
	}
	switch action {
	case "sharing":
		if r.Stream == "" || (r.Sharing != "off" && r.Sharing != "read" && r.Sharing != "update") {
			return false
		}
		want.Stream, want.Sharing = r.Stream, r.Sharing
	case "purge":
		if r.Stream == "" || r.CreationGeneration == "" {
			return false
		}
		want.Stream, want.CreationGeneration = r.Stream, r.CreationGeneration
	}
	return r == want
}

// Purge needs neither the deployment switch nor a current day. Sharing
// requires the switch, but a stalled day must not prevent revocation.
func (t *transaction) admitNoteScope(p Principal, operation string, r NoteRequest) (noteAccess, error) {
	c, err := t.noteCredential(p, operation)
	if err != nil {
		return noteAccess{}, err
	}
	if !r.validScopeForm(operation) {
		return noteAccess{}, fail("bad_request", "invalid note request")
	}
	if operation == "handoffs/sharing" && !t.s.NotesEnabled() {
		return noteAccess{}, fail("notes_off", "notes are disabled")
	}
	a, err := t.noteAccess(c, operation, r)
	if err != nil {
		return noteAccess{}, err
	}
	if operation == "handoffs/sharing" && a.sharing != r.Sharing && (a.sharing == "off" || r.Sharing == "update") {
		if _, err := t.noteWindow(); err != nil {
			return noteAccess{}, err
		}
	}
	return a, nil
}

func (s *Store) manageNoteScope(ctx context.Context, p Principal, operation string, r NoteRequest) (map[string]any, error) {
	preview := operation == "handoffs/purge/preview" || operation == "preferences/purge/preview"
	var out map[string]any
	err := s.readTransact(ctx, func(t *transaction) error {
		a, err := t.admitNoteScope(p, operation, r)
		if err != nil || !preview {
			return err
		}
		_, column := a.owner.scopeSQL()
		var count int
		if err := t.row("SELECT count(*) FROM ScopedNote WHERE "+column+"=?", a.owner.id).Scan(&count); err != nil {
			return err
		}
		out = map[string]any{"stream": s.stream, "creation_generation": a.generation, "count": count}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if preview {
		return out, nil
	}

	// Recheck the session, rights and current sharing under the lock. What
	// began as a restriction may now be an increase in access.
	err = s.transact(ctx, operation, func(t *transaction) error {
		a, err := t.admitNoteScope(p, operation, r)
		if err != nil {
			return err
		}
		if r.Stream != s.stream {
			return fail("stale_stream", "hub stream changed")
		}
		out = map[string]any{"stream": s.stream}
		if operation == "handoffs/sharing" {
			generation := id("")
			_, err := t.execQuiet(`UPDATE RepositoryNoteScope SET mcp_read=?,mcp_update=?,sharing_review=0,generation=?
 WHERE repository_id=?`, r.Sharing != "off", r.Sharing == "update", generation, a.owner.id)
			out["creation_generation"] = generation
			return err
		}
		if r.CreationGeneration != a.generation {
			return fail("stale_generation", "note scope changed")
		}
		return t.beginNotePurge(a.owner, t.console.ID)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (o noteOwner) scopeSQL() (table, column string) {
	if o.preferences {
		return "AccountNoteScope", "account_id"
	}
	return "RepositoryNoteScope", "repository_id"
}

// Audit each note once at logical deletion. The pending flag blocks all
// access until maintenance removes the last revision. Only this confirmation
// can replace an existing isolation with a purge. A restore during the drain
// will set isolation again, and completing the drain must leave it in place.
func (t *transaction) beginNotePurge(o noteOwner, actor string) error {
	nowMS, err := t.noteDeletionTime()
	if err != nil {
		return err
	}
	table, column := o.scopeSQL()
	if _, err := t.execQuiet(`INSERT INTO NoteDeletion(note_id,actor_id,deleted_ms,action)
 SELECT id,?,?,'purge' FROM ScopedNote WHERE `+column+`=?`, actor, nowMS, o.id); err != nil {
		return err
	}
	_, err = t.execQuiet("UPDATE "+table+" SET pending='purge',isolated=0,generation=? WHERE "+column+"=?", id(""), o.id)
	return err
}
