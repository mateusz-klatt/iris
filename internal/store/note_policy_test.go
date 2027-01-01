package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func checkNoteLimits(t *testing.T, s *Store, wish, want NoteLimits) {
	t.Helper()
	changed := s.changed
	got, err := s.EnableNotes(t.Context(), wish)
	if err != nil || got != want || !s.NotesEnabled() || s.changed != changed {
		t.Fatalf("wish %+v returned %+v, %v, enabled=%v, woke streams=%v", wish, got, err, s.NotesEnabled(), s.changed != changed)
	}
}

func readPolicyWindow(ctx context.Context, s *Store) (noteWindow, error) {
	var w noteWindow
	err := s.readTransact(ctx, func(tx *transaction) error {
		var err error
		w, err = tx.noteWindow()
		return err
	})
	return w, err
}

func currentPolicyWindow(t *testing.T, s *Store) noteWindow {
	t.Helper()
	w, err := readPolicyWindow(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestNotePolicyLimits(t *testing.T) {
	s, c, file := historyFixture(t)
	before := tableState(t, s, noteHistoryTables)
	for _, wish := range []NoteLimits{{-1, 10}, {31, 10}, {7, -1}, {7, 101}} {
		_, err := s.EnableNotes(t.Context(), wish)
		noteRefusal(t, err, "bad_request")
		if s.NotesEnabled() || tableState(t, s, noteHistoryTables) != before {
			t.Fatalf("invalid limits %+v changed state", wish)
		}
	}
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	first := c.Now().UnixMilli()
	day := c.Now().UTC().Truncate(24 * time.Hour)
	edit := noteEdit{author: noteAuthor{kind: "person", id: "ca_1"}, body: new("current")}
	for seq := int64(1); seq <= 3; seq++ {
		if err := editFixtureHistory(t, s, currentPolicyWindow(t, s), seq, edit); err != nil {
			t.Fatal(err)
		}
		c.advance(time.Millisecond)
	}

	// Tightening changes even an untouched note's logical floor immediately.
	untouched := tableState(t, s, "ScopedNote NoteRevision")
	checkNoteLimits(t, s, NoteLimits{7, 2}, NoteLimits{7, 2})
	w := currentPolicyWindow(t, s)
	if w.limit != 2 || w.countGeneration != 1 || w.cutoffMS != day.AddDate(0, 0, -7).UnixMilli() ||
		readFixtureHistory(t, s, w).head.floorMS != first || tableState(t, s, "ScopedNote NoteRevision") != untouched {
		t.Fatalf("tightening skipped the logical floor or swept the note early: %+v", w)
	}

	s = restart(t, s, file, c)
	if s.NotesEnabled() {
		t.Fatal("restart retained the process switch")
	}
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{7, 2})
	checkNoteLimits(t, s, NoteLimits{1, 100}, NoteLimits{1, 2})
	checkNoteLimits(t, s, NoteLimits{Versions: 1}, NoteLimits{1, 2})
	w = currentPolicyWindow(t, s)
	cutoff := day.AddDate(0, 0, -1).UnixMilli()
	if w.countGeneration != 1 || w.cutoffMS != cutoff || w.limit != 2 ||
		count(t, s, "SELECT count(*) FROM NotePolicy WHERE count_pending=1") != 1 {
		t.Fatalf("pending sweep failed to defer only count changes: %+v", w)
	}

	// Editing the only note persists the new generation and the tighter
	// floor. Simulate the sweep recording completion before a later start.
	if err := editFixtureHistory(t, s, w, 4, edit); err != nil {
		t.Fatal(err)
	}
	if count(t, s, "SELECT count(*) FROM ScopedNote WHERE count_generation=1 AND floor_ms=?", first+1) != 1 {
		t.Fatal("edit left a note on the old policy")
	}
	execAll(t, s, "UPDATE NotePolicy SET count_pending=0")
	checkNoteLimits(t, s, NoteLimits{30, 100}, NoteLimits{30, 100})
	w = currentPolicyWindow(t, s)
	if w.limit != 100 || w.countGeneration != 1 || w.cutoffMS != cutoff || readFixtureHistory(t, s, w).head.floorMS != first+1 {
		t.Fatalf("relaxing policy revived history or started another sweep: %+v", w)
	}
	checkNoteLimits(t, s, NoteLimits{3, 1}, NoteLimits{3, 1})
	if count(t, s, "SELECT count(*) FROM NotePolicy WHERE count_generation=2 AND count_pending=1 AND age_cutoff_ms=?", cutoff) != 1 {
		t.Fatal("new sweep reused a generation or moved the cutoff backwards")
	}
}

func TestNotePolicyMissedSweeps(t *testing.T) {
	s, c, file := historyFixture(t)
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	first := c.Now().UnixMilli()
	edit := noteEdit{author: noteAuthor{kind: "person", id: "ca_1"}, body: new("current")}
	appendAt := func(head int64) {
		t.Helper()
		if err := editFixtureHistory(t, s, currentPolicyWindow(t, s), head, edit); err != nil {
			t.Fatal(err)
		}
		c.advance(time.Millisecond)
	}
	for seq := int64(1); seq <= 4; seq++ {
		appendAt(seq)
	}
	checkNoteLimits(t, s, NoteLimits{Versions: 2}, NoteLimits{30, 2})
	execAll(t, s, "INSERT INTO RestoreMarker VALUES(1,100)")
	s = restart(t, s, file, c)
	if count(t, s, "SELECT count(*) FROM RepositoryNoteScope WHERE repository_id='r' AND isolated") != 1 {
		t.Fatal("restore did not isolate the untouched note")
	}
	untouched := tableState(t, s, "ScopedNote NoteRevision")
	// Simulate a reviewed policy and sweeps that can finish without
	// changing the isolated scope. The second sweep spans a restart.
	execAll(t, s, "UPDATE NotePolicy SET recovery_pending=0,count_pending=0")
	checkNoteLimits(t, s, NoteLimits{Versions: 1}, NoteLimits{30, 1})
	s = restart(t, s, file, c)
	checkNoteLimits(t, s, NoteLimits{Versions: 100}, NoteLimits{30, 1})
	execAll(t, s, "UPDATE NotePolicy SET count_pending=0")
	checkNoteLimits(t, s, NoteLimits{Versions: 100}, NoteLimits{30, 100})

	// Inspect the history in isolation, underneath the access checks.
	// A read before the stricter floor must still be expired.
	w := currentPolicyWindow(t, s)
	h := readFixtureHistory(t, s, w)
	if h.head.floorMS != first+2 || h.window.limit != 100 || tableState(t, s, "ScopedNote NoteRevision") != untouched {
		t.Fatalf("missed the tighter limit or changed isolated data: %+v", h)
	}
	_, err := h.selectAt(new(first+1), nil)
	noteRefusal(t, err, "history_expired")
	if q, err := h.selectAt(nil, new(first+2)); err != nil || q.revision.Sequence != 4 {
		t.Fatalf("lost the boundary winner: %+v, %v", q, err)
	}
	// Persist the reviewed floor before simulating clearance. A past
	// limit must not constrain new writes after it has been applied.
	if err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
		return tx.compactNote(h)
	}); err != nil {
		t.Fatal(err)
	}
	if count(t, s, "SELECT count(*) FROM ScopedNote WHERE count_generation=2 AND floor_ms=?", first+2) != 1 {
		t.Fatal("generation advanced without its floor")
	}
	execAll(t, s, "UPDATE RepositoryNoteScope SET isolated=0 WHERE repository_id='r'")
	for seq := int64(5); seq <= 7; seq++ {
		appendAt(seq)
	}
	if got := readFixtureHistory(t, s, w); got.head.floorMS != first+2 || len(got.revisions) != 5 {
		t.Fatalf("applied an old tightening to new revisions: %+v", got)
	}
	// Repeating limit 2 must cover generation 2, which postdates its
	// first use. The previous limit 1 has already been materialized.
	execAll(t, s, "UPDATE RepositoryNoteScope SET isolated=1 WHERE repository_id='r'")
	checkNoteLimits(t, s, NoteLimits{Versions: 2}, NoteLimits{30, 2})
	execAll(t, s, "UPDATE NotePolicy SET count_pending=0")
	checkNoteLimits(t, s, NoteLimits{Versions: 100}, NoteLimits{30, 100})
	if got := readFixtureHistory(t, s, currentPolicyWindow(t, s)); got.head.floorMS != first+4 {
		t.Fatalf("missed a repeated tightening or reused the old minimum: %+v", got)
	}
}

