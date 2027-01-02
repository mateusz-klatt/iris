package store

import (
	"database/sql"
	"errors"
	"regexp"
	"unicode/utf8"
)

// A noteOwner comes from the caller's current authorization in this
// transaction. Preferences always use the authenticated account ID.
type noteOwner struct {
	id          string
	preferences bool
}

type noteMutation struct {
	stream, generation string
	name, noteID       string // name for a create, immutable ID otherwise
	expectedHead       int64
}

type noteResult struct {
	head       noteHead
	generation string
}

var (
	noteNamePattern   = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)
	noteCommitPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

func (o noteOwner) limits() (names, bytes int) {
	if o.preferences {
		return 16, 1024
	}
	return 64, 4096
}

func noteTooLarge(limit string, n int) error {
	return &Error{"too_large", "note limit exceeded", map[string]any{"limit": limit, "max": n}}
}

// Recheck the scope before any object lookup. These gates also apply to
// deletion even when ordinary edits are turned off or the day is stalled.
func (t *transaction) noteMutationScope(o noteOwner, stream string) (string, error) {
	generation, err := t.noteScopeGeneration(o, false)
	if err != nil {
		return "", err
	}
	if stream != t.s.stream {
		return "", fail("stale_stream", "hub stream changed")
	}
	return generation, nil
}

// Only an authorized whole-scope purge can pass isolation. A pending
// drain excludes even a repeat confirmation, including after a restore.
func (t *transaction) noteScopeGeneration(o noteOwner, purge bool) (string, error) {
	q := "SELECT generation,isolated,pending FROM RepositoryNoteScope WHERE repository_id=?"
	if o.preferences {
		q = "SELECT generation,isolated,pending FROM AccountNoteScope WHERE account_id=?"
	}
	var generation, pending string
	var isolated bool
	if err := t.row(q, o.id).Scan(&generation, &isolated, &pending); err != nil {
		return "", missing(err, "note scope not found")
	}
	if pending != "" || isolated && !purge {
		reason := pending
		switch pending {
		case "retire":
			reason = "retirement"
		case "":
			reason = "isolated"
		}
		return "", &Error{"scope_closed", "note scope is closed", map[string]any{"reason": reason}}
	}
	return generation, nil
}

// Use one of the scope indexes for the key. Even a known ID must be looked
// up in the requested scope, including when both projects are readable.
func (t *transaction) scopedNoteHead(o noteOwner, noteID, name string) (noteHead, error) {
	n, err := t.namedNote(o, noteID, name)
	return n.noteHead, err
}

func (t *transaction) rotateNoteGeneration(o noteOwner) (string, error) {
	q := "UPDATE RepositoryNoteScope SET generation=? WHERE repository_id=?"
	if o.preferences {
		q = "UPDATE AccountNoteScope SET generation=? WHERE account_id=?"
	}
	generation := id("")
	_, err := t.execQuiet(q, generation, o.id)
	return generation, err
}

// allocateNote and the first append share a transaction. The new head is
// unreachable by readers until the revision and the next generation commit.
func (t *transaction) allocateNote(o noteOwner, name string, w noteWindow) (noteHead, error) {
	var repository, account *string
	repository = &o.id
	kind := "handoff"
	q := "SELECT count(*) FROM ScopedNote WHERE repository_id=? AND kind='handoff'"
	if o.preferences {
		repository, account = nil, &o.id
		kind = "preference"
		q = "SELECT count(*) FROM ScopedNote WHERE account_id=? AND kind='preference'"
	}
	var count int
	if err := t.row(q, o.id).Scan(&count); err != nil {
		return noteHead{}, err
	}
	if n, _ := o.limits(); count >= n {
		return noteHead{}, noteTooLarge("note_count_limit", n)
	}
	h := noteHead{id: id("nt_"), floorMS: w.cutoffMS, recordedMS: w.observedMS}
	_, err := t.execQuiet(`INSERT INTO ScopedNote(id,repository_id,account_id,kind,name,head_sequence,last_recorded_ms,floor_ms)
 VALUES(?,?,?,?,?,1,?,?)`, h.id, repository, account, kind, name, h.recordedMS, h.floorMS)
	return h, err
}

