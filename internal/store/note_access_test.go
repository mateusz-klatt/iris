package store

import (
	"encoding/hex"
	"testing"
)

func noteAccessSnapshot(t *testing.T, s *Store, p Principal, op string, r NoteRequest) (noteAccess, error) {
	t.Helper()
	var a noteAccess
	err := s.readTransact(t.Context(), func(tx *transaction) error {
		c, err := tx.noteCredential(p, op)
		if err != nil {
			return err
		}
		a, err = tx.noteAccess(c, op, r)
		return err
	})
	return a, err
}

func expectNoteAccess(t *testing.T, s *Store, p Principal, op string, r NoteRequest) noteAccess {
	t.Helper()
	a, err := noteAccessSnapshot(t, s, p, op, r)
	if err != nil {
		t.Fatalf("%s for %s: %v", op, p.Kind, err)
	}
	if a.canRecord != (a.generation != "") {
		t.Fatalf("%s for %s: creation generation disagrees with write access", op, p.Kind)
	}
	return a
}

func denyNoteAccess(t *testing.T, s *Store, p Principal, op string, r NoteRequest, code, reason string) {
	t.Helper()
	a, err := noteAccessSnapshot(t, s, p, op, r)
	machineTestError(t, err, code, reason)
	if a != (noteAccess{}) {
		t.Fatalf("%s returned metadata on refusal", op)
	}
}

func noteActor(r Request) NoteRequest {
	return NoteRequest{ExecutionID: r.ExecutionID, Generation: r.Generation}
}

func TestNoteAccessHost(t *testing.T) {
	s, _, _ := testStore(t)
	actor, registered := session(t, s, 1)
	r := noteActor(actor)
	host := machineTestPrincipal(t, s, "desk", "host")
	unbound := machineTestPrincipal(t, s, "legacy", "")
	denyNoteAccess(t, s, Principal{}, "handoffs/list", r, "unauthorized", "")
	for _, p := range []Principal{{Kind: OwnerPrincipal}, unbound} {
		denyNoteAccess(t, s, p, "handoffs/list", r, "unauthorized", "host_binding_required")
	}
	mixed := host
	mixed.SessionDigest = make([]byte, 32)
	denyNoteAccess(t, s, mixed, "handoffs/list", r, "forbidden", "")
	for _, op := range []string{"preferences/list", "preferences/read", "preferences/record", "handoffs/delete", "handoffs/correct"} {
		denyNoteAccess(t, s, host, op, r, "forbidden", "")
	}
	first := expectNoteAccess(t, s, host, "handoffs/list", r)
	agent := registered["agent"].(map[string]any)
	if first.owner != (noteOwner{id: registered["repository_id"].(string)}) || first.canManage || !first.canRecord || first.rateKey != "execution:"+r.ExecutionID ||
		first.author.kind != "agent" || first.author.agentID != agent["id"] || first.author.executionID != r.ExecutionID || first.author.display != agent["name"] ||
		first.author.client != "codex" || first.author.id == "" || first.author.id == "desk" || first.author.id == hex.EncodeToString(host.CredentialDigest) {
		t.Fatal("local author, credential reference, or scope does not match the session")
	}
	if write := expectNoteAccess(t, s, host, "handoffs/record", r); write != first {
		t.Fatal("a second check of this session changed the writer")
	}
	if _, err := s.RevokeToken(t.Context(), "desk"); err != nil {
		t.Fatal(err)
	}
	denyNoteAccess(t, s, host, "handoffs/read", r, "unauthorized", "")
	replacement := machineTestPrincipal(t, s, "desk", "host")
	second := expectNoteAccess(t, s, replacement, "handoffs/record", r)
	if second.author.id == first.author.id || second.rateKey != first.rateKey {
		t.Fatal("reusing a name must change the credential reference and preserve the execution quota")
	}
}

