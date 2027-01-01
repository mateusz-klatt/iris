package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func mutationFixture(t *testing.T) (*Store, string) {
	t.Helper()
	s, _, file := testStore(t)
	execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES('r','root'),('r2','second')`,
		`INSERT INTO ConsoleAccount(id,username,login_key,password_hash,created_ms) VALUES('a','ann','ann','unused',1),('b','bob','bob','unused',1)`)
	return s, file
}

func currentNoteGeneration(t *testing.T, s *Store, o noteOwner) string {
	t.Helper()
	var gen string
	if err := s.readTransact(t.Context(), func(tx *transaction) error {
		var err error
		gen, err = tx.noteMutationScope(o, s.stream)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return gen
}

func fixtureSave(t *testing.T, s *Store, o noteOwner, m noteMutation, body *string) (noteResult, error) {
	t.Helper()
	var out noteResult
	err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
		var err error
		out, err = tx.saveNote(o, m, noteWindow{observedMS: 10, limit: 100}, noteEdit{body: body, author: noteAuthor{kind: "person", id: "a"}})
		return err
	})
	return out, err
}

func fixtureDeletion(t *testing.T, s *Store, o noteOwner, m noteMutation) (string, error) {
	t.Helper()
	var gen string
	err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
		var err error
		gen, err = tx.deleteNote(o, m, "a", s.clock.Now().UnixMilli())
		return err
	})
	return gen, err
}

func TestNoteMutationGenerationAndDeletion(t *testing.T) {
	s, _ := mutationFixture(t)
	for _, o := range []noteOwner{{id: "r"}, {id: "a", preferences: true}} {
		before := currentNoteGeneration(t, s, o)
		create := noteMutation{name: "release", stream: s.stream, generation: before}
		saved, err := fixtureSave(t, s, o, create, new("ready"))
		if err != nil || saved.head.sequence != 1 || !strings.HasPrefix(saved.head.id, "nt_") || saved.generation == before || saved.generation != currentNoteGeneration(t, s, o) {
			t.Fatalf("bad creation: %+v, %v", saved, err)
		}
		_, err = fixtureSave(t, s, o, create, new("duplicate"))
		if noteRefusal(t, err, "conflict")["note_id"] != saved.head.id {
			t.Fatal("duplicate did not identify existing head")
		}
		update := noteMutation{stream: s.stream, noteID: saved.head.id, expectedHead: 1}
		other := noteOwner{id: "r2"}
		if o.preferences {
			other = noteOwner{id: "b", preferences: true}
		}
		_, err = fixtureSave(t, s, other, update, new("other scope"))
		noteRefusal(t, err, "not_found")
		_, err = fixtureDeletion(t, s, other, update)
		noteRefusal(t, err, "not_found")
		withdrawn, err := fixtureSave(t, s, o, update, nil)
		if err != nil || withdrawn.head.sequence != 2 || withdrawn.generation != "" || currentNoteGeneration(t, s, o) != saved.generation {
			t.Fatalf("withdrawal changed generation: %+v, %v", withdrawn, err)
		}
		_, err = fixtureDeletion(t, s, o, update)
		noteRefusal(t, err, "conflict")
		update.expectedHead = 2
		next, err := fixtureDeletion(t, s, o, update)
		if err != nil || next == before || next == saved.generation || next != currentNoteGeneration(t, s, o) {
			t.Fatalf("generation not rotated on delete: %v", err)
		}
		if count(t, s, "SELECT count(*) FROM NoteRevision WHERE note_id=?", saved.head.id) != 0 ||
			count(t, s, "SELECT count(*) FROM NoteDeletion WHERE note_id=? AND actor_id='a' AND deleted_ms=? AND action='delete'", saved.head.id, s.clock.Now().UnixMilli()) != 1 {
			t.Fatal("delete left a revision or lost the audit entry")
		}
		_, err = fixtureSave(t, s, o, create, new("delayed"))
		noteRefusal(t, err, "stale_generation")
		create.generation = next
		replacement, err := fixtureSave(t, s, o, create, new("new"))
		if err != nil || replacement.head.id == saved.head.id {
			t.Fatalf("reused note identity: %v", err)
		}
		_, err = fixtureSave(t, s, o, update, new("stale update"))
		noteRefusal(t, err, "not_found")
	}
	if count(t, s, "SELECT count(*) FROM ScopedNote WHERE name='release'") != 2 {
		t.Fatal("same key did not survive in both scopes")
	}
}

func TestNoteMutationLimits(t *testing.T) {
	s, _ := mutationFixture(t)
	for _, test := range []struct {
		o            noteOwner
		bytes, names int
	}{{noteOwner{id: "r"}, 4096, 64}, {noteOwner{id: "a", preferences: true}, 1024, 16}} {
		o := test.o
		full := strings.Repeat("é", test.bytes/2)
		m := noteMutation{stream: s.stream, generation: currentNoteGeneration(t, s, o), name: "start"}
		_, err := fixtureSave(t, s, o, m, new(full+"!"))
		details := noteRefusal(t, err, "too_large")
		if details["limit"] != "note_text_limit" || details["max"] != test.bytes {
			t.Fatal("wrong byte limit")
		}
		var last noteResult
		for i := range test.names {
			m.name = fmt.Sprintf("name-%d", i)
			last, err = fixtureSave(t, s, o, m, &full)
			if err != nil {
				t.Fatalf("name %d: %v", i, err)
			}
			m.generation = last.generation
		}
		update := noteMutation{stream: s.stream, noteID: last.head.id, expectedHead: 1}
		if _, err = fixtureSave(t, s, o, update, nil); err != nil {
			t.Fatal(err)
		}
		m.name = "one-more"
		_, err = fixtureSave(t, s, o, m, new("extra"))
		details = noteRefusal(t, err, "too_large")
		if details["limit"] != "note_count_limit" || details["max"] != test.names {
			t.Fatal("withdrawal freed capacity or wrong scope quota")
		}
		update.expectedHead = 2
		if _, err = fixtureSave(t, s, o, update, &full); err != nil {
			t.Fatal("could not update full scope", err)
		}
	}
}

func TestNoteMutationRefusals(t *testing.T) {
	s, _ := mutationFixture(t)
	o := noteOwner{id: "r"}
	m := noteMutation{stream: s.stream, name: "task", generation: currentNoteGeneration(t, s, o)}
	for _, test := range []struct {
		name string
		body *string
	}{{"bad/key", new("text")}, {"task", new("")}, {"task", new("\xff")}, {"task", nil}} {
		invalid := m
		invalid.name = test.name
		_, err := fixtureSave(t, s, o, invalid, test.body)
		noteRefusal(t, err, "bad_request")
	}
	_, err := fixtureDeletion(t, s, o, m)
	noteRefusal(t, err, "bad_request")
	for _, invalid := range []noteMutation{
		{stream: s.stream, name: "no-generation"},
		{stream: s.stream, name: "ambiguous", noteID: "nt_1", generation: m.generation},
		{stream: s.stream, noteID: "nt_1", expectedHead: -1},
		{stream: s.stream, noteID: "nt_1", expectedHead: 1, generation: m.generation},
	} {
		_, err = fixtureSave(t, s, o, invalid, new("invalid"))
		noteRefusal(t, err, "bad_request")
	}
	err = s.transact(t.Context(), "test_write", func(tx *transaction) error {
		_, err := tx.saveNote(o, m, noteWindow{observedMS: 1, limit: 1}, noteEdit{
			body: new("text"), sourceCommit: strings.Repeat("A", 40), author: noteAuthor{kind: "person", id: "a"},
		})
		return err
	})
	noteRefusal(t, err, "bad_request")
	if currentNoteGeneration(t, s, o) != m.generation {
		t.Fatal("invalid source or target consumed the creation generation")
	}
	_, err = fixtureSave(t, s, noteOwner{id: "missing"}, m, new("test"))
	noteRefusal(t, err, "not_found")
	m.stream = "old"
	_, err = fixtureSave(t, s, o, m, new("test"))
	noteRefusal(t, err, "stale_stream")
	for _, test := range []struct{ set, reason string }{{"pending='purge'", "purge"}, {"pending='retire'", "retirement"}, {"pending='',isolated=1,mcp_read=0,mcp_update=0,sharing_review=1", "isolated"}} {
		execAll(t, s, "UPDATE RepositoryNoteScope SET "+test.set+" WHERE repository_id='r'")
		_, err := fixtureSave(t, s, o, m, new("hidden"))
		if noteRefusal(t, err, "scope_closed")["reason"] != test.reason {
			t.Fatal("wrong scope state")
		}
		_, err = fixtureDeletion(t, s, o, noteMutation{stream: s.stream, noteID: "nt_unknown", expectedHead: 1})
		noteRefusal(t, err, "scope_closed")
	}
	if count(t, s, "SELECT COUNT(*) FROM ScopedNote") != 0 {
		t.Fatal("refusal created a note")
	}
}

func TestNoteMutationConcurrentWriters(t *testing.T) {
	for _, sameKey := range []bool{true, false} {
		s, _ := mutationFixture(t)
		o := noteOwner{id: "r"}
		create := noteMutation{stream: s.stream, generation: currentNoteGeneration(t, s, o), name: "first"}
		second := create
		code := "conflict"
		if !sameKey {
			second.name = "second"
			code = "stale_generation"
		}
		race := func(a, b noteMutation, want string) noteResult {
			t.Helper()
			type result struct {
				saved noteResult
				err   error
			}
			results := make(chan result, 2)
			start := make(chan struct{})
			for _, m := range []noteMutation{a, b} {
				go func() {
					<-start
					saved, err := fixtureSave(t, s, o, m, new("text"))
					results <- result{saved, err}
				}()
			}
			close(start)
			x, y := <-results, <-results
			if x.err != nil {
				x, y = y, x
			}
			if x.err != nil {
				t.Fatal("both writers refused", x.err, y.err)
			}
			noteRefusal(t, y.err, want)
			return x.saved
		}
		winner := race(create, second, code)
		update := noteMutation{stream: s.stream, noteID: winner.head.id, expectedHead: 1}
		if result := race(update, update, "conflict"); result.head.sequence != 2 || count(t, s, "SELECT count(*) FROM NoteRevision") != 2 {
			t.Fatal("two writes succeeded at the same head")
		}
	}
}

func TestNoteMutationStorageFailures(t *testing.T) {
	for _, op := range []string{"create", "delete"} {
		t.Run(op, func(t *testing.T) {
			s, file := mutationFixture(t)
			o := noteOwner{id: "r"}
			m := noteMutation{stream: s.stream, generation: currentNoteGeneration(t, s, o), name: "task"}
			if op == "delete" {
				saved, err := fixtureSave(t, s, o, m, new("first"))
				if err != nil {
					t.Fatal(err)
				}
				m = noteMutation{stream: s.stream, noteID: saved.head.id, expectedHead: 1}
			}
			invoke := func() error {
				if op == "delete" {
					_, err := fixtureDeletion(t, s, o, m)
					return err
				}
				_, err := fixtureSave(t, s, o, m, new("created"))
				return err
			}
			f := installFaultDriver(t, s, file)
			f.discover = true
			if err := invoke(); !errors.Is(err, errStorageFault) {
				t.Fatal("discovery did not roll back", err)
			}
			trace := append([]string(nil), f.trace...)
			f.discover = false
			const tables = noteHistoryTables + " NoteDeletion"
			before := tableState(t, s, tables)
			for i, statement := range trace {
				f.at, f.count, f.trace = i+1, 0, nil
				err := invoke()
				f.at = 0
				if !errors.Is(err, errStorageFault) || tableState(t, s, tables) != before {
					t.Fatalf("fault %d (%s) changed scope, content or audit: %v", i, statement, err)
				}
			}
			if err := invoke(); err != nil {
				t.Fatal(err)
			}
			if tableState(t, s, tables) == before {
				t.Fatal("retry made no change")
			}
		})
	}
}
