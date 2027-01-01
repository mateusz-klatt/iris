package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

func expectClosedNoteScope(t *testing.T, s *Store, ctx context.Context, op string, req NoteRequest, reason string) {
	t.Helper()
	out, err := s.Notes(ctx, op, req)
	machineTestError(t, err, "scope_closed", reason)
	if out != nil {
		t.Fatal("returned data from a closed scope", out)
	}
}

func TestNoteScopeAdmission(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	operator := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, newSessionAccount(t, s, "admin", "operator")))
	member := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, h.member))
	host := WithAuthorization(t.Context(), h.home)
	repo := h.repos["alpha"]
	refuseNote(t, s, t.Context(), "handoffs/purge", NoteRequest{}, "unauthorized")
	for _, tc := range []struct {
		op string
		r  NoteRequest
	}{
		{"handoffs/sharing", NoteRequest{RepositoryID: repo, Sharing: "off"}},
		{"handoffs/sharing", NoteRequest{RepositoryID: repo, Stream: s.stream, Sharing: "write"}},
		{"handoffs/sharing", NoteRequest{RepositoryID: repo, Stream: s.stream, Sharing: "read", CreationGeneration: "old"}},
		{"preferences/sharing", NoteRequest{Stream: s.stream, Sharing: "off"}},
		{"handoffs/purge/preview", NoteRequest{}},
		{"handoffs/purge/preview", NoteRequest{RepositoryID: repo, Task: "one"}},
		{"preferences/purge/preview", NoteRequest{RepositoryID: repo}},
		{"handoffs/purge", NoteRequest{RepositoryID: repo, Stream: s.stream}},
		{"preferences/purge", NoteRequest{CreationGeneration: "old"}},
		{"preferences/purge", NoteRequest{Stream: s.stream, CreationGeneration: "old", NoteID: "one"}},
	} {
		refuseNote(t, s, operator, tc.op, tc.r, "bad_request")
	}
	refuseNote(t, s, operator, "handoffs/sharing", NoteRequest{RepositoryID: "unknown", Stream: s.stream, Sharing: "off"}, "notes_off")
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	execAll(t, s, "UPDATE RepositoryNoteScope SET pending='purge'")
	for _, tc := range []struct {
		op string
		r  NoteRequest
	}{
		{"handoffs/sharing", NoteRequest{Stream: s.stream, Sharing: "off"}},
		{"handoffs/purge/preview", NoteRequest{}},
		{"handoffs/purge", NoteRequest{Stream: s.stream, CreationGeneration: "old"}},
	} {
		// Visibility and operator rights precede closure, even for an rw member.
		r := tc.r
		r.RepositoryID = h.repos["gamma"]
		refuseNote(t, s, member, tc.op, r, "not_found")
		for _, k := range []string{"alpha", "beta"} {
			r.RepositoryID = h.repos[k]
			refuseNote(t, s, member, tc.op, r, "forbidden")
		}
		refuseNote(t, s, host, tc.op, r, "forbidden")
		expectClosedNoteScope(t, s, operator, tc.op, r, "purge")
	}
	execAll(t, s, "UPDATE RepositoryNoteScope SET pending='retire'")
	refuseNote(t, s, operator, "handoffs/purge/preview", NoteRequest{RepositoryID: repo}, "not_found")
}

func TestNoteScopeSharing(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	ctx := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, newSessionAccount(t, s, "admin", "operator")))
	host := WithAuthorization(t.Context(), h.home)
	agent := noteActor(h.open(t, "alpha"))
	repo := NoteRequest{RepositoryID: h.repos["alpha"]}
	req := NoteRequest{RepositoryID: repo.RepositoryID, Stream: s.stream, Sharing: "read"}
	first := callNote(t, s, ctx, "handoffs/list", repo)
	old := first["creation_generation"].(string)
	before := s.Changes()
	change := func(value string) {
		t.Helper()
		req.Sharing = value
		out := callNote(t, s, ctx, "handoffs/sharing", req)
		page := callNote(t, s, ctx, "handoffs/list", repo)
		if len(out) != 2 || out["stream"] != s.stream || out["creation_generation"] == old || out["creation_generation"] != page["creation_generation"] ||
			page["sharing"] != value || page["sharing_review"] != false || page["can_record"] != true || s.Changes() != before {
			t.Fatalf("sharing changed browser rights, woke peers or lost its generation: %v %v", out, page)
		}
		old = out["creation_generation"].(string)
	}
	change("read")
	if page := callNote(t, s, host, "handoffs/list", agent); page["can_record"] != false {
		t.Fatal("host retained updates", page)
	}
	change("off")
	refuseNote(t, s, host, "handoffs/list", agent, "forbidden")
	execAll(t, s, "UPDATE RepositoryNoteScope SET sharing_review=1 WHERE repository_id='"+repo.RepositoryID+"'")
	change("off")
	change("update")
	if page := callNote(t, s, host, "handoffs/list", agent); page["can_record"] != true {
		t.Fatal("host did not regain updates", page)
	}
	delayed := NoteRequest{RepositoryID: repo.RepositoryID, Task: "later", Text: "old request", Stream: s.stream, CreationGeneration: first["creation_generation"].(string)}
	refuseNote(t, s, ctx, "handoffs/record", delayed, "stale_generation")
	req.Sharing, req.Stream = "off", "old"
	refuseNote(t, s, ctx, "handoffs/sharing", req, "stale_stream")
	if currentNoteGeneration(t, s, noteOwner{id: repo.RepositoryID}) != old {
		t.Fatal("stale request changed sharing")
	}
}