func TestNoteAccessLiveExecution(t *testing.T) {
	s, _, _ := testStore(t)
	host := machineTestPrincipal(t, s, "desk", "host")
	other := machineTestPrincipal(t, s, "office", "office")
	actor, _ := session(t, s, 1)
	r := noteActor(actor)
	denyNoteAccess(t, s, other, "handoffs/list", r, "unauthorized", "execution_unavailable")
	denyNoteAccess(t, s, host, "handoffs/list", NoteRequest{ExecutionID: "ex_missing", Generation: 1}, "unauthorized", "execution_unavailable")
	stale := r
	stale.Generation++
	denyNoteAccess(t, s, host, "handoffs/list", stale, "lost", "")
	for i, change := range []string{"state='ended'", "state='lost'", "recovery_deadline=9999999999999", "boot_epoch=boot_epoch-1", "deadline_tick_ms=0", "client='human'"} {
		actor, _ := session(t, s, 2+i)
		execAll(t, s, "UPDATE Execution SET "+change+" WHERE id='"+actor.ExecutionID+"'")
		if change == "client='human'" {
			denyNoteAccess(t, s, host, "handoffs/read", noteActor(actor), "unauthorized", "execution_unavailable")
		} else {
			denyNoteAccess(t, s, host, "handoffs/read", noteActor(actor), "lost", "")
		}
	}
	outside, _ := outsideSession(t, s, "host", "outside", "/tmp")
	denyNoteAccess(t, s, host, "handoffs/list", noteActor(outside), "outside_git", "")
}

func TestNoteAccessMemberHost(t *testing.T) {
	h := newMemberHub(t)
	r := noteActor(h.open(t, "alpha"))
	expectNoteAccess(t, h.s, h.home, "handoffs/read", r)
	h.grant(t, "alpha", "ro")
	for _, op := range []string{"handoffs/list", "handoffs/read", "handoffs/record"} {
		denyNoteAccess(t, h.s, h.home, op, r, "forbidden", "")
	}
	execAll(t, h.s, "DELETE FROM ConsoleRepositoryAccess WHERE account_id='"+h.member.ID+"'")
	denyNoteAccess(t, h.s, h.home, "handoffs/read", r, "forbidden", "")
	execAll(t, h.s, "UPDATE ConsoleAccount SET disabled=1 WHERE id='"+h.member.ID+"'")
	denyNoteAccess(t, h.s, h.home, "handoffs/list", r, "unauthorized", "")
}

func TestNoteAccessConsole(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	op := newSessionAccount(t, s, "manager", "operator")
	operator := issueTestSession(t, s, op, 1)
	browser := issueTestSession(t, s, h.member, 2)
	execAll(t, s, "UPDATE ConsoleAccount SET display_name='Member' WHERE id='"+h.member.ID+"'")
	want := noteAuthor{kind: "person", id: h.member.ID, display: "Member"}
	alpha := NoteRequest{RepositoryID: h.repos["alpha"]}
	beta := NoteRequest{RepositoryID: h.repos["beta"]}
	gamma := NoteRequest{RepositoryID: h.repos["gamma"]}
	w := expectNoteAccess(t, s, browser, "handoffs/record", alpha)
	if !w.canRecord || w.canManage || w.rateKey != "" || w.author != want || w.sharing != "update" || w.sharingReview {
		t.Fatal("rw member received the wrong rights or attribution", w)
	}
	if a := expectNoteAccess(t, s, browser, "handoffs/read", beta); a.canRecord || a.canManage {
		t.Fatal("ro member can change handoffs")
	}
	denyNoteAccess(t, s, browser, "handoffs/record", beta, "forbidden", "")
	denyNoteAccess(t, s, browser, "handoffs/record", gamma, "not_found", "")
	denyNoteAccess(t, s, operator, "handoffs/read", NoteRequest{RepositoryID: "missing"}, "not_found", "")
	if a := expectNoteAccess(t, s, operator, "handoffs/list", gamma); !a.canRecord || !a.canManage {
		t.Fatal("operator lacks project rights")
	}
	_, outside := outsideSession(t, s, "office", "outside", "/tmp")
	call(t, s, "claim_resource", makeResource(h.office["alpha"], "claim", "device"))
	for _, repo := range []string{outside["repository_id"].(string), resourceRecordID(t, s)} {
		denyNoteAccess(t, s, operator, "handoffs/list", NoteRequest{RepositoryID: repo}, "not_found", "")
	}
	for _, op := range []string{"preferences/list", "preferences/read", "preferences/record"} {
		a := expectNoteAccess(t, s, browser, op, NoteRequest{})
		if a.owner != (noteOwner{id: h.member.ID, preferences: true}) || !a.canManage || !a.canRecord || a.author != want || a.rateKey != "" {
			t.Fatal("preferences lost their account identity", a)
		}
	}
	execAll(t, s, "UPDATE AccountNoteScope SET isolated=1 WHERE account_id='"+h.member.ID+"'")
	denyNoteAccess(t, s, browser, "preferences/read", NoteRequest{}, "scope_closed", "isolated")
	if a := expectNoteAccess(t, s, operator, "preferences/read", NoteRequest{}); a.owner.id != op.ID {
		t.Fatal("an operator received another person's preference scope")
	}
	if err := s.DeleteConsoleSession(t.Context(), browser.SessionDigest); err != nil {
		t.Fatal(err)
	}
	denyNoteAccess(t, s, browser, "handoffs/read", alpha, "unauthorized", "")
}

