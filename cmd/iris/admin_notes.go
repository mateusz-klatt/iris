package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

func adminNotesCommand(ctx context.Context, client *hubclient.Client, args []string, stdout io.Writer) error {
	switch {
	case len(args) == 1 && args[0] == "status":
		var status store.NoteAdminStatus
		if err := client.Do(ctx, "GET", "/v1/admin/notes/status", nil, &status); err != nil {
			return err
		}
		_, err := fmt.Fprintf(stdout, `stream: %s
recorded day: %s
clock day: %s
observed day: %s
days: %d
versions: %d
notes enabled: %d
recovery pending: %d
count pending: %d
isolated empty repositories: %d
isolated repositories with notes: %d
isolated empty accounts: %d
isolated accounts with notes: %d
pending purges: %d
pending retirements: %d
`, terminal(status.Stream), terminal(status.RecordedDay), terminal(status.ClockDay), terminal(status.ObservedDay),
			status.Days, status.Versions, noteStatusFlag(status.NotesEnabled), noteStatusFlag(status.RecoveryPending),
			noteStatusFlag(status.CountPending), status.IsolatedEmptyRepositories, status.IsolatedRepositoriesWithNotes,
			status.IsolatedEmptyAccounts, status.IsolatedAccountsWithNotes, status.PendingPurges, status.PendingRetirements)
		return err
	case len(args) > 0 && args[0] == "confirm-day":
		return confirmNotesDayCommand(ctx, client, args[1:], stdout)
	case len(args) > 1 && args[0] == "reconcile":
		return reconcileStoppedNotesCommand(ctx, args[1], args[2:], stdout)
	case len(args) > 1 && args[0] == "reopen":
		return reopenStoppedNotesCommand(ctx, args[1], args[2:], stdout)
	default:
		return errors.New(adminUsage)
	}
}

func noteStatusFlag(value bool) int {
	if value {
		return 1
	}
	return 0
}

func confirmNotesDayCommand(ctx context.Context, client *hubclient.Client, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("admin notes confirm-day", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var input store.NoteDayInput
	flags.StringVar(&input.Stream, "stream", "", "stream from notes status")
	flags.StringVar(&input.PreviousDay, "previous-day", "", "recorded UTC day from notes status")
	flags.StringVar(&input.Day, "day", "", "observed UTC day to confirm")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !usableTokenText(input.Stream) ||
		!validNoteAdminDay(input.PreviousDay) || !validNoteAdminDay(input.Day) {
		return errors.New(adminUsage)
	}
	var result store.NoteDayResult
	if err := client.Do(ctx, "POST", "/v1/admin/notes/confirm-day", input, &result); err != nil {
		return err
	}
	if result.Stream != input.Stream || result.RecordedDay != input.Day {
		return errors.New("hub did not confirm the requested note day")
	}
	_, err := fmt.Fprintf(stdout, "stream: %s\nrecorded day: %s\n", terminal(result.Stream), result.RecordedDay)
	return err
}

func validNoteAdminDay(day string) bool {
	_, err := time.Parse(time.DateOnly, day)
	return err == nil
}
