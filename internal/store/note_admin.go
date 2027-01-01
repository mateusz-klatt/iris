package store

import (
	"context"
	"time"
)

// NoteAdminStatus contains aggregate counts and policy state.
type NoteAdminStatus struct {
	Stream                        string `json:"stream"`
	RecordedDay                   string `json:"recorded_day"`
	ClockDay                      string `json:"clock_day"`
	ObservedDay                   string `json:"observed_day"`
	Days                          int    `json:"days"`
	Versions                      int    `json:"versions"`
	NotesEnabled                  bool   `json:"notes_enabled"`
	RecoveryPending               bool   `json:"recovery_pending"`
	CountPending                  bool   `json:"count_pending"`
	IsolatedEmptyRepositories     int    `json:"isolated_empty_repositories"`
	IsolatedRepositoriesWithNotes int    `json:"isolated_repositories_with_notes"`
	IsolatedEmptyAccounts         int    `json:"isolated_empty_accounts"`
	IsolatedAccountsWithNotes     int    `json:"isolated_accounts_with_notes"`
	PendingPurges                 int    `json:"pending_purges"`
	PendingRetirements            int    `json:"pending_retirements"`
}

// NoteDayInput names the stream and both UTC dates an owner reviewed.
type NoteDayInput struct {
	Stream      string `json:"stream"`
	PreviousDay string `json:"previous_day"`
	Day         string `json:"day"`
}

type NoteDayResult struct {
	Stream      string `json:"stream"`
	RecordedDay string `json:"recorded_day"`
}

func requireNoteOwner(ctx context.Context) error {
	p, _ := ctx.Value(authorizationKey{}).(Principal)
	switch p.Kind {
	case OwnerPrincipal:
		return nil
	case "":
		return fail("unauthorized", "the hub owner credential is required")
	default:
		return fail("forbidden", "only the hub owner may administer notes")
	}
}

// inspectNoteClock reports wall time separately from the clamped observation.
// Looking at either value leaves the monotonic observation alone.
func (s *Store) inspectNoteClock(dayMS int64) (wall, observed int64) {
	n := &s.notes
	n.clockMu.Lock()
	defer n.clockMu.Unlock()
	wall = s.clock.Now().UnixMilli()
	observed = max(wall, dayMS)
	if n.hasObserved {
		observed = max(observed, n.observedMS)
	}
	return wall, observed
}

func utcNoteDate(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.DateOnly)
}

var noteAdminCounts = `WITH scopes AS (
 SELECT 0 AS personal,r.isolated,r.pending,
 CASE WHEN r.isolated=1 THEN EXISTS(SELECT 1 FROM ScopedNote WHERE repository_id=r.repository_id) ELSE 0 END AS has_notes
 FROM RepositoryNoteScope r WHERE ` + notResources("r.repository_id") + `
 UNION ALL
 SELECT 1,a.isolated,a.pending,
 CASE WHEN a.isolated=1 THEN EXISTS(SELECT 1 FROM ScopedNote WHERE account_id=a.account_id) ELSE 0 END
 FROM AccountNoteScope a)
 SELECT count(*) FILTER (WHERE isolated=1 AND personal=0 AND has_notes=0),
        count(*) FILTER (WHERE isolated=1 AND personal=0 AND has_notes=1),
        count(*) FILTER (WHERE isolated=1 AND personal=1 AND has_notes=0),
        count(*) FILTER (WHERE isolated=1 AND personal=1 AND has_notes=1),
        count(*) FILTER (WHERE pending='purge'),count(*) FILTER (WHERE pending='retire')
 FROM scopes`

// NoteAdminStatus reads one snapshot without entering the coordination writer.
// Owners can diagnose recovery before enabling note reads or writes.
func (s *Store) NoteAdminStatus(ctx context.Context) (NoteAdminStatus, error) {
	if err := requireNoteOwner(ctx); err != nil {
		return NoteAdminStatus{}, err
	}
	var status NoteAdminStatus
	err := s.readTransact(ctx, func(t *transaction) error {
		policy, err := t.notePolicy()
		if err != nil {
			return err
		}
		wall, observed := s.inspectNoteClock(policy.dayMS)
		status = NoteAdminStatus{
			Stream: s.stream, RecordedDay: utcNoteDate(policy.dayMS), ClockDay: utcNoteDate(wall),
			ObservedDay: utcNoteDate(observed), Days: policy.Days, Versions: policy.Versions,
			NotesEnabled: s.NotesEnabled(), RecoveryPending: policy.recoveryPending, CountPending: policy.countPending,
		}
		return t.row(noteAdminCounts).Scan(&status.IsolatedEmptyRepositories, &status.IsolatedRepositoriesWithNotes,
			&status.IsolatedEmptyAccounts, &status.IsolatedAccountsWithNotes, &status.PendingPurges, &status.PendingRetirements)
	})
	if err != nil {
		return NoteAdminStatus{}, err
	}
	return status, nil
}

// ConfirmNoteDay commits only a genuine guarded advance. No proposal is
// stored, so a change to the stream or either date requires a fresh review.
func (s *Store) ConfirmNoteDay(ctx context.Context, input NoteDayInput) (NoteDayResult, error) {
	if err := requireNoteOwner(ctx); err != nil {
		return NoteDayResult{}, err
	}
	previous, previousErr := time.Parse(time.DateOnly, input.PreviousDay)
	day, dayErr := time.Parse(time.DateOnly, input.Day)
	if input.Stream == "" || len(input.Stream) > 128 || previousErr != nil || dayErr != nil {
		return NoteDayResult{}, fail("bad_request", "confirmation requires a stream and both UTC days in YYYY-MM-DD")
	}
	confirmation := noteDayConfirmation{input.Stream, previous.UnixMilli(), day.UnixMilli()}
	err := s.transact(ctx, "notes_confirm_day", func(t *transaction) error {
		_, err := t.advanceNoteDay(&confirmation)
		return err
	})
	if err != nil {
		return NoteDayResult{}, err
	}
	return NoteDayResult{Stream: s.stream, RecordedDay: input.Day}, nil
}
