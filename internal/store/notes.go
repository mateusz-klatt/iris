package store

import (
	"context"
	"strings"
	"unicode/utf8"
)

// NoteRequest carries the fields of the note operations only. Keeping these
// separate from Request keeps note text out of ordinary call and retry records.
// Adapters attach a trusted Principal with WithAuthorization.
type NoteRequest struct {
	ExecutionID        string `json:"execution_id,omitempty"`
	Generation         int64  `json:"generation,omitempty"`
	RepositoryID       string `json:"repository_id,omitempty"`
	Task               string `json:"task,omitempty"`
	Name               string `json:"name,omitempty"`
	NoteID             string `json:"note_id,omitempty"`
	Before             string `json:"before,omitempty"`
	Stream             string `json:"stream,omitempty"`
	CreationGeneration string `json:"creation_generation,omitempty"`
	ExpectedHead       int64  `json:"expected_head,omitempty"`
	Text               string `json:"text,omitempty"`
	SourceCommit       string `json:"source_commit,omitempty"`
	ValidAt            string `json:"valid_at,omitempty"`
	RecordedAt         string `json:"recorded_at,omitempty"`
	ValidFrom          string `json:"valid_from,omitempty"`
	ValidUntil         string `json:"valid_until,omitempty"`
	Sharing            string `json:"sharing,omitempty"`
}

// Validate the transport-specific form before checking whether notes are
// enabled. Comparing with the zero value catches a field from another operation
// even when the caller uses the store directly instead of the HTTP decoder.
func (r NoteRequest) validNoteForm(kind PrincipalKind, operation string) bool {
	scope, action, _ := strings.Cut(operation, "/")
	if kind == HostPrincipal {
		if r.ExecutionID == "" || r.Generation <= 0 {
			return false
		}
		r.ExecutionID, r.Generation = "", 0
	} else if scope == "handoffs" {
		if r.RepositoryID == "" {
			return false
		}
		r.RepositoryID = ""
	}
	var name string
	switch scope {
	case "handoffs":
		name, r.Task = r.Task, ""
	case "preferences":
		name, r.Name = r.Name, ""
	default:
		return false
	}
	// Only a read finds a note by its name, and only a record gives one.
	if name != "" && (action != "read" && action != "record" || !noteNamePattern.MatchString(name)) {
		return false
	}
	switch action {
	case "list":
		r.Before = ""
	case "read":
		if (name == "") == (r.NoteID == "") {
			return false
		}
		for _, raw := range []string{r.ValidAt, r.RecordedAt} {
			if _, err := parseNoteTime(raw); err != nil {
				return false
			}
		}
		r.NoteID, r.ValidAt, r.RecordedAt = "", "", ""
	case "history":
		if r.NoteID == "" {
			return false
		}
		r.NoteID, r.Before = "", ""
	case "delete/preview":
		if r.NoteID == "" {
			return false
		}
		r.NoteID = ""
	case "record":
		if r.Stream == "" || !r.takeText() {
			return false
		}
		if name != "" && r.CreationGeneration != "" {
			r.Stream, r.CreationGeneration = "", ""
		} else if name != "" || !r.takeHead() {
			return false
		}
	case "correct":
		if r.ValidFrom == "" || !r.takeInterval() || !r.takeHead() || !r.takeText() {
			return false
		}
	case "withdraw":
		if !r.takeInterval() || !r.takeHead() {
			return false
		}
	case "delete":
		if !r.takeHead() {
			return false
		}
	default:
		return false
	}
	return r == (NoteRequest{})
}

// takeText clears the fields of a new text and tells whether they are valid.
func (r *NoteRequest) takeText() bool {
	valid := r.Text != "" && utf8.ValidString(r.Text) && (r.SourceCommit == "" || noteCommitPattern.MatchString(r.SourceCommit))
	r.Text, r.SourceCommit = "", ""
	return valid
}

// takeHead clears the fields that name a note's newest version and tells whether all of them are there.
func (r *NoteRequest) takeHead() bool {
	valid := r.Stream != "" && r.NoteID != "" && r.ExpectedHead > 0
	r.Stream, r.NoteID, r.ExpectedHead = "", "", 0
	return valid
}

// takeInterval clears the two times of a change and tells whether they are valid.
func (r *NoteRequest) takeInterval() bool {
	_, _, err := r.interval()
	r.ValidFrom, r.ValidUntil = "", ""
	return err == nil
}

// interval says when a change applies. Without a start that is from now on, and without an end for good.
func (r NoteRequest) interval() (from, until *int64, err error) {
	from, err = parseNoteTime(r.ValidFrom)
	if err == nil {
		until, err = parseNoteTime(r.ValidUntil)
	}
	return from, until, err
}

