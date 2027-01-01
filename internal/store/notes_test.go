package store

import (
	"errors"
	"testing"
)

// Even a credential accepted for ordinary coordination must not expose the new
// storage. An unavailable feature cannot echo the requested key or body.
func TestNotesOff(t *testing.T) {
	s, _, _ := testStore(t)
	ctx := WithAuthorization(t.Context(), Principal{Kind: OwnerPrincipal})
	for _, op := range []string{"handoffs/list", "handoffs/read", "handoffs/record", "preferences/read", "preferences/record"} {
		out, err := s.Notes(ctx, op, NoteRequest{Task: "private-name", Text: "private-body"})
		var e *Error
		if out != nil || !errors.As(err, &e) || e.Code != "notes_off" || e.Message != "notes are disabled" {
			t.Fatalf("%s: got %v, %v", op, out, err)
		}
		if details, ok := e.Details.(map[string]any); !ok || len(details) != 0 {
			t.Fatalf("%s: unexpected error details", op)
		}
	}
	if count(t, s, "SELECT count(*) FROM ScopedNote") != 0 {
		t.Fatal("disabled request wrote a note")
	}
}