func TestNoteScopeSharingRechecksDirection(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	ctx := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, newSessionAccount(t, s, "admin", "operator")))
	req := NoteRequest{RepositoryID: h.repos["alpha"], Stream: s.stream, Sharing: "read"}
	execAll(t, s, "UPDATE NotePolicy SET committed_day_ms=committed_day_ms-86400000")
	// While the writer waits, someone turns sharing off. Requesting read
	// now widens access and must wait for the next day to commit.
	queued := withLockObserver(ctx, lockObserver{beforeLock: func() {
		stop := req
		stop.Sharing = "off"
		callNote(t, s, ctx, "handoffs/sharing", stop)
	}, afterUnlock: func(time.Duration, time.Duration) {}})
	refuseNote(t, s, queued, "handoffs/sharing", req, "temporarily_unavailable")
	if count(t, s, "SELECT count(*) FROM RepositoryNoteScope WHERE repository_id=? AND mcp_read=0", req.RepositoryID) != 1 {
		t.Fatal("stalled clock allowed sharing to widen")
	}
	req.RepositoryID = h.repos["beta"]
	callNote(t, s, ctx, "handoffs/sharing", req)
	req.Sharing = "update"
	refuseNote(t, s, ctx, "handoffs/sharing", req, "temporarily_unavailable")
	req.Sharing = "off"
	callNote(t, s, ctx, "handoffs/sharing", req)
	execAll(t, s, "UPDATE RepositoryNoteScope SET isolated=1,mcp_read=0,mcp_update=0,sharing_review=1")
	expectClosedNoteScope(t, s, ctx, "handoffs/sharing", req, "isolated")
}

func previewNotePurge(t *testing.T, s *Store, ctx context.Context, scope string, r NoteRequest, n int) NoteRequest {
	t.Helper()
	out := callNote(t, s, ctx, scope+"/purge/preview", r)
	if len(out) != 3 || out["stream"] != s.stream || out["count"] != n || out["creation_generation"] == "" {
		t.Fatal("wrong preview or additional fields", out)
	}
	r.Stream, r.CreationGeneration = s.stream, out["creation_generation"].(string)
	return r
}