// Each check runs on one snapshot. Writes repeat the whole decision after
// queueing, including the credential, role, lease, sharing and day.
func (t *transaction) admitNote(p Principal, operation string, r NoteRequest) (noteAccess, noteWindow, error) {
	c, err := t.noteCredential(p, operation)
	if err != nil {
		return noteAccess{}, noteWindow{}, err
	}
	if !r.validNoteForm(c.kind, operation) {
		return noteAccess{}, noteWindow{}, fail("bad_request", "invalid note request")
	}
	// A note can be deleted also where notes are turned off, and while the hub waits for somebody to
	// look at its clock.
	deletion := strings.Contains(operation, "/delete")
	if !deletion && !t.s.NotesEnabled() {
		return noteAccess{}, noteWindow{}, fail("notes_off", "notes are disabled")
	}
	a, err := t.noteAccess(c, operation, r)
	if err != nil || deletion {
		return a, noteWindow{}, err
	}
	w, err := t.noteWindow()
	return a, w, err
}

// Notes never runs the coordination expiry sweep. A list or read must
// complete without waiting for the writer, including on refusal.
func (s *Store) Notes(ctx context.Context, operation string, r NoteRequest) (map[string]any, error) {
	p, _ := ctx.Value(authorizationKey{}).(Principal)
	switch operation {
	case "handoffs/sharing", "handoffs/purge/preview", "preferences/purge/preview", "handoffs/purge", "preferences/purge":
		return s.manageNoteScope(ctx, p, operation, r)
	}
	_, action, _ := strings.Cut(operation, "/")
	var out map[string]any
	var rateKey string
	err := s.readTransact(ctx, func(t *transaction) error {
		a, w, err := t.admitNote(p, operation, r)
		if err != nil {
			return err
		}
		switch action {
		case "list":
			out, err = t.listNotes(a.owner, w, a.canRecord, a.generation, r.Before)
			if err == nil && p.Kind == ConsolePrincipal && !a.owner.preferences {
				out["can_manage"], out["sharing"], out["sharing_review"] = a.canManage, a.sharing, a.sharingReview
			}
		case "read":
			out, err = t.readNote(a.owner, w, a.canRecord, r)
		case "history":
			out, err = t.noteVersions(a.owner, w, r.NoteID, r.Before)
		case "delete/preview":
			out, err = t.previewNoteDeletion(a, r.NoteID)
		default: // validNoteForm permits only record, correct, withdraw and delete besides.
			rateKey = a.rateKey
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if out != nil {
		return out, nil
	}
	if rateKey != "" {
		if err := s.noteWrites.charge(s.clock, rateKey); err != nil {
			return nil, err
		}
	}
	err = s.transact(ctx, operation, func(t *transaction) error {
		a, w, err := t.admitNote(p, operation, r)
		if err != nil {
			return err
		}
		if action != "delete" {
			out, err = t.recordNote(a, w, action, r)
			return err
		}
		generation, err := t.deleteNote(a.owner, noteMutation{stream: r.Stream, noteID: r.NoteID, expectedHead: r.ExpectedHead},
			a.author.id, t.s.clock.Now().UnixMilli())
		out = map[string]any{"stream": t.s.stream, "creation_generation": generation}
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// recordNote adds one version. Only a correction and a withdrawal can name an interval, and only a
// withdrawal has no text.
func (t *transaction) recordNote(a noteAccess, w noteWindow, action string, r NoteRequest) (map[string]any, error) {
	name := r.Task
	if a.owner.preferences {
		name = r.Name
	}
	m := noteMutation{stream: r.Stream, generation: r.CreationGeneration, name: name,
		noteID: r.NoteID, expectedHead: r.ExpectedHead}
	edit := noteEdit{sourceCommit: r.SourceCommit, author: a.author}
	if action != "withdraw" {
		edit.body = &r.Text
	}
	var result noteResult
	var err error
	edit.fromMS, edit.untilMS, err = r.interval()
	if err == nil {
		result, err = t.saveNote(a.owner, m, w, edit)
	}
	if err != nil {
		return nil, err
	}
	if t.connector != nil {
		if _, err := t.persistConnectorClock(); err != nil {
			return nil, err
		}
		// Record connector attribution without announcing an edit to the
		// global stream. Neither the key nor the content belongs in the audit.
		if _, err := t.execQuiet(`INSERT INTO ConsoleAction(actor_account_id,action,outcome,created_ms,actor_connector)
 VALUES(?,'record_handoff','accepted',?,?)`, t.connector.account.ID, t.s.clock.Now().UnixMilli(), t.connector.clientName); err != nil {
			return nil, err
		}
	}
	out := map[string]any{"stream": t.s.stream, "note_id": result.head.id,
		"head_sequence": result.head.sequence, "recorded_at": noteTime(result.head.recordedMS)}
	if result.generation != "" {
		out["creation_generation"] = result.generation
	}
	return out, nil
}