func TestNotePolicyMidnightAndRollback(t *testing.T) {
	s, c, file := testStore(t)
	day := c.Now().UTC().Truncate(24 * time.Hour)
	next := day.AddDate(0, 0, 1)
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	before := tableState(t, s, "NotePolicy")
	c.wall = next.Add(-time.Millisecond).In(time.FixedZone("east", 7200))
	last := currentPolicyWindow(t, s)
	c.wall = day
	if last.observedMS != next.UnixMilli()-1 || currentPolicyWindow(t, s) != last {
		t.Fatal("observation used local midnight or moved backwards")
	}

	// A refused read must finish even while another request owns the writer.
	c.wall = next
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s.mu.Lock()
	_, err := readPolicyWindow(ctx, s)
	s.mu.Unlock()
	noteRefusal(t, err, "temporarily_unavailable")
	c.wall = day.Add(-time.Hour)
	err = s.transact(t.Context(), "test_write", func(tx *transaction) error {
		_, err := tx.noteWindow()
		return err
	})
	noteRefusal(t, err, "temporarily_unavailable")
	if tableState(t, s, "NotePolicy") != before {
		t.Fatal("a request committed a new day")
	}

	// Restart discards an observation but preserves a maintenance commit.
	s = restart(t, s, file, c)
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	if w := currentPolicyWindow(t, s); w.observedMS != day.UnixMilli() || w.cutoffMS != last.cutoffMS {
		t.Fatalf("wrong clock after uncommitted rollover: %+v", w)
	}
	cutoff := next.AddDate(0, 0, -30).UnixMilli()
	retentionWrite(t, s, "UPDATE NotePolicy SET committed_day_ms=?,age_cutoff_ms=?", next.UnixMilli(), cutoff)
	s = restart(t, s, file, c)
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	if w := currentPolicyWindow(t, s); w.observedMS != next.UnixMilli() || w.cutoffMS != cutoff {
		t.Fatalf("restart undid the committed rollover: %+v", w)
	}
}