func TestNoteScopePurgeLostResponse(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	account := newSessionAccount(t, s, "admin", "operator")
	ctx := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, account))
	repo := NoteRequest{RepositoryID: h.repos["alpha"]}
	create := func(project, task string) string {
		t.Helper()
		r := NoteRequest{RepositoryID: h.repos[project]}
		page := callNote(t, s, ctx, "handoffs/list", r)
		r.Task, r.Text, r.Stream, r.CreationGeneration = task, "body", s.stream, page["creation_generation"].(string)
		return callNote(t, s, ctx, "handoffs/record", r)["note_id"].(string)
	}
	first := create("alpha", "release")
	other := create("beta", "release")
	callNote(t, s, ctx, "handoffs/record", NoteRequest{RepositoryID: repo.RepositoryID, Stream: s.stream, Text: "second version", NoteID: first, ExpectedHead: 1})
	stale := previewNotePurge(t, s, ctx, "handoffs", repo, 1)
	var second string
	queued := withLockObserver(ctx, lockObserver{beforeLock: func() { second = create("alpha", "tests") }, afterUnlock: func(time.Duration, time.Duration) {}})
	refuseNote(t, s, queued, "handoffs/purge", stale, "stale_generation")
	stale.Stream = "former"
	refuseNote(t, s, ctx, "handoffs/purge", stale, "stale_stream")
	if second == "" || count(t, s, "SELECT count(*) FROM NoteDeletion") != 0 {
		t.Fatal("stale confirmation changed the scope")
	}
	// A paused day cannot postpone a deletion. Count notes, not revisions.
	execAll(t, s, "UPDATE NotePolicy SET committed_day_ms=committed_day_ms-86400000")
	req := previewNotePurge(t, s, ctx, "handoffs", repo, 2)
	before := s.Changes()
	out := callNote(t, s, ctx, "handoffs/purge", req)
	if len(out) != 1 || out["stream"] != s.stream || before != s.Changes() {
		t.Fatal("unexpected response or wake after purge", out)
	}
	if count(t, s, "SELECT count(*) FROM NoteDeletion WHERE action='purge' AND actor_id=? AND deleted_ms=? AND note_id IN (?,?)", account.ID, h.clock.Now().UnixMilli(), first, second) != 2 ||
		count(t, s, "SELECT count(*) FROM ScopedNote") != 3 || count(t, s, "SELECT count(*) FROM NoteRevision") != 4 {
		t.Fatal("purge did not audit the scope before starting the bounded drain")
	}
	var pendingGeneration string
	if err := s.db.QueryRow("SELECT generation FROM RepositoryNoteScope WHERE repository_id=? AND pending='purge'", repo.RepositoryID).Scan(&pendingGeneration); err != nil || pendingGeneration == req.CreationGeneration {
		t.Fatal("confirmation failed to consume generation", err)
	}
	for i := 0; i < 2; i++ {
		expectClosedNoteScope(t, s, ctx, "handoffs/purge", req, "purge")
		expectClosedNoteScope(t, s, ctx, "handoffs/purge/preview", repo, "purge")
		expectClosedNoteScope(t, s, ctx, "handoffs/list", repo, "purge")
		if done, err := drainMaintenanceNote(t, s); err != nil || !done {
			t.Fatal("drain", err)
		}
	}
	next := previewNotePurge(t, s, ctx, "handoffs", repo, 0)
	if next.CreationGeneration == pendingGeneration || next.CreationGeneration == req.CreationGeneration {
		t.Fatal("empty scope reused a consumed generation")
	}
	execAll(t, s, "UPDATE NotePolicy SET committed_day_ms=committed_day_ms+86400000")
	later := create("alpha", "release")
	refuseNote(t, s, ctx, "handoffs/purge", req, "stale_generation")
	if count(t, s, "SELECT count(*) FROM NoteRevision WHERE note_id IN (?,?)", other, later) != 2 ||
		count(t, s, "SELECT count(*) FROM NoteRevision") != 2 || count(t, s, "SELECT count(*) FROM NoteDeletion") != 2 {
		t.Fatal("purge reached another scope, retained a version or deleted a later note")
	}
}

func TestNoteScopePurgeDuringRecovery(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	ctx := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, h.member))
	operator := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, newSessionAccount(t, s, "admin", "operator")))
	repo := NoteRequest{RepositoryID: h.repos["alpha"]}
	for _, person := range []context.Context{ctx, operator} {
		gen := callNote(t, s, person, "preferences/list", NoteRequest{})["creation_generation"].(string)
		callNote(t, s, person, "preferences/record", NoteRequest{Name: "language", Text: "en", Stream: s.stream, CreationGeneration: gen})
	}
	execAll(t, s, "UPDATE NotePolicy SET recovery_pending=1", "UPDATE AccountNoteScope SET isolated=1",
		"UPDATE RepositoryNoteScope SET isolated=1,mcp_read=0,mcp_update=0,sharing_review=1")
	s.notes.enabled.Store(false)
	personal := previewNotePurge(t, s, ctx, "preferences", NoteRequest{}, 1)
	refuseNote(t, s, operator, "preferences/purge", personal, "stale_generation")
	callNote(t, s, ctx, "preferences/purge", personal)
	expectClosedNoteScope(t, s, ctx, "preferences/purge/preview", NoteRequest{}, "purge")
	project := previewNotePurge(t, s, operator, "handoffs", repo, 0)
	callNote(t, s, operator, "handoffs/purge", project)
	for range 2 {
		if changed, err := drainMaintenanceNote(t, s); err != nil || !changed {
			t.Fatal("purge did not finish", err)
		}
	}
	previewNotePurge(t, s, ctx, "preferences", NoteRequest{}, 0)
	previewNotePurge(t, s, operator, "preferences", NoteRequest{}, 1)
	if count(t, s, "SELECT count(*) FROM NoteDeletion WHERE actor_id=? AND action='purge'", h.member.ID) != 1 {
		t.Fatal("preference deletion was not attributed to the account")
	}
	s.notes.enabled.Store(true)
	expectClosedNoteScope(t, s, ctx, "preferences/list", NoteRequest{}, "recovery_pending")
	expectClosedNoteScope(t, s, operator, "handoffs/list", repo, "recovery_pending")
	previewNotePurge(t, s, operator, "handoffs", repo, 0)
	execAll(t, s, "UPDATE NotePolicy SET recovery_pending=0")
	callNote(t, s, ctx, "preferences/list", NoteRequest{})
	expectClosedNoteScope(t, s, operator, "preferences/list", NoteRequest{}, "isolated")
	page := callNote(t, s, operator, "handoffs/list", repo)
	if page["sharing_review"] != true || page["sharing"] != "off" {
		t.Fatal("purge lifted sharing review", page)
	}
	expectClosedNoteScope(t, s, operator, "handoffs/list", NoteRequest{RepositoryID: h.repos["beta"]}, "isolated")
}

