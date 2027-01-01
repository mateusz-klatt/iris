package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

func callNote(t *testing.T, s *Store, ctx context.Context, op string, req NoteRequest) map[string]any {
	t.Helper()
	out, err := s.Notes(ctx, op, req)
	if err != nil || out == nil {
		t.Fatalf("%s: %v, %v", op, out, err)
	}
	return out
}

func refuseNote(t *testing.T, s *Store, ctx context.Context, op string, req NoteRequest, code string) Error {
	t.Helper()
	out, err := s.Notes(ctx, op, req)
	if out != nil {
		t.Fatalf("%s returned data on refusal", op)
	}
	machineTestError(t, err, code, "")
	return *err.(*Error)
}

func TestNotesOff(t *testing.T) {
	s, _, _ := testStore(t)
	ctx := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, newSessionAccount(t, s, "person", "operator")))
	// Credentials precede form. No repository lookup should be necessary to
	// detect a disabled deployment, even for an unknown repository.
	refuseNote(t, s, t.Context(), "handoffs/read", NoteRequest{}, "unauthorized")
	for _, tc := range []struct {
		op string
		r  NoteRequest
	}{
		{"handoffs/list", NoteRequest{RepositoryID: "unknown"}},
		{"handoffs/read", NoteRequest{RepositoryID: "unknown", Task: "private-name"}},
		{"preferences/list", NoteRequest{}},
		{"preferences/read", NoteRequest{Name: "private-name"}},
		{"preferences/record", NoteRequest{Name: "private-name", Text: "private-body", CreationGeneration: "g", Stream: "s"}},
	} {
		e := refuseNote(t, s, ctx, tc.op, tc.r, "notes_off")
		if e.Message != "notes are disabled" || len(e.Details.(map[string]any)) != 0 {
			t.Fatalf("unexpected refusal: %+v", e)
		}
	}
	for _, tc := range []struct {
		op string
		r  NoteRequest
	}{
		{"handoffs/list", NoteRequest{}},
		{"other/read", NoteRequest{}},
		{"preferences/other", NoteRequest{}},
		{"preferences/list", NoteRequest{Name: "key"}},
		{"preferences/list", NoteRequest{RepositoryID: "wrong"}},
		{"preferences/read", NoteRequest{Name: "INVALID"}},
		{"preferences/read", NoteRequest{Name: "key", NoteID: "nt_other"}},
		{"preferences/read", NoteRequest{Name: "key", ValidAt: "2030"}},
		{"preferences/record", NoteRequest{Name: "key", Text: "abc", Stream: "s"}},
		{"preferences/record", NoteRequest{NoteID: "nt_1", ExpectedHead: 1, Text: "abc", Stream: "s", SourceCommit: "short"}},
		{"preferences/record", NoteRequest{Name: "key", Text: "abc", Stream: "s", CreationGeneration: "g", ExpectedHead: 2}},
		{"preferences/record", NoteRequest{NoteID: "nt_1", Text: "abc", Stream: "s", ExpectedHead: 1, ValidFrom: "2025-01-01T00:00:00Z"}},
	} {
		refuseNote(t, s, ctx, tc.op, tc.r, "bad_request")
	}
	host := WithAuthorization(t.Context(), machineTestPrincipal(t, s, "desk", "host"))
	for _, req := range []NoteRequest{{ExecutionID: "ex_1"}, {Generation: 1}, {ExecutionID: "ex_1", Generation: 1, RepositoryID: "other"}} {
		refuseNote(t, s, host, "handoffs/list", req, "bad_request")
	}
	if count(t, s, "SELECT count(*) FROM ScopedNote") != 0 {
		t.Fatal("disabled request wrote a note")
	}
}

