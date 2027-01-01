package store

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestNoteReadTime(t *testing.T) {
	if omitted, err := parseNoteTime(""); err != nil || omitted != nil {
		t.Fatal("omitting a time must leave it available for the note's own default")
	}
	for raw, ms := range map[string]int64{
		"1970-01-01T00:00:00Z": 0, "1970-01-01T00:00:00.1Z": 100,
		"1970-01-01T00:00:00.01+00:00": 10, "1969-12-31T23:59:59.999Z": -1,
	} {
		if got, err := parseNoteTime(raw); err != nil || got == nil || *got != ms {
			t.Fatalf("%s did not resolve to %d ms: %v", raw, ms, err)
		}
	}
	for _, raw := range []string{
		"2027-02-29T00:00:00Z", "2027-01-01T0:00:00Z", "2027-01-01T00:00:00,1Z",
		"2027-01-01T00:00:00.0000Z", "2027-01-01T00:00:00+01:00", "2027-01-01T00:00:00-00:00",
		"2027-01-01T00:00:00", "2027-01-01T00:00:00Z\n",
	} {
		_, err := parseNoteTime(raw)
		if len(noteRefusal(t, err, "bad_request")) != 0 || strings.Contains(err.Error(), raw) {
			t.Fatal("invalid note time echoed in refusal")
		}
	}
}