func TestNoteScopeFailuresAreAtomic(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	principal := consoleTestPrincipal(t, s, h.member)
	ctx := WithAuthorization(t.Context(), principal)
	gen := callNote(t, s, ctx, "preferences/list", NoteRequest{})["creation_generation"].(string)
	callNote(t, s, ctx, "preferences/record", NoteRequest{Name: "test", Text: "saved", Stream: s.stream, CreationGeneration: gen})
	req := previewNotePurge(t, s, ctx, "preferences", NoteRequest{}, 1)
	for _, q := range []string{"INSERT ON NoteDeletion", "UPDATE ON AccountNoteScope"} {
		execAll(t, s, "CREATE TRIGGER stop_purge BEFORE "+q+" BEGIN SELECT RAISE(ABORT,'storage unavailable'); END;")
		out, err := s.Notes(ctx, "preferences/purge", req)
		if out != nil || err == nil || !strings.Contains(err.Error(), "storage unavailable") {
			t.Fatal("lost storage failure", out, err)
		}
		execAll(t, s, "DROP TRIGGER stop_purge")
		if previewNotePurge(t, s, ctx, "preferences", NoteRequest{}, 1) != req || count(t, s, "SELECT count(*) FROM NoteDeletion") != 0 {
			t.Fatal("failed purge changed the generation, pending flag or audit")
		}
	}
	queued := withLockObserver(ctx, lockObserver{beforeLock: func() {
		if err := s.DeleteConsoleSession(t.Context(), principal.SessionDigest); err != nil {
			t.Fatal(err)
		}
	}, afterUnlock: func(time.Duration, time.Duration) {}})
	refuseNote(t, s, queued, "preferences/purge", req, "unauthorized")
	newCtx := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, h.member))
	if previewNotePurge(t, s, newCtx, "preferences", NoteRequest{}, 1) != req {
		t.Fatal("revoked session purged a preference")
	}
	execAll(t, s, "ALTER TABLE ScopedNote RENAME TO unavailable_notes")
	if out, err := s.Notes(newCtx, "preferences/purge/preview", NoteRequest{}); out != nil || err == nil || !strings.Contains(err.Error(), "no such table") {
		t.Fatal("preview hid a failed count", out, err)
	}
}

func TestNoteScopeOperatorRightsStayWithTheBrowser(t *testing.T) {
	f := newConnectorFixture(t)
	s := f.s
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 1).AccessToken, connectorTestResource)
	setNoteAccessScopes(t, f, p, "iris.read iris.handoffs.read iris.handoffs.update")
	execAll(t, s, "UPDATE ConsoleAccount SET role='operator' WHERE id='"+f.account.ID+"'")
	assistant := WithAuthorization(t.Context(), p)
	browser := WithAuthorization(t.Context(), f.person)
	repo := NoteRequest{RepositoryID: f.repo}
	confirm := previewNotePurge(t, s, browser, "handoffs", repo, 0)
	own := previewNotePurge(t, s, browser, "preferences", NoteRequest{}, 0)
	share := NoteRequest{RepositoryID: f.repo, Stream: s.stream, Sharing: "off"}
	for op, r := range map[string]NoteRequest{
		"handoffs/sharing": share, "handoffs/purge/preview": repo, "handoffs/purge": confirm,
		"preferences/purge/preview": {}, "preferences/purge": own,
	} {
		refuseNote(t, s, assistant, op, r, "forbidden")
	}

	// The same account keeps its rw grant, but no longer manages the project.
	queued := withLockObserver(browser, lockObserver{beforeLock: func() {
		execAll(t, s, "UPDATE ConsoleAccount SET role='member' WHERE id='"+f.account.ID+"'")
	}, afterUnlock: func(time.Duration, time.Duration) {}})
	refuseNote(t, s, queued, "handoffs/purge", confirm, "forbidden")
	page := callNote(t, s, browser, "handoffs/list", repo)
	if page["creation_generation"] != confirm.CreationGeneration || page["can_manage"] != false || page["can_record"] != true {
		t.Fatal("demoted operator changed the project", page)
	}
}

func TestNoteScopePreviewDoesNotQueueForWriter(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	ctx, cancel := context.WithTimeout(WithAuthorization(t.Context(), consoleTestPrincipal(t, s, h.member)), 3*time.Second)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	previewNotePurge(t, s, ctx, "preferences", NoteRequest{}, 0)
	refuseNote(t, s, ctx, "handoffs/purge/preview", NoteRequest{RepositoryID: h.repos["alpha"]}, "forbidden")
}