func TestNotesHandoffAcrossSessions(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	ctx := WithAuthorization(t.Context(), h.home)
	actor := noteActor(h.open(t, "alpha"))
	browser := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, h.member))
	repo := NoteRequest{RepositoryID: h.repos["alpha"]}
	list := callNote(t, s, ctx, "handoffs/list", actor)
	if list["can_record"] != true || list["stream"] != s.stream || len(list["handoffs"].([]map[string]any)) != 0 || list["sharing"] != nil {
		t.Fatal("unexpected MCP page", list)
	}
	changed := s.Changes()
	create := actor
	create.Stream, create.CreationGeneration = s.stream, list["creation_generation"].(string)
	create.Task, create.Text, create.SourceCommit = "release", "handoff", strings.Repeat("a", 40)
	first := callNote(t, s, ctx, "handoffs/record", create)
	id := first["note_id"].(string)
	if first["head_sequence"] != int64(1) || first["recorded_at"] != noteTime(h.clock.Now().UnixMilli()) || first["creation_generation"] == create.CreationGeneration || first["stream"] != s.stream {
		t.Fatal("invalid acknowledgement", first)
	}
	refuseNote(t, s, ctx, "handoffs/record", create, "conflict")
	page := callNote(t, s, browser, "handoffs/list", repo)
	if page["sharing"] != "update" || page["sharing_review"] != false || page["can_manage"] != false || page["creation_generation"] != first["creation_generation"] {
		t.Fatal("unexpected console metadata", page)
	}
	read := repo
	read.NoteID = id
	out := callNote(t, s, browser, "handoffs/read", read)
	if out["untrusted_data"].(map[string]any)["text"] != "handoff" || out["version"].(map[string]any)["author"].(map[string]any)["kind"] != "agent" {
		t.Fatal("browser did not receive agent handoff", out)
	}
	update := repo
	update.Stream, update.NoteID, update.ExpectedHead, update.Text = s.stream, id, 1, "reviewed"
	second := callNote(t, s, browser, "handoffs/record", update)
	if second["head_sequence"] != int64(2) || second["creation_generation"] != nil || second["note_id"] != id {
		t.Fatal(second)
	}
	refuseNote(t, s, browser, "handoffs/record", update, "conflict")
	actor.Task = "release"
	out = callNote(t, s, ctx, "handoffs/read", actor)
	if out["untrusted_data"].(map[string]any)["text"] != "reviewed" || out["head_sequence"] != int64(2) || s.Changes() != changed {
		t.Fatal("incorrect handoff or a global wake", out)
	}
}

func TestNotesPersonalAndRecheck(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	ctx := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, h.member))
	person := callNote(t, s, ctx, "preferences/list", NoteRequest{})
	create := NoteRequest{Stream: s.stream, Name: "language", Text: "pl", CreationGeneration: person["creation_generation"].(string)}
	if person["sharing"] != nil || person["can_record"] != true {
		t.Fatal(person)
	}
	out := callNote(t, s, ctx, "preferences/record", create)
	operator := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, newSessionAccount(t, s, "operator", "operator")))
	refuseNote(t, s, operator, "preferences/read", NoteRequest{NoteID: out["note_id"].(string)}, "not_found")
	if got := callNote(t, s, ctx, "preferences/read", NoteRequest{Name: "language"}); got["untrusted_data"].(map[string]any)["text"] != "pl" {
		t.Fatal(got)
	}
	// The role can change between the read snapshot and acquiring the writer.
	// Its refusal must take precedence over a stale stream.
	repo := NoteRequest{RepositoryID: h.repos["alpha"], Task: "task", Stream: "old", Text: "text", CreationGeneration: "old"}
	writes := 0
	recheck := withLockObserver(ctx, lockObserver{beforeLock: func() { writes++; h.grant(t, "alpha", "ro") }, afterUnlock: func(time.Duration, time.Duration) {}})
	refuseNote(t, s, recheck, "handoffs/record", repo, "forbidden")
	if writes != 1 || count(t, s, "SELECT count(*) FROM ScopedNote WHERE kind='handoff'") != 0 {
		t.Fatal("write skipped second authorization")
	}
	refuseNote(t, s, ctx, "handoffs/record", repo, "forbidden")
}