// saveNote is private to the writer. Authorization, allowed operation and
// clock checks precede it. A withdrawal has nil body and keeps its key.
func (t *transaction) saveNote(o noteOwner, m noteMutation, w noteWindow, edit noteEdit) (noteResult, error) {
	create := m.name != ""
	if create && (!noteNamePattern.MatchString(m.name) || m.generation == "" || m.noteID != "" || m.expectedHead != 0 || edit.body == nil || edit.fromMS != nil || edit.untilMS != nil) ||
		!create && (m.noteID == "" || m.expectedHead <= 0 || m.generation != "") ||
		edit.sourceCommit != "" && !noteCommitPattern.MatchString(edit.sourceCommit) ||
		edit.body != nil && (*edit.body == "" || !utf8.ValidString(*edit.body)) {
		return noteResult{}, fail("bad_request", "invalid note fields")
	}
	current, err := t.noteMutationScope(o, m.stream)
	if err != nil {
		return noteResult{}, err
	}
	head, err := t.scopedNoteHead(o, m.noteID, m.name)
	if create {
		if err == nil {
			return noteResult{}, head.conflict()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return noteResult{}, err
		}
		if current != m.generation {
			return noteResult{}, fail("stale_generation", "note scope changed")
		}
	} else {
		if err != nil {
			return noteResult{}, missing(err, "note not found")
		}
		if head.sequence != m.expectedHead {
			return noteResult{}, head.conflict()
		}
	}
	if _, n := o.limits(); edit.body != nil && len(*edit.body) > n {
		return noteResult{}, noteTooLarge("note_text_limit", n)
	}
	var result noteResult
	if create {
		head, err = t.allocateNote(o, m.name, w)
		if err != nil {
			return noteResult{}, err
		}
		result.generation, err = t.rotateNoteGeneration(o)
		if err != nil {
			return noteResult{}, err
		}
	}
	history, err := t.noteHistory(head, w)
	if err != nil {
		return noteResult{}, err
	}
	result.head, err = t.appendNoteRevision(history, edit)
	if err != nil {
		return noteResult{}, err
	}
	return result, nil
}

// previewNoteDeletion returns what a deletion has to name. It works also while
// notes are turned off, so it shows neither the note's name nor its text.
func (t *transaction) previewNoteDeletion(a noteAccess, noteID string) (map[string]any, error) {
	head, err := t.scopedNoteHead(a.owner, noteID, "")
	if err != nil {
		return nil, missing(err, "note not found")
	}
	return map[string]any{"stream": t.s.stream, "creation_generation": a.generation,
		"note_id": head.id, "head_sequence": head.sequence}, nil
}

// Use the same clock as audit expiry, without advancing it or blocking
// deletion during recovery. If a later day awaits confirmation, a corrected
// wall clock must not inherit that jump.
func (t *transaction) noteDeletionTime() (int64, error) {
	p, err := t.notePolicy()
	if err != nil {
		return 0, err
	}
	wall, observed := t.s.inspectNoteClock(p.dayMS)
	if observed >= p.dayMS+noteDayMS {
		return max(wall, p.dayMS), nil
	}
	return observed, nil
}

// Delete directly by stable ID after an authorized confirmation. The audit
// entry carries no key, content, source or author display string.
func (t *transaction) deleteNote(o noteOwner, m noteMutation, actor string) (string, error) {
	if m.noteID == "" || m.expectedHead <= 0 || m.name != "" || m.generation != "" {
		return "", fail("bad_request", "invalid deletion confirmation")
	}
	if _, err := t.noteMutationScope(o, m.stream); err != nil {
		return "", err
	}
	h, err := t.scopedNoteHead(o, m.noteID, "")
	if err != nil {
		return "", missing(err, "note not found")
	}
	if h.sequence != m.expectedHead {
		return "", h.conflict()
	}
	nowMS, err := t.noteDeletionTime()
	if err != nil {
		return "", err
	}
	if _, err := t.execQuiet("INSERT INTO NoteDeletion(note_id,actor_id,deleted_ms,action) VALUES(?,?,?,'delete')", h.id, actor, nowMS); err != nil {
		return "", err
	}
	if _, err := t.execQuiet("DELETE FROM ScopedNote WHERE id=?", h.id); err != nil {
		return "", err
	}
	return t.rotateNoteGeneration(o)
}
