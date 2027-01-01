package store

import "context"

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

// Notes is the boundary for handoffs and preferences. Storage migration alone
// grants no access. Keep content unavailable until the access checks are in place.
func (s *Store) Notes(ctx context.Context, operation string, r NoteRequest) (map[string]any, error) {
	return nil, fail("notes_off", "notes are disabled")
}
