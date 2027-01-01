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
	if name != "" && !noteNamePattern.MatchString(name) {
		return false
	}
	switch action {
	case "list":
		if name != "" {
			return false
		}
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
	case "record":
		if r.Stream == "" || r.Text == "" || !utf8.ValidString(r.Text) ||
			r.SourceCommit != "" && !noteCommitPattern.MatchString(r.SourceCommit) {
			return false
		}
		r.Stream, r.Text, r.SourceCommit = "", "", ""
		if name != "" && r.CreationGeneration != "" {
			r.CreationGeneration = ""
		} else if name == "" && r.NoteID != "" && r.ExpectedHead > 0 {
			r.NoteID, r.ExpectedHead = "", 0
		} else {
			return false
		}
	default:
		return false
	}
	return r == (NoteRequest{})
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
	if !t.s.NotesEnabled() {
		return noteAccess{}, noteWindow{}, fail("notes_off", "notes are disabled")
	}
	a, err := t.noteAccess(c, operation, r)
	if err != nil {
		return noteAccess{}, noteWindow{}, err
	}
	w, err := t.noteWindow()
	return a, w, err
}

// Notes never runs the coordination expiry sweep. A list or read must
// complete without waiting for the writer, including on refusal.
func (s *Store) Notes(ctx context.Context, operation string, r NoteRequest) (map[string]any, error) {
	p, _ := ctx.Value(authorizationKey{}).(Principal)
	var out map[string]any
	var rateKey string
	err := s.readTransact(ctx, func(t *transaction) error {
		a, w, err := t.admitNote(p, operation, r)
		if err != nil {
			return err
		}
		switch operation {
		case "handoffs/record", "preferences/record":
			rateKey = a.rateKey
		case "handoffs/read", "preferences/read":
			out, err = t.readNote(a.owner, w, a.canRecord, r)
		default: // validNoteForm permits only list, read and record.
			out, err = t.listNotes(a.owner, w, a.canRecord, a.generation, r.Before)
			if err == nil && p.Kind == ConsolePrincipal && !a.owner.preferences {
				out["can_manage"], out["sharing"], out["sharing_review"] = a.canManage, a.sharing, a.sharingReview
			}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if operation != "handoffs/record" && operation != "preferences/record" {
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
		out, err = t.recordNote(a, w, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (t *transaction) recordNote(a noteAccess, w noteWindow, r NoteRequest) (map[string]any, error) {
	name := r.Task
	if a.owner.preferences {
		name = r.Name
	}
	m := noteMutation{stream: r.Stream, generation: r.CreationGeneration, name: name,
		noteID: r.NoteID, expectedHead: r.ExpectedHead}
	result, err := t.saveNote(a.owner, m, w, noteEdit{body: &r.Text, sourceCommit: r.SourceCommit, author: a.author})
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