func TestNoteAccessSharingAndClosure(t *testing.T) {
	h := newMemberHub(t)
	s := h.s
	r := noteActor(h.open(t, "alpha"))
	browser := issueTestSession(t, s, h.member, 1)
	project := NoteRequest{RepositoryID: h.repos["alpha"]}
	execAll(t, s, "UPDATE RepositoryNoteScope SET mcp_update=0")
	if a := expectNoteAccess(t, s, h.home, "handoffs/list", r); a.canRecord {
		t.Fatal("read-only sharing allowed a local update")
	}
	denyNoteAccess(t, s, h.home, "handoffs/record", r, "forbidden", "")
	if a := expectNoteAccess(t, s, browser, "handoffs/record", project); !a.canRecord || a.sharing != "read" {
		t.Fatal("read-only MCP sharing limited a browser")
	}
	execAll(t, s, "UPDATE RepositoryNoteScope SET mcp_read=0,sharing_review=1")
	denyNoteAccess(t, s, h.home, "handoffs/list", r, "forbidden", "")
	if a := expectNoteAccess(t, s, browser, "handoffs/list", project); !a.canRecord || a.sharing != "off" || !a.sharingReview {
		t.Fatal("browser did not see pending sharing review")
	}
	execAll(t, s, "UPDATE RepositoryNoteScope SET isolated=1")
	denyNoteAccess(t, s, h.home, "handoffs/list", r, "scope_closed", "isolated")
	denyNoteAccess(t, s, browser, "handoffs/record", NoteRequest{RepositoryID: h.repos["gamma"]}, "not_found", "")
	denyNoteAccess(t, s, browser, "handoffs/record", NoteRequest{RepositoryID: h.repos["beta"]}, "forbidden", "")
	execAll(t, s, "UPDATE RepositoryNoteScope SET pending='purge'")
	denyNoteAccess(t, s, h.home, "handoffs/record", r, "scope_closed", "purge")
	execAll(t, s, "UPDATE RepositoryNoteScope SET pending='retire'")
	denyNoteAccess(t, s, browser, "handoffs/read", project, "scope_closed", "retirement")
}

// Seed scope combinations directly to exercise the store's current-grant checks,
// including combinations the normal consent flow rejects.
func setNoteAccessScopes(t *testing.T, f *connectorFixture, p Principal, scopes string) {
	t.Helper()
	f.s.EnableConnectorHandoffs(true)
	if _, err := f.s.db.Exec("UPDATE ConnectorGrant SET access_scopes=? WHERE access_digest=?", scopes, p.CredentialDigest); err != nil {
		t.Fatal(err)
	}
}

