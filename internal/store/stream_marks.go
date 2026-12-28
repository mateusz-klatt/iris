package store

import (
	"context"
	"errors"
	"fmt"
)

// StreamRead is the read of events that an agent's stream repeats.
type StreamRead struct {
	Principal  Principal
	Execution  string
	Generation int64
}

// StreamMarks gives each stream a mark, all from one snapshot. While a mark stays the same, the
// stream's next read would be allowed as before and find nothing new. The checks and numbers are those
// of the read itself, so a new rule for that read also changes the marks. A refused read has an empty
// mark, and the next one can still be allowed: after a stall of the hub, the expiry that runs before the
// read prolongs a lease that is over in this snapshot.
func (s *Store) StreamMarks(ctx context.Context, reads []StreamRead) ([]string, error) {
	marks := make([]string, len(reads))
	err := s.readFrom(ctx, s.authDB, func(t *transaction) error {
		for i, read := range reads {
			// Authorization leaves the token's host and repositories in its transaction value.
			mark, err := (&transaction{conn: t.conn, ctx: t.ctx, s: s}).streamMark(read)
			if err != nil {
				return err
			}
			marks[i] = mark
		}
		return nil
	})
	return marks, err
}

func (t *transaction) streamMark(read StreamRead) (string, error) {
	var e execution
	var high int64
	err := t.authorize(read.Principal, "events", Request{ExecutionID: read.Execution, Generation: read.Generation})
	if err == nil {
		e, err = t.live(read.Execution, read.Generation)
	}
	if err == nil {
		// Events that retention deletes are of no concern: a sleeping stream has read them.
		high, _, err = t.eventMarks(e.AgentID)
	}
	var refused *Error
	if errors.As(err, &refused) {
		return "", nil
	}
	return fmt.Sprintf("%s %d", e.AgentID, high), err
}
