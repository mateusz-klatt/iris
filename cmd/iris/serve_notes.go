package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"

	"github.com/mateusz-klatt/iris/internal/store"
)

// noteFlags are the switches of iris serve for handoffs and preferences (ADR 057).
type noteFlags struct {
	on bool
	// wish holds what the operator asks for. 0 keeps the stored value.
	wish store.NoteLimits
}

func newNoteFlags(flags *flag.FlagSet) *noteFlags {
	n := &noteFlags{}
	flags.BoolVar(&n.on, "notes", false, "let agents and people keep handoffs of projects, and people their preferences (ADR 057)")
	flags.Func("notes-days", "`days` that the history of a note goes back, 1 to 30 (needs --notes; default: what the hub has stored, 30 at first)", noteLimit(&n.wish.Days, 30))
	flags.Func("notes-versions", "recent `versions` kept of each note, 1 to 100 (needs --notes; default: what the hub has stored, 100 at first)", noteLimit(&n.wish.Versions, 100))
	return n
}

// noteLimit parses a limit from 1 to most.
func noteLimit(value *int, most int) func(string) error {
	return func(given string) error {
		n, err := strconv.Atoi(given)
		if err != nil || n < 1 || n > most {
			return fmt.Errorf("it has to be a whole number from 1 to %d", most)
		}
		*value = n
		return nil
	}
}

// validate refuses a limit without the feature, before the hub creates any state.
func (n *noteFlags) validate() error {
	if n.on {
		return nil
	}
	if n.wish.Days != 0 {
		return errors.New("--notes-days needs --notes")
	}
	if n.wish.Versions != 0 {
		return errors.New("--notes-versions needs --notes")
	}
	return nil
}

// enable turns notes on for this run of the hub. The two limits are a wish and the stored policy
// decides. Another number of versions has to wait for the cleanup of the last change, and both limits
// for the recovery after a restore. The hub says so and starts.
func (n *noteFlags) enable(ctx context.Context, s *store.Store, log io.Writer) error {
	if !n.on {
		return nil
	}
	kept, err := s.EnableNotes(ctx, n.wish)
	if err != nil {
		return fmt.Errorf("turn on notes: %w", err)
	}
	if n.wish.Days != 0 && n.wish.Days != kept.Days || n.wish.Versions != 0 && n.wish.Versions != kept.Versions {
		_, _ = fmt.Fprintf(log, "Iris: notes keep %d days and %d versions for now. To change that, start the hub again after the running cleanup or the recovery from a backup has ended\n", kept.Days, kept.Versions)
	}
	return nil
}