func TestNotePolicyStartupJumpAndRestore(t *testing.T) {
	s, c, file := testStore(t)
	day := c.Now().UTC().Truncate(24 * time.Hour)
	c.wall = day.AddDate(0, 0, 31)
	checkNoteLimits(t, s, NoteLimits{Days: 7}, NoteLimits{7, 100})
	c.wall = day
	_, err := readPolicyWindow(t.Context(), s)
	noteRefusal(t, err, "temporarily_unavailable")
	if count(t, s, "SELECT count(*) FROM NotePolicy WHERE committed_day_ms=? AND age_cutoff_ms=?",
		day.UnixMilli(), day.AddDate(0, 0, -7).UnixMilli()) != 1 {
		t.Fatal("startup expired history using the unconfirmed day")
	}
	execAll(t, s, "INSERT INTO RestoreMarker VALUES(1,100)")
	s = restart(t, s, file, c)
	before := tableState(t, s, "NotePolicy")
	// A restored hub can start with an incorrect clock. The operator fixes
	// it before verifying the policy, without another process restart.
	c.wall = day.AddDate(0, 0, 2)
	checkNoteLimits(t, s, NoteLimits{1, 1}, NoteLimits{7, 100})
	_, err = readPolicyWindow(t.Context(), s)
	if d := noteRefusal(t, err, "scope_closed"); d["reason"] != "recovery_pending" || len(d) != 1 {
		t.Fatalf("recovery requires an operator, got %v", d)
	}
	c.wall = day.Add(time.Hour)
	account := newSessionAccount(t, s, "after-restore", "operator")
	ctx := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, account))
	out, err := s.Notes(ctx, "preferences/list", NoteRequest{})
	machineTestError(t, err, "scope_closed", "recovery_pending")
	if out != nil {
		t.Fatal("new scope returned preferences before recovery")
	}
	if tableState(t, s, "NotePolicy") != before {
		t.Fatal("startup changed the policy before restore recovery")
	}
	execAll(t, s, "UPDATE NotePolicy SET recovery_pending=0 WHERE id=1")
	if w := currentPolicyWindow(t, s); w.observedMS != c.Now().UnixMilli() || w.cutoffMS != day.AddDate(0, 0, -7).UnixMilli() {
		t.Fatalf("recovery inherited an unverified clock: %+v", w)
	}
}

func TestNotePolicyFailures(t *testing.T) {
	s, _, file := testStore(t)
	const tables = "NotePolicy NoteCountLimit"
	before := tableState(t, s, tables)
	f := installFaultDriver(t, s, file)
	wish := NoteLimits{7, 10}
	f.discover = true
	if _, err := s.EnableNotes(t.Context(), wish); !errors.Is(err, errStorageFault) {
		t.Fatal("discovery did not roll back", err)
	}
	trace := append([]string(nil), f.trace...)
	f.discover = false
	for i, statement := range trace {
		f.at, f.count, f.trace = i+1, 0, nil
		got, err := s.EnableNotes(t.Context(), wish)
		f.at = 0
		if !errors.Is(err, errStorageFault) || got != (NoteLimits{}) || s.NotesEnabled() || tableState(t, s, tables) != before {
			t.Fatalf("fault %d (%s) exposed a partial policy: %+v, %v", i, statement, got, err)
		}
	}
	checkNoteLimits(t, s, wish, wish)
	f.count, f.at = 0, 2 // policy query after BEGIN DEFERRED
	w, err := readPolicyWindow(t.Context(), s)
	f.at = 0
	if !errors.Is(err, errStorageFault) || w != (noteWindow{}) {
		t.Fatalf("policy lookup failure exposed a window: %+v, %v", w, err)
	}
	if w := currentPolicyWindow(t, s); w.countGeneration != 1 || w.limit != 10 {
		t.Fatalf("retry failed to apply exactly one policy change: %+v", w)
	}
}
