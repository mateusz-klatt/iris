package store

import (
	"errors"
	"strings"
	"testing"
)

func historyFixture(t *testing.T) (*Store, *fakeClock, string) {
	t.Helper()
	s, c, file := testStore(t)
	execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES('r','root')`,
		`INSERT INTO ScopedNote(id,repository_id,kind,name,head_sequence,last_recorded_ms,floor_ms,next_cleanup_ms)
 VALUES('nt_1','r','handoff','release',1,1,0,1)`,
		`INSERT INTO NoteRevision(note_id,sequence,recorded_ms,valid_from_ms,body,author_kind,author_id)
 VALUES('nt_1',1,1,1,'A','person','ca_1')`)
	return s, c, file
}

// Read the head on every call, including after a restart. No cache or
// surviving revision can stand in for the latest assigned sequence.
func fixtureHistory(tx *transaction, w noteWindow) (noteHistory, error) {
	var h noteHead
	if err := tx.row(`SELECT id,head_sequence,last_recorded_ms,floor_ms FROM ScopedNote
 WHERE repository_id='r' AND id='nt_1'`).Scan(&h.id, &h.sequence, &h.recordedMS, &h.floorMS); err != nil {
		return noteHistory{}, err
	}
	return tx.noteHistory(h, w)
}

func readFixtureHistory(t *testing.T, s *Store, w noteWindow) noteHistory {
	t.Helper()
	var h noteHistory
	if err := s.readTransact(t.Context(), func(tx *transaction) error {
		var err error
		h, err = fixtureHistory(tx, w)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

func editFixtureHistory(t *testing.T, s *Store, w noteWindow, expected int64, e noteEdit) error {
	t.Helper()
	return s.transact(t.Context(), "test_write", func(tx *transaction) error {
		m := noteMutation{noteID: "nt_1", stream: s.stream, expectedHead: expected}
		_, err := tx.saveNote(noteOwner{id: "r"}, m, w, e)
		return err
	})
}

func noteRefusal(t *testing.T, err error, want string) map[string]any {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != want {
		t.Fatalf("got %v, want %s", err, want)
	}
	return e.Details.(map[string]any)
}

func TestNoteHistoryTiesAndWithdrawal(t *testing.T) {
	s, _, _ := historyFixture(t)
	changed := s.changed
	w := noteWindow{limit: 2, observedMS: 2}
	h := readFixtureHistory(t, s, w)
	if q, err := h.selectAt(new(int64(0)), nil); err != nil || q.found || q.recordedMS != 2 {
		t.Fatalf("before creation: %+v, %v", q, err)
	}
	author := noteAuthor{kind: "agent", id: "credential-reference", agentID: "ag_1", executionID: "ex_1", client: "codex", display: "Agent"}
	if err := editFixtureHistory(t, s, w, 1, noteEdit{author: author, body: new("B"), sourceCommit: strings.Repeat("a", 40)}); err != nil {
		t.Fatal(err)
	}
	if count(t, s, `SELECT COUNT(*) FROM NoteRevision WHERE sequence=2 AND body='B' AND author_kind='agent'
 AND author_id='credential-reference' AND agent_id='ag_1' AND execution_id='ex_1' AND client='codex'
 AND author_display='Agent' AND connector_name IS NULL AND source_commit=?`, strings.Repeat("a", 40)) != 1 {
		t.Fatal("missing author or source snapshot")
	}
	if err := editFixtureHistory(t, s, w, 2, noteEdit{author: noteAuthor{kind: "person", id: "ca_1"}}); err != nil {
		t.Fatal(err)
	}
	w.observedMS = 3
	if err := editFixtureHistory(t, s, w, 3, noteEdit{author: noteAuthor{kind: "assistant", id: "ca_1", connector: "assistant"}, body: new("C")}); err != nil {
		t.Fatal(err)
	}
	h = readFixtureHistory(t, s, w)
	if h.head.floorMS != 2 || len(h.revisions) != 2 || count(t, s, "SELECT COUNT(*) FROM NoteRevision WHERE sequence=3 AND body IS NULL") != 1 ||
		count(t, s, `SELECT COUNT(*) FROM NoteRevision WHERE sequence=4 AND connector_name='assistant' AND execution_id IS NULL`) != 1 {
		t.Fatalf("incorrect boundary or attribution: %+v", h)
	}
	for _, test := range []struct{ v, r, sequence int64 }{{3, 2, 3}, {2, 3, 3}, {2, 2, 3}, {3, 3, 4}} {
		q, err := h.selectAt(&test.v, &test.r)
		if err != nil || !q.found || q.revision.Sequence != test.sequence {
			t.Fatalf("%+v: %+v, %v", test, q, err)
		}
	}
	for _, args := range [][2]*int64{{new(int64(1)), nil}, {nil, new(int64(1))}} {
		_, err := h.selectAt(args[0], args[1])
		if noteRefusal(t, err, "history_expired")["earliest"] != "1970-01-01T00:00:00.002Z" {
			t.Fatal("wrong common time bound")
		}
	}
	_, err := h.selectAt(new(int64(4)), new(int64(1)))
	noteRefusal(t, err, "bad_request")
	if s.changed != changed {
		t.Fatal("editing history woke a stream")
	}
}

func TestNoteHistoryClocksAfterFiniteCorrection(t *testing.T) {
	s, c, file := historyFixture(t)
	w := noteWindow{limit: 100, observedMS: 10}
	e := noteEdit{author: noteAuthor{kind: "person", id: "ca_1"}, body: new("corrected"), fromMS: new(int64(4)), untilMS: new(int64(6))}
	if err := editFixtureHistory(t, s, w, 1, e); err != nil {
		t.Fatal(err)
	}
	h := readFixtureHistory(t, s, w)
	for _, test := range []struct{ v, r, sequence int64 }{{5, 8, 1}, {4, 10, 2}, {5, 10, 2}, {6, 10, 1}} {
		q, err := h.selectAt(&test.v, &test.r)
		if err != nil || q.revision.Sequence != test.sequence {
			t.Fatalf("%+v: %+v, %v", test, q, err)
		}
	}
	w.observedMS, w.cutoffMS, w.countGeneration = 3, 10, 2
	if err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
		history, err := fixtureHistory(tx, w)
		if err != nil {
			return err
		}
		return tx.compactNote(history)
	}); err != nil {
		t.Fatal(err)
	}
	s = restart(t, s, file, c)
	w.cutoffMS = 0
	h = readFixtureHistory(t, s, w)
	q, err := h.selectAt(nil, nil)
	if err != nil || q.validMS != 10 || q.recordedMS != 10 || q.revision.Sequence != 1 || h.head.sequence != 2 || h.head.floorMS != 10 ||
		len(h.revisions) != 1 || count(t, s, "SELECT count(*) FROM ScopedNote WHERE next_cleanup_ms IS NULL AND count_generation=2") != 1 {
		t.Fatalf("pruning lost the head or floor: %+v, %+v, %v", h, q, err)
	}
	e.fromMS, e.untilMS = nil, nil
	conflict := noteRefusal(t, editFixtureHistory(t, s, w, 1, e), "conflict")
	if conflict["head_sequence"] != int64(2) || conflict["note_id"] != "nt_1" {
		t.Fatal("conflict did not report the durable head")
	}
	if err := editFixtureHistory(t, s, w, 2, e); err != nil {
		t.Fatal(err)
	}
	h = readFixtureHistory(t, s, w)
	if h.head.sequence != 3 || h.head.recordedMS != 10 || len(h.revisions) != 1 || h.revisions[0].Sequence != 3 {
		t.Fatalf("reused a pruned sequence or rolled time back: %+v", h)
	}
}

const noteHistoryTables = "ScopedNote NoteRevision RepositoryNoteScope NotePolicy"

func TestNoteHistoryProspectiveFloor(t *testing.T) {
	s, _, _ := historyFixture(t)
	w := noteWindow{observedMS: 2, limit: 100}
	e := noteEdit{body: new("current"), author: noteAuthor{kind: "person", id: "ca_1"}}
	for seq := int64(1); seq <= 2; seq++ {
		if err := editFixtureHistory(t, s, w, seq, e); err != nil {
			t.Fatal(err)
		}
		w.observedMS++
	}
	before := tableState(t, s, noteHistoryTables)
	w.limit = 1
	if h := readFixtureHistory(t, s, w); h.head.floorMS != 2 {
		t.Fatal("read ignored a tighter count pending cleanup")
	}
	w.limit = 2
	for _, test := range []struct {
		start, end int64
		code       string
	}{{1, 2, "history_expired"}, {2, 2, "bad_request"}, {2, 5, "bad_request"}, {5, 6, "bad_request"}} {
		e.fromMS, e.untilMS = &test.start, &test.end
		d := noteRefusal(t, editFixtureHistory(t, s, w, 3, e), test.code)
		if test.code == "history_expired" && d["earliest"] != "1970-01-01T00:00:00.002Z" {
			t.Fatal("expected proposed floor")
		}
	}
	if tableState(t, s, noteHistoryTables) != before {
		t.Fatal("a read or refused correction changed history")
	}
	e.fromMS, e.untilMS = new(int64(2)), new(int64(4))
	if err := editFixtureHistory(t, s, w, 3, e); err != nil {
		t.Fatal(err)
	}
	if count(t, s, "SELECT count(*) FROM ScopedNote WHERE head_sequence=4 AND floor_ms=2 AND next_cleanup_ms=3") != 1 {
		t.Fatal("floor and next due time did not advance together")
	}
}

func TestNoteHistoryFailuresRollbackAndRetry(t *testing.T) {
	s, _, file := historyFixture(t)
	w := noteWindow{observedMS: 10, cutoffMS: 10, limit: 1}
	e := noteEdit{body: new("current"), author: noteAuthor{kind: "person", id: "ca_1"}}
	invoke := func() error { return editFixtureHistory(t, s, w, 1, e) }
	f := installFaultDriver(t, s, file)
	f.discover = true
	if err := invoke(); !errors.Is(err, errStorageFault) {
		t.Fatal("discovery did not roll back", err)
	}
	trace := append([]string(nil), f.trace...)
	f.discover = false
	before := tableState(t, s, noteHistoryTables)
	for i, statement := range trace {
		f.at, f.count, f.trace = i+1, 0, nil
		err := invoke()
		f.at = 0
		if !errors.Is(err, errStorageFault) || tableState(t, s, noteHistoryTables) != before {
			t.Fatalf("fault %d (%s) lost atomicity: %v", i, statement, err)
		}
	}
	if err := invoke(); err != nil {
		t.Fatal(err)
	}
	h := readFixtureHistory(t, s, w)
	if h.head.sequence != 2 || len(h.revisions) != 1 || h.revisions[0].Sequence != 2 {
		t.Fatalf("retry failed to compact: %+v", h)
	}
}
