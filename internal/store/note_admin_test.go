package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestNoteAdminStatusCountsIsolationAndPendingWorkWithoutTheWriter(t *testing.T) {
	s, _ := mutationFixture(t)
	addMaintenanceHistory(t, s, noteOwner{id: "r"}, "handoff", 10)
	addMaintenanceHistory(t, s, noteOwner{id: "a", preferences: true}, "personal", 10)
	if err := s.transact(t.Context(), "test_shared_resource", func(tx *transaction) error {
		_, _, err := tx.resourceNamed("home/heavy", true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	execAll(t, s,
		`UPDATE RepositoryNoteScope SET isolated=1,mcp_read=0,mcp_update=0,sharing_review=1`,
		`UPDATE AccountNoteScope SET isolated=1`,
		`UPDATE RepositoryNoteScope SET pending='retire' WHERE repository_id='r'`,
		`UPDATE RepositoryNoteScope SET pending='purge' WHERE repository_id='r2'`,
		`UPDATE AccountNoteScope SET pending='purge' WHERE account_id='b'`,
		`UPDATE NotePolicy SET recovery_pending=1,count_pending=1`)
	if n := rowCount(t, s, `SELECT count(*) FROM RepositoryNoteScope n JOIN RepositoryAlias a ON a.repository_id=n.repository_id
 WHERE a.alias=? AND n.isolated=1`, resourcesAlias); n != 1 {
		t.Fatal("the fixture needs an isolated shared-resource scope")
	}
	policy := maintenancePolicy(t, s)
	clock := s.clock.(*fakeClock)
	clock.wall = time.UnixMilli(policy.dayMS - noteDayMS)
	owner := WithAuthorization(t.Context(), Principal{Kind: OwnerPrincipal})
	ctx, cancel := context.WithTimeout(owner, 5*time.Second)
	defer cancel()
	s.mu.Lock()
	status, err := s.NoteAdminStatus(ctx)
	s.mu.Unlock()
	want := NoteAdminStatus{
		Stream: s.stream, RecordedDay: utcNoteDate(policy.dayMS), ClockDay: utcNoteDate(clock.wall.UnixMilli()),
		ObservedDay: utcNoteDate(policy.dayMS), Days: 30, Versions: 100, RecoveryPending: true, CountPending: true,
		IsolatedEmptyRepositories: 1, IsolatedRepositoriesWithNotes: 1, IsolatedEmptyAccounts: 1, IsolatedAccountsWithNotes: 1,
		PendingPurges: 2, PendingRetirements: 1,
	}
	if err != nil || status != want || maintenancePolicy(t, s) != policy || s.notes.hasObserved {
		t.Fatalf("read-only notes status = %+v, %v; want %+v", status, err, want)
	}
}

func TestNoteAdminRequiresOwnerBeforeReadingOrConfirming(t *testing.T) {
	s, _, _ := testStore(t)
	for _, kind := range []PrincipalKind{"", HostPrincipal, ConnectorPrincipal, ConsolePrincipal} {
		t.Run(string(kind), func(t *testing.T) {
			ctx := WithAuthorization(t.Context(), Principal{Kind: kind})
			code := "forbidden"
			if kind == "" {
				code = "unauthorized"
			}
			_, err := s.NoteAdminStatus(ctx)
			consoleError(t, err, code)
			_, err = s.ConfirmNoteDay(ctx, NoteDayInput{})
			consoleError(t, err, code)
		})
	}
}

func TestNoteAdminConfirmationUsesTheReviewedStreamAndClock(t *testing.T) {
	s, clock, _ := testStore(t)
	owner := WithAuthorization(t.Context(), Principal{Kind: OwnerPrincipal})
	start := maintenancePolicy(t, s)
	target := start.dayMS + int64(start.Days+2)*noteDayMS
	clock.wall = time.UnixMilli(target)
	status, err := s.NoteAdminStatus(owner)
	if err != nil || status.NotesEnabled || status.ObservedDay != utcNoteDate(target) {
		t.Fatalf("pending operator status = %+v, %v", status, err)
	}
	input := NoteDayInput{Stream: status.Stream, PreviousDay: status.RecordedDay, Day: status.ObservedDay}
	for _, tc := range []struct {
		input        NoteDayInput
		code, reason string
	}{
		{NoteDayInput{"", input.PreviousDay, input.Day}, "bad_request", ""},
		{NoteDayInput{strings.Repeat("x", 129), input.PreviousDay, input.Day}, "bad_request", ""},
		{NoteDayInput{input.Stream, "2027-02-31", input.Day}, "bad_request", ""},
		{NoteDayInput{input.Stream, input.PreviousDay, "2027-01-01T00:00:00Z"}, "bad_request", ""},
		{NoteDayInput{"another-stream", input.PreviousDay, input.Day}, "stale_stream", ""},
		{NoteDayInput{input.Stream, input.PreviousDay, utcNoteDate(target - noteDayMS)}, "conflict", "day_changed"},
		{NoteDayInput{input.Stream, utcNoteDate(start.dayMS - noteDayMS), input.Day}, "conflict", "day_changed"},
	} {
		result, err := s.ConfirmNoteDay(owner, tc.input)
		maintenanceDayError(t, err, tc.code, tc.reason)
		if result != (NoteDayResult{}) || maintenancePolicy(t, s) != start || s.notes.hasObserved {
			t.Fatalf("refusal changed note state: %+v", result)
		}
	}
	if err := s.advanceNotesAutomatically(t.Context()); err == nil {
		t.Fatal("maintenance did not notice the guarded clock jump")
	}
	clock.wall = time.UnixMilli(start.dayMS)
	status, err = s.NoteAdminStatus(owner)
	if err != nil || status.ClockDay != input.PreviousDay || status.ObservedDay != input.Day {
		t.Fatalf("corrected wall clock and retained observation = %+v, %v", status, err)
	}
	_, err = s.ConfirmNoteDay(owner, input)
	maintenanceDayError(t, err, "conflict", "day_changed")
	if got := maintenancePolicy(t, s); got != start {
		t.Fatalf("confirmation committed a corrected clock jump: %+v", got)
	}
	clock.wall = time.UnixMilli(target)
	execAll(t, s, `UPDATE NotePolicy SET recovery_pending=1`)
	_, err = s.ConfirmNoteDay(owner, input)
	maintenanceDayError(t, err, "conflict", "recovery_pending")
	if got := maintenancePolicy(t, s); got.dayMS != start.dayMS || got.cutoffMS != start.cutoffMS || !got.recoveryPending {
		t.Fatalf("confirmation changed the recovering policy: %+v", got)
	}
	execAll(t, s, `UPDATE NotePolicy SET recovery_pending=0`)
	result, err := s.ConfirmNoteDay(owner, input)
	if err != nil || result != (NoteDayResult{Stream: input.Stream, RecordedDay: input.Day}) || s.NotesEnabled() {
		t.Fatalf("owner confirmation with notes off = %+v, %v", result, err)
	}
	if got := maintenancePolicy(t, s); got.dayMS != target || got.cutoffMS != target-int64(got.Days)*noteDayMS {
		t.Fatalf("confirmation did not advance day and cutoff together: %+v", got)
	}
	_, err = s.ConfirmNoteDay(owner, input)
	maintenanceDayError(t, err, "conflict", "day_changed")
}

func TestNoteAdminStatusDiscardsPartialResultsOnReadFailure(t *testing.T) {
	for _, table := range []string{"NotePolicy", "AccountNoteScope"} {
		t.Run(table, func(t *testing.T) {
			s, _, _ := testStore(t)
			execAll(t, s, "ALTER TABLE "+table+" RENAME TO RemovedFixtureTable")
			status, err := s.NoteAdminStatus(WithAuthorization(t.Context(), Principal{Kind: OwnerPrincipal}))
			if err == nil || status != (NoteAdminStatus{}) {
				t.Fatalf("status after removing %s = %+v, %v", table, status, err)
			}
		})
	}
}