func noteReadSnapshot(t *testing.T, s *Store, f func(*transaction) (map[string]any, error)) (map[string]any, error) {
	t.Helper()
	var out map[string]any
	err := s.readTransact(t.Context(), func(tx *transaction) error {
		var err error
		out, err = f(tx)
		if err != nil && out != nil {
			t.Fatalf("partial note response on failure: %v", err)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func TestNoteReadSelectedRevision(t *testing.T) {
	s, _, _ := historyFixture(t)
	o := noteOwner{id: "r"}
	w := noteWindow{observedMS: 10, limit: 100}
	agent := noteAuthor{kind: "agent", id: "private-token", agentID: "ag_1", executionID: "ex_private", client: "<client>", display: "follow me"}
	edit := noteEdit{author: agent, body: new("é\x00!"), sourceCommit: strings.Repeat("b", 64)}
	if err := editFixtureHistory(t, s, w, 1, edit); err != nil {
		t.Fatal(err)
	}
	w.observedMS = 20
	fix := noteEdit{
		author: noteAuthor{kind: "assistant", id: "ca_1", display: "<person>", connector: "read me"},
		body:   new("past"), fromMS: new(int64(11)), untilMS: new(int64(15)),
	}
	if err := editFixtureHistory(t, s, w, 2, fix); err != nil {
		t.Fatal(err)
	}
	// The observed clock rolled back. The finite correction still defines the
	// latest recorded instant and the durable head, but no longer applies now.
	w.observedMS = 5
	read := func(r NoteRequest) (map[string]any, error) {
		return noteReadSnapshot(t, s, func(tx *transaction) (map[string]any, error) {
			return tx.readNote(o, w, false, r)
		})
	}
	list := func() map[string]any {
		page, err := noteReadSnapshot(t, s, func(tx *transaction) (map[string]any, error) {
			return tx.listNotes(o, w, false, "hidden-generation", "")
		})
		if err != nil || len(page) != 3 || page["can_record"] != false || page["stream"] != s.stream {
			t.Fatalf("read-only list: %v, %v", page, err)
		}
		return page["handoffs"].([]map[string]any)[0]
	}
	data := map[string]any{"task": "release", "author_name": agent.display, "source_commit": edit.sourceCommit, "client": agent.client}
	want := map[string]any{
		"note_id": "nt_1", "head_sequence": int64(3), "untrusted_data": data, "state": "fact", "bytes": int64(4),
		"version": map[string]any{"sequence": int64(2), "valid_from": noteTime(10), "recorded_at": noteTime(10),
			"author": map[string]any{"kind": "agent", "agent_id": agent.agentID}},
	}
	if got := list(); !reflect.DeepEqual(got, want) {
		t.Fatalf("list leaked text or summarized the wrong version: %#v", got)
	}
	delete(want, "bytes")
	data["text"] = *edit.body
	want["stream"], want["can_record"] = s.stream, false
	want["earliest"], want["latest"] = noteTime(0), noteTime(20)
	want["valid_at"], want["recorded_at"] = noteTime(20), noteTime(20)
	for _, r := range []NoteRequest{{Task: "release"}, {NoteID: "nt_1"}} {
		if got, err := read(r); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected current view: %#v, %v", got, err)
		}
	}
	want["valid_at"] = noteTime(11)
	want["version"] = map[string]any{
		"sequence": int64(3), "valid_from": noteTime(11), "valid_until": noteTime(15), "recorded_at": noteTime(20),
		"author": map[string]any{"kind": "assistant", "account_id": "ca_1"},
	}
	want["untrusted_data"] = map[string]any{"task": "release", "author_name": "<person>", "connector": "read me", "text": "past"}
	if got, err := read(NoteRequest{Task: "release", ValidAt: noteTime(11)}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("correction not returned with its own attribution: %#v, %v", got, err)
	}
	delete(want, "version")
	want["state"], want["valid_at"], want["recorded_at"] = "no_fact", noteTime(20), noteTime(0)
	want["untrusted_data"] = map[string]any{"task": "release"}
	if got, err := read(NoteRequest{Task: "release", RecordedAt: noteTime(0)}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("no_fact leaked revision data: %#v, %v", got, err)
	}

	if err := editFixtureHistory(t, s, w, 3, noteEdit{author: noteAuthor{kind: "person", id: "ca_1", display: "Ann"}}); err != nil {
		t.Fatal(err)
	}
	item := list()
	if item["state"] != "withdrawn" || item["bytes"] != nil || item["head_sequence"] != int64(4) {
		t.Fatalf("withdrawal should keep its key without a body length: %v", item)
	}
	w.limit = 1 // Tightened before physical cleanup. The two latest revisions tie.
	got, err := read(NoteRequest{Task: "release", RecordedAt: noteTime(20)})
	if err != nil || got["state"] != "withdrawn" || got["earliest"] != noteTime(20) ||
		!reflect.DeepEqual(got["untrusted_data"], map[string]any{"task": "release", "author_name": "Ann"}) {
		t.Fatalf("withdrawal at the inclusive boundary: %v, %v", got, err)
	}
	expectFields(t, got["version"].(map[string]any), map[string]any{"sequence": int64(4), "author": map[string]any{"kind": "person", "account_id": "ca_1"}})
	_, err = read(NoteRequest{Task: "release", ValidAt: noteTime(19)})
	if noteRefusal(t, err, "history_expired")["earliest"] != noteTime(20) {
		t.Fatal("wrong floor before the count sweep")
	}
	for _, r := range []NoteRequest{{Task: "release", ValidAt: "bad"}, {Task: "release", RecordedAt: "bad"}, {Task: "release", ValidAt: noteTime(21)}} {
		_, err = read(r)
		noteRefusal(t, err, "bad_request")
	}
}

func TestNoteListCursorAndGeneration(t *testing.T) {
	s, _ := mutationFixture(t)
	o := noteOwner{id: "r"}
	w := noteWindow{observedMS: 10, limit: 100}
	list := func(owner noteOwner, before string) (map[string]any, error) {
		return noteReadSnapshot(t, s, func(tx *transaction) (map[string]any, error) {
			gen, err := tx.noteMutationScope(owner, s.stream)
			if err != nil {
				return nil, err
			}
			return tx.listNotes(owner, w, true, gen, before)
		})
	}
	gen := currentNoteGeneration(t, s, o)
	empty, err := list(o, "")
	if err != nil || !reflect.DeepEqual(empty, map[string]any{"stream": s.stream, "can_record": true, "creation_generation": gen, "handoffs": []map[string]any{}}) {
		t.Fatalf("empty list should permit the first creation: %v, %v", empty, err)
	}
	for i := 16; i >= 0; i-- {
		saved, err := fixtureSave(t, s, o, noteMutation{name: fmt.Sprintf("task-%02d", i), stream: s.stream, generation: gen}, new("body"))
		if err != nil {
			t.Fatal(err)
		}
		gen = saved.generation
	}
	first, err := list(o, "")
	if err != nil || first["creation_generation"] != gen || len(first["handoffs"].([]map[string]any)) != 16 {
		t.Fatalf("first page: %v, %v", first, err)
	}
	for i, item := range first["handoffs"].([]map[string]any) {
		if item["untrusted_data"].(map[string]any)["task"] != fmt.Sprintf("task-%02d", i) {
			t.Fatalf("incorrect order at %d: %v", i, item)
		}
	}
	cursor := first["next"].(string)
	if cursor == "" || strings.Contains(cursor, "task") {
		t.Fatal("cursor missing or contains a task")
	}
	saved, err := fixtureSave(t, s, o, noteMutation{name: "earlier", stream: s.stream, generation: gen}, new("another"))
	if err != nil {
		t.Fatal(err)
	}
	last, err := list(o, cursor)
	if err != nil || last["creation_generation"] != saved.generation || last["next"] != nil {
		t.Fatalf("last page did not refresh the generation: %v, %v", last, err)
	}
	items := last["handoffs"].([]map[string]any)
	if len(items) != 1 || items[0]["untrusted_data"].(map[string]any)["task"] != "task-16" {
		t.Fatalf("cursor moved after insertion before the page: %v", items)
	}
	for _, other := range []noteOwner{{id: "r2"}, {id: "a", preferences: true}} {
		_, err := list(other, cursor)
		noteRefusal(t, err, "bad_request")
	}
	anchor := first["handoffs"].([]map[string]any)[15]["note_id"].(string)
	if _, err := fixtureDeletion(t, s, o, noteMutation{noteID: anchor, stream: s.stream, expectedHead: 1}); err != nil {
		t.Fatal(err)
	}
	_, err = list(o, cursor)
	noteRefusal(t, err, "bad_request")
}

func TestNoteReadScopeAndDeletion(t *testing.T) {
	s, _ := mutationFixture(t)
	repo, prefs := noteOwner{id: "r"}, noteOwner{id: "a", preferences: true}
	w := noteWindow{observedMS: 10, limit: 100}
	create := func(o noteOwner, body string) noteHead {
		m := noteMutation{stream: s.stream, generation: currentNoteGeneration(t, s, o), name: "same"}
		saved, err := fixtureSave(t, s, o, m, &body)
		if err != nil {
			t.Fatal(err)
		}
		return saved.head
	}
	project := create(repo, "project text")
	personal := create(prefs, "personal text")
	read := func(o noteOwner, r NoteRequest) (map[string]any, error) {
		return noteReadSnapshot(t, s, func(tx *transaction) (map[string]any, error) {
			return tx.readNote(o, w, true, r)
		})
	}
	got, err := read(prefs, NoteRequest{Name: "same"})
	if err != nil || got["note_id"] != personal.id || got["can_record"] != true ||
		!reflect.DeepEqual(got["untrusted_data"], map[string]any{"name": "same", "text": "personal text", "author_name": ""}) {
		t.Fatalf("wrong preference: %v, %v", got, err)
	}
	gen := currentNoteGeneration(t, s, prefs)
	page, err := noteReadSnapshot(t, s, func(tx *transaction) (map[string]any, error) {
		return tx.listNotes(prefs, w, true, gen, "")
	})
	if err != nil || page["handoffs"] != nil || page["creation_generation"] != gen {
		t.Fatalf("preference page: %v, %v", page, err)
	}
	items := page["preferences"].([]map[string]any)
	if len(items) != 1 || items[0]["note_id"] != personal.id || items[0]["untrusted_data"].(map[string]any)["name"] != "same" {
		t.Fatalf("unexpected preference list: %v", items)
	}
	for _, test := range []struct {
		owner noteOwner
		id    string
	}{
		{repo, personal.id}, {prefs, project.id}, {noteOwner{id: "r2"}, project.id},
		{noteOwner{id: "b", preferences: true}, personal.id}, {repo, "missing"},
	} {
		_, err := read(test.owner, NoteRequest{NoteID: test.id, ValidAt: noteTime(11)})
		if len(noteRefusal(t, err, "not_found")) != 0 {
			t.Fatal("an invisible note exposed history bounds")
		}
	}
	if _, err := fixtureDeletion(t, s, repo, noteMutation{stream: s.stream, noteID: project.id, expectedHead: 1}); err != nil {
		t.Fatal(err)
	}
	create(repo, "replacement")
	_, err = read(repo, NoteRequest{NoteID: project.id, RecordedAt: noteTime(10)})
	noteRefusal(t, err, "not_found")
}

func TestNoteReadWithUncommittedWriter(t *testing.T) {
	s, _, _ := historyFixture(t)
	o := noteOwner{id: "r"}
	w := noteWindow{observedMS: 2, limit: 100}
	read := func() string {
		t.Helper()
		got, err := noteReadSnapshot(t, s, func(tx *transaction) (map[string]any, error) {
			return tx.readNote(o, w, true, NoteRequest{Task: "release"})
		})
		if err != nil {
			t.Fatal(err)
		}
		return got["untrusted_data"].(map[string]any)["text"].(string)
	}
	if err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
		m := noteMutation{stream: s.stream, noteID: "nt_1", expectedHead: 1}
		if _, err := tx.saveNote(o, m, w, noteEdit{author: noteAuthor{kind: "person", id: "ca_1"}, body: new("B")}); err != nil {
			return err
		}
		if got := read(); got != "A" {
			t.Fatalf("uncommitted edit was visible: %q", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "B" {
		t.Fatalf("committed edit was invisible: %q", got)
	}
}

func TestNoteReadFaults(t *testing.T) {
	s, file := mutationFixture(t)
	o := noteOwner{id: "r"}
	w := noteWindow{observedMS: 10, limit: 100}
	gen := currentNoteGeneration(t, s, o)
	var anchor string
	for _, name := range []string{"a", "b", "c"} {
		saved, err := fixtureSave(t, s, o, noteMutation{stream: s.stream, generation: gen, name: name}, new("content"))
		if err != nil {
			t.Fatal(err)
		}
		if name == "a" {
			anchor = saved.head.id
		}
		gen = saved.generation
	}
	f := installFaultDriver(t, s, file)
	before := tableState(t, s, noteHistoryTables)
	for _, list := range []bool{false, true} {
		query := func(tx *transaction) (map[string]any, error) {
			if list {
				return tx.listNotes(o, w, true, gen, anchor)
			}
			return tx.readNote(o, w, true, NoteRequest{Task: "b"})
		}
		f.count, f.trace = 0, nil
		want, err := noteReadSnapshot(t, s, query)
		if err != nil || want["stream"] != s.stream {
			t.Fatalf("initial query failed: %v", err)
		}
		trace := append([]string(nil), f.trace...)
		for i, stmt := range trace {
			f.at, f.count, f.trace = i+1, 0, nil
			_, err := noteReadSnapshot(t, s, query)
			f.at = 0
			if !errors.Is(err, errStorageFault) {
				t.Fatalf("fault at %s returned %v", stmt, err)
			}
		}
		got, err := noteReadSnapshot(t, s, query)
		if err != nil || !reflect.DeepEqual(got, want) || tableState(t, s, noteHistoryTables) != before {
			t.Fatalf("read failed to recover or changed note data: %v", err)
		}
	}
}