func TestNoteAccessConnector(t *testing.T) {
	f := newConnectorFixture(t)
	s := f.s
	token := f.tokens(t, ConnectorScopeRead, 1).AccessToken
	p := ConnectorPrincipalFor(token, connectorTestResource)
	r := NoteRequest{RepositoryID: f.repo}
	denyNoteAccess(t, s, p, "handoffs/list", r, "insufficient_scope", "")
	denyNoteAccess(t, s, ConnectorPrincipalFor(token, "https://other.example/mcp"), "handoffs/list", r, "unauthorized", "")
	mixed := p
	mixed.SessionDigest = f.person.SessionDigest
	denyNoteAccess(t, s, mixed, "handoffs/list", r, "unauthorized", "")
	for _, scopes := range []string{"iris.read iris.handoffs.update", "iris.handoffs.read iris.handoffs.update"} {
		setNoteAccessScopes(t, f, p, scopes)
		denyNoteAccess(t, s, p, "handoffs/record", r, "insufficient_scope", "")
	}
	setNoteAccessScopes(t, f, p, "iris.read iris.handoffs.read")
	if a := expectNoteAccess(t, s, p, "handoffs/read", r); a.canRecord || a.canManage {
		t.Fatal("a read grant allowed an update")
	}
	denyNoteAccess(t, s, p, "handoffs/record", r, "insufficient_scope", "")
	setNoteAccessScopes(t, f, p, "iris.read iris.handoffs.read iris.handoffs.update")
	denyNoteAccess(t, s, p, "preferences/list", NoteRequest{}, "forbidden", "")
	denyNoteAccess(t, s, p, "handoffs/withdraw", r, "forbidden", "")
	a := expectNoteAccess(t, s, p, "handoffs/record", r)
	var grant string
	if err := s.db.QueryRow("SELECT id FROM ConnectorGrant WHERE access_digest=?", p.CredentialDigest).Scan(&grant); err != nil {
		t.Fatal(err)
	}
	if !a.canRecord || a.canManage || a.rateKey != "grant:"+grant || a.author != (noteAuthor{kind: "assistant", id: f.account.ID, display: f.account.DisplayName, connector: f.client.Name}) {
		t.Fatal("wrong granting account, client or quota", a)
	}
	grantNamed(t, s, f.account, f.repo, "ro")
	denyNoteAccess(t, s, p, "handoffs/record", r, "forbidden", "")
	if a := expectNoteAccess(t, s, p, "handoffs/list", r); a.canRecord {
		t.Fatal("the grant overrode current repository rights")
	}
	execAll(t, s, "DELETE FROM ConsoleRepositoryAccess")
	denyNoteAccess(t, s, p, "handoffs/read", r, "not_found", "")
	execAll(t, s, "UPDATE ConsoleAccount SET role='operator'")
	if a := expectNoteAccess(t, s, p, "handoffs/record", r); !a.canRecord || a.canManage {
		t.Fatal("an operator's assistant must stay within the tool matrix")
	}
	execAll(t, s, "UPDATE RepositoryNoteScope SET mcp_update=0")
	denyNoteAccess(t, s, p, "handoffs/record", r, "forbidden", "")
	execAll(t, s, "UPDATE RepositoryNoteScope SET mcp_read=0")
	denyNoteAccess(t, s, p, "handoffs/list", r, "forbidden", "")
	execAll(t, s, "UPDATE ConsoleAccount SET disabled=1")
	denyNoteAccess(t, s, p, "handoffs/read", r, "unauthorized", "")
}

func TestNoteAccessStorageFailures(t *testing.T) {
	h := newMemberHub(t)
	actor := noteActor(h.open(t, "alpha"))
	f := newConnectorFixture(t)
	assistant := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 1).AccessToken, connectorTestResource)
	setNoteAccessScopes(t, f, assistant, "iris.read iris.handoffs.read iris.handoffs.update")
	homeFault := installFaultDriver(t, h.s, h.file)
	accountFault := installFaultDriver(t, f.s, f.file)
	for _, scenario := range []struct {
		s     *Store
		fault *storageFault
		p     Principal
		op    string
		r     NoteRequest
	}{
		{h.s, homeFault, h.home, "handoffs/read", actor},
		{f.s, accountFault, assistant, "handoffs/record", NoteRequest{RepositoryID: f.repo}},
		{f.s, accountFault, f.person, "preferences/list", NoteRequest{}},
	} {
		everyStorageFault(t, scenario.fault, func() error {
			_, err := noteAccessSnapshot(t, scenario.s, scenario.p, scenario.op, scenario.r)
			return err
		})
		expectNoteAccess(t, scenario.s, scenario.p, scenario.op, scenario.r)
	}
}