func TestNotesQuietConnectorWriteAndRollback(t *testing.T) {
	f := newConnectorFixture(t)
	s := f.s
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 1).AccessToken, connectorTestResource)
	setNoteAccessScopes(t, f, p, "iris.read iris.handoffs.read iris.handoffs.update")
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	ctx := WithAuthorization(t.Context(), p)
	page := callNote(t, s, ctx, "handoffs/list", NoteRequest{RepositoryID: f.repo})
	req := NoteRequest{RepositoryID: f.repo, Stream: s.stream, Task: "task", Text: "handoff", CreationGeneration: page["creation_generation"].(string)}
	// A refused clock update or audit insert rolls back content and generation.
	for _, q := range []string{"UPDATE ON ConnectorRequestExpiry", "INSERT ON ConsoleAction"} {
		f.clock.advance(time.Millisecond)
		execAll(t, s, "CREATE TRIGGER stop_note BEFORE "+q+" BEGIN SELECT RAISE(ABORT,'storage unavailable'); END;")
		out, err := s.Notes(ctx, "handoffs/record", req)
		if out != nil || err == nil || !strings.Contains(err.Error(), "storage unavailable") || count(t, s, "SELECT count(*) FROM ScopedNote") != 0 {
			t.Fatalf("%s: %v %v", q, out, err)
		}
		execAll(t, s, "DROP TRIGGER stop_note")
	}
	changed := s.Changes()
	callNote(t, s, ctx, "handoffs/record", req)
	var actor, client string
	if err := s.db.QueryRow("SELECT actor_account_id,actor_connector FROM ConsoleAction WHERE action='record_handoff'").Scan(&actor, &client); err != nil || actor != f.account.ID || client != f.client.Name || s.Changes() != changed {
		t.Fatalf("wrong connector audit or global wake: %s %s %v", actor, client, err)
	}
}

func TestNotesReadAndRefusalsNeverWaitForTheWriter(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	p := consoleTestPrincipal(t, s, h.member)
	changed := s.Changes()
	before := databaseState(t, s)
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(WithAuthorization(t.Context(), p), 3*time.Second)
	defer cancel()
	req := NoteRequest{RepositoryID: h.repos["beta"]}
	page := callNote(t, s, ctx, "handoffs/list", req)
	if page["can_record"] != false || page["creation_generation"] != nil {
		t.Fatal(page)
	}
	req.Task = "absent"
	refuseNote(t, s, ctx, "handoffs/read", req, "not_found")
	req.Stream, req.Text, req.CreationGeneration = s.stream, "body", "unknown"
	refuseNote(t, s, ctx, "handoffs/record", req, "forbidden")
	if changed != s.changed || before != databaseState(t, s) {
		t.Fatal("reads or preflight mutated durable state")
	}
}

func TestNotesCursorDoesNotCarryRights(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	ctx := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, h.member))
	repo := NoteRequest{RepositoryID: h.repos["alpha"]}
	page := callNote(t, s, ctx, "handoffs/list", repo)
	req := repo
	req.Text, req.Stream = "handoff", s.stream
	for _, letter := range "abcdefghijklmnopq" {
		req.Task = string(letter)
		req.CreationGeneration = page["creation_generation"].(string)
		page = callNote(t, s, ctx, "handoffs/record", req)
	}
	first := callNote(t, s, ctx, "handoffs/list", repo)
	cursor := first["next"].(string)
	execAll(t, s, "DELETE FROM ConsoleRepositoryAccess")
	for _, pos := range []string{cursor, "missing"} {
		repo.Before = pos
		e := refuseNote(t, s, ctx, "handoffs/list", repo, "not_found")
		if len(e.Details.(map[string]any)) != 0 {
			t.Fatal("cursor disclosed scope metadata")
		}
	}
	h.grant(t, "alpha", "ro")
	repo.Before = cursor
	last := callNote(t, s, ctx, "handoffs/list", repo)
	entries := last["handoffs"].([]map[string]any)
	if last["can_record"] != false || last["creation_generation"] != nil || len(entries) != 1 || entries[0]["untrusted_data"].(map[string]any)["task"] != "q" {
		t.Fatal("stale authorization or position on second page", last)
	}
}
