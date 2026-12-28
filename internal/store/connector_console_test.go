package store

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func enableAllConnectorConsoleScopes(s *Store) {
	s.EnableConnectorSend()
	s.EnableConnectorPeople()
	s.EnableConnectorMarkRead()
	s.EnableConnectorOperate()
	s.EnableConnectorAccess()
}

func operatorConnectorFixture(t *testing.T) (*connectorFixture, ConsoleAccount, Principal) {
	t.Helper()
	f := newConnectorFixture(t)
	enableAllConnectorConsoleScopes(f.s)
	operator := newSessionAccount(t, f.s, "connector operator", "operator")
	opSession := issueTestSession(t, f.s, operator, 77)
	opFixture := *f
	opFixture.account = operator
	opFixture.person = opSession
	allScopes := strings.Join([]string{
		ConnectorScopeRead,
		ConnectorScopeSend,
		ConnectorScopePeople,
		ConnectorScopeMarkRead,
		ConnectorScopeOperate,
		ConnectorScopeAccess,
		ConnectorScopeOffline,
	}, " ")
	tok := opFixture.tokens(t, allScopes, 9)
	return &opFixture, f.account, ConnectorPrincipalFor(tok.AccessToken, connectorTestResource)
}

func TestMigration049AddsConnectorActionAttributionAndTriggers(t *testing.T) {
	s, clock, file := testStore(t)
	op := createTestConsoleAccount(t, s, "Audit operator", "operator")
	opPrincipal := consoleTestPrincipal(t, s, op)
	if _, err := s.EditConsoleProfile(t.Context(), opPrincipal, op.EditRevision, "Updated", "en", "pl"); err != nil {
		t.Fatal(err)
	}

	execAll(t, s, removeEventNumbersSchema, removeDeliveryAckedSchema, removeConnectorActionSchema, "PRAGMA user_version=48")
	s = restart(t, s, file, clock)

	var version int
	var historicalNull int
	if err := s.db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),
 (SELECT COUNT(*) FROM ConsoleAction WHERE actor_account_id=? AND action='profile' AND actor_connector IS NULL)`, op.ID).Scan(&version, &historicalNull); err != nil || version != latestVersion || historicalNull != 1 {
		t.Fatalf("version=%d historicalNull=%d err=%v", version, historicalNull, err)
	}

	// Trigger 1: actor_connector must be non-empty and requires actor_kind='account'.
	if _, err := s.db.Exec(`INSERT INTO ConsoleAction(actor_account_id,action,outcome,created_ms,actor_connector) VALUES(?,'profile','accepted',1,'')`, op.ID); err == nil {
		t.Fatal("accepted empty actor_connector")
	}
	if _, err := s.db.Exec(`INSERT INTO ConsoleAction(actor_kind,actor_account_id,target_account_id,action,outcome,created_ms,actor_connector) VALUES('owner',NULL,?,'owner_provision','accepted',1,'Claude')`, op.ID); err == nil {
		t.Fatal("accepted owner action with actor_connector")
	}

	// Trigger 2: actor_connector is immutable once inserted.
	if _, err := s.db.Exec(`INSERT INTO ConsoleAction(actor_account_id,action,outcome,created_ms,actor_connector) VALUES(?,'ui_revoke','accepted',2,'Claude')`, op.ID); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE ConsoleAction SET actor_connector='ChatGPT' WHERE actor_connector='Claude'`,
		`UPDATE ConsoleAction SET actor_connector=NULL WHERE actor_connector='Claude'`,
		`UPDATE ConsoleAction SET actor_connector='Claude' WHERE actor_connector IS NULL`,
	} {
		if _, err := s.db.Exec(q); err == nil {
			t.Fatalf("mutated immutable actor_connector with %s", q)
		}
	}
}

func TestConnectorConsoleScopesFlagsAndMemberConsentStripping(t *testing.T) {
	f := newConnectorFixture(t)
	allScopes := "offline_access iris.access iris.operate iris.mark_read iris.people iris.send iris.read"
	gotCanonical, err := connectorScopeSet(allScopes)
	if err != nil || gotCanonical != "iris.read iris.send iris.people iris.mark_read iris.operate iris.access offline_access" {
		t.Fatalf("canonical scope order=%q err=%v", gotCanonical, err)
	}
	if _, err := connectorScopeSet("iris.read iris.unknown"); err == nil {
		t.Fatal("accepted unknown scope")
	}

	// Member approving a request that asks for operator scopes never receives iris.operate or iris.access.
	enableAllConnectorConsoleScopes(f.s)
	memberTokens := f.tokens(t, gotCanonical, 1)
	if memberTokens.Scope != "iris.read iris.send iris.people iris.mark_read offline_access" {
		t.Fatalf("member received operator scopes: %q", memberTokens.Scope)
	}

	// Operator approving without ticking the new consent boxes receives only what was allowed.
	operator := newSessionAccount(t, f.s, "scope operator", "operator")
	opFixture := *f
	opFixture.account = operator
	opFixture.person = issueTestSession(t, f.s, operator, 55)
	req := opFixture.request(t, gotCanonical, 2)
	unticked, err := f.s.ApproveConnectorRequestWithout(t.Context(), connectorTestResource, opFixture.person, req, []string{
		ConnectorScopeMarkRead, ConnectorScopeOperate, ConnectorScopeAccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	v2, _ := pkcePair(2)
	limitedTok, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, ConnectorExchange{
		Code: unticked.Code, CodeVerifier: v2, RedirectURI: connectorTestRedirect, Resource: connectorTestResource,
	})
	if err != nil {
		t.Fatal(err)
	}
	if limitedTok.Scope != "iris.read iris.send iris.people offline_access" {
		t.Fatalf("unticked scopes remained: %q", limitedTok.Scope)
	}
	limitedP := ConnectorPrincipalFor(limitedTok.AccessToken, connectorTestResource)
	for _, op := range []string{"ui_read_to_you", "ui_read", "ui_doctor_get", "ui_revoke", "ui_presence", "ui_accounts", "ui_access"} {
		_, err := f.s.CallAuthorized(t.Context(), limitedP, op, Request{Key: "t", LastMessageID: "m", MessageIDs: []string{"m"}})
		consoleError(t, err, "insufficient_scope")
	}

	// Full operator approval gets all scopes; restarting without the new flags strips them via connectorScopesNow,
	// and restarting with the flags restores them.
	fullTok := opFixture.tokens(t, gotCanonical, 3)
	if fullTok.Scope != gotCanonical {
		t.Fatalf("operator full scope=%q want %q", fullTok.Scope, gotCanonical)
	}
	f.s = restart(t, f.s, f.file, f.clock)
	strippedID, err := f.s.AuthenticateConnectorToken(t.Context(), fullTok.AccessToken, connectorTestResource)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(strippedID.Scopes, " ") != "iris.read offline_access" {
		t.Fatalf("disabled flags did not strip scopes: %v", strippedID.Scopes)
	}
	fullP := ConnectorPrincipalFor(fullTok.AccessToken, connectorTestResource)
	for _, op := range []string{"ui_read_to_you", "ui_read", "ui_doctor_get", "ui_revoke", "ui_presence", "ui_accounts", "ui_access"} {
		_, err := f.s.CallAuthorized(t.Context(), fullP, op, Request{Key: "t", LastMessageID: "m", MessageIDs: []string{"m"}})
		consoleError(t, err, "insufficient_scope")
	}

	enableAllConnectorConsoleScopes(f.s)
	restoredID, err := f.s.AuthenticateConnectorToken(t.Context(), fullTok.AccessToken, connectorTestResource)
	if err != nil || strings.Join(restoredID.Scopes, " ") != gotCanonical {
		t.Fatalf("re-enabling flags did not restore scopes: %v %v", restoredID.Scopes, err)
	}

	// Demoting the operator to member immediately blocks operator-only operations with forbidden.
	secondOp := newSessionAccount(t, f.s, "second operator", "operator")
	secondOpSession := issueTestSession(t, f.s, secondOp, 56)
	currentOp, err := f.s.GetConsoleAccount(t.Context(), operator.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ChangeConsoleAccess(t.Context(), secondOpSession, operator.ID, currentOp.EditRevision, "member", false, []ConsoleGrant{{RepositoryID: f.repo, Mode: "rw"}}); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"ui_read", "ui_doctor_get", "ui_revoke", "ui_presence", "ui_accounts", "ui_access"} {
		_, err := f.s.CallAuthorized(t.Context(), fullP, op, Request{Key: "t", LastMessageID: "m"})
		consoleError(t, err, "forbidden")
	}
	// Disabling the account revokes its grant and makes the token unauthorized.
	currentOp, err = f.s.GetConsoleAccount(t.Context(), operator.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ChangeConsoleAccess(t.Context(), secondOpSession, operator.ID, currentOp.EditRevision, "member", true, []ConsoleGrant{}); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.CallAuthorized(t.Context(), fullP, "ui_deliveries", Request{})
	consoleError(t, err, "unauthorized")
}

func TestConnectorDeliveriesDoctorRevokePresenceAndFenceVisibility(t *testing.T) {
	opFixture, member, opP := operatorConnectorFixture(t)
	s := opFixture.s
	memberTok := (&connectorFixture{
		s: s, clock: opFixture.clock, file: opFixture.file,
		account: member, person: issueTestSession(t, s, member, 88),
		client: opFixture.client, auth: opFixture.auth, repo: opFixture.repo, agent: opFixture.agent,
	}).tokens(t, ConnectorScopeRead+" "+ConnectorScopeOffline, 4)
	memberP := ConnectorPrincipalFor(memberTok.AccessToken, connectorTestResource)

	// Read-only operator grant (without iris.operate) must still omit claim fences.
	readOnlyClient := opFixture.anotherAssistant(t)
	readOnlyOpP := ConnectorPrincipalFor(readOnlyClient.tokens(t, ConnectorScopeRead+" "+ConnectorScopeOffline, 5).AccessToken, connectorTestResource)

	holder := fixtureExecutionRef(t, opFixture)
	claimed := call(t, s, "claim", claimRequest(holder, "c-rev", "src/fence.go", "exact"))
	wantFence := number(claimed["fence"])

	for _, check := range []struct {
		name      string
		principal Principal
		wantFence bool
	}{
		{"operator-with-operate", opP, true},
		{"operator-read-only", readOnlyOpP, false},
		{"member-read-only", memberP, false},
	} {
		for _, op := range []string{"ui_overview", "ui_agent", "ui_claims"} {
			req := Request{}
			if op == "ui_agent" {
				req.ConnectorAgentID = opFixture.agent
			}
			out, err := s.CallAuthorized(t.Context(), check.principal, op, req)
			if err != nil {
				t.Fatalf("%s %s: %v", check.name, op, err)
			}
			claims := out["claims"].([]map[string]any)
			if len(claims) != 1 {
				t.Fatalf("%s %s expected 1 claim, got %v", check.name, op, claims)
			}
			_, hasFence := claims[0]["fence"]
			if hasFence != check.wantFence || (hasFence && claims[0]["fence"] != wantFence) {
				t.Fatalf("%s %s fence=%v (present=%v), want present=%v (%d)", check.name, op, claims[0]["fence"], hasFence, check.wantFence, wantFence)
			}
		}
	}

	// ui_doctor_get: full list and exact host filter.
	call(t, s, "ui_doctor_put", Request{Host: "alpha", CheckedAt: "2026-12-25T00:00:00Z", Clients: []map[string]any{{"status": "ok"}}})
	call(t, s, "ui_doctor_put", Request{Host: "beta", CheckedAt: "2026-12-25T00:01:00Z", Clients: []map[string]any{{"status": "slow"}}})
	allHosts, err := s.CallAuthorized(t.Context(), opP, "ui_doctor_get", Request{})
	if err != nil || len(allHosts["hosts"].([]map[string]any)) != 2 || allHosts["host_tokens"] == nil {
		t.Fatalf("all doctor hosts: %v %v", allHosts, err)
	}
	expectNone(t, allHosts, "unreported") // the console's list of hosts without a report
	oneHost, err := s.CallAuthorized(t.Context(), opP, "ui_doctor_get", Request{Host: "beta"})
	if err != nil || len(oneHost["hosts"].([]map[string]any)) != 1 || oneHost["hosts"].([]map[string]any)[0]["host"] != "beta" {
		t.Fatalf("filtered doctor host: %v %v", oneHost, err)
	}
	noHost, err := s.CallAuthorized(t.Context(), opP, "ui_doctor_get", Request{Host: "missing"})
	if err != nil || len(noHost["hosts"].([]map[string]any)) != 0 {
		t.Fatalf("missing doctor host: %v %v", noHost, err)
	}

	// ui_revoke: unknown fence does not charge quota; first revoke transitions live -> revoked;
	// second revoke returns revoked=false without emitting a duplicate claim_released event.
	_, err = s.CallAuthorized(t.Context(), opP, "ui_revoke", Request{Fence: 9999999})
	consoleError(t, err, "not_found")
	firstRevoke, err := s.CallAuthorized(t.Context(), opP, "ui_revoke", Request{Fence: wantFence})
	if err != nil || firstRevoke["revoked"] != true || firstRevoke["fence"] != wantFence || firstRevoke["repository_id"] != opFixture.repo {
		t.Fatalf("first ui_revoke: %v %v", firstRevoke, err)
	}
	eventsBefore := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='claim_released'")
	secondRevoke, err := s.CallAuthorized(t.Context(), opP, "ui_revoke", Request{Fence: wantFence})
	if err != nil || secondRevoke["revoked"] != false || secondRevoke["fence"] != wantFence {
		t.Fatalf("second ui_revoke: %v %v", secondRevoke, err)
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='claim_released'"); got != eventsBefore {
		t.Fatalf("repeated ui_revoke emitted duplicate claim_released event: %d vs %d", got, eventsBefore)
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE actor_account_id=? AND action='ui_revoke' AND actor_connector=?", opFixture.account.ID, opFixture.client.Name); got != 2 {
		t.Fatalf("expected 2 connector-attributed ui_revoke actions, got %d", got)
	}

	// ui_presence: refuses empty nil/nil, unknown agent, human mailbox, bad label/tone without charging quota.
	_, err = s.CallAuthorized(t.Context(), opP, "ui_presence", Request{Agent: opFixture.agent})
	consoleError(t, err, "bad_request")
	badTone := "not-a-tone"
	_, err = s.CallAuthorized(t.Context(), opP, "ui_presence", Request{Agent: opFixture.agent, Tone: &badTone})
	consoleError(t, err, "bad_request")
	_, err = s.CallAuthorized(t.Context(), opP, "ui_presence", Request{Agent: "ag_missing", Tone: new(string)})
	consoleError(t, err, "not_found")

	label, tone := "Builder", "bell"
	saved, err := s.CallAuthorized(t.Context(), opP, "ui_presence", Request{Agent: opFixture.agent, Label: &label, Tone: &tone})
	if err != nil || saved["saved"] != true {
		t.Fatalf("ui_presence save: %v %v", saved, err)
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE actor_account_id=? AND action='ui_presence' AND actor_connector=?", opFixture.account.ID, opFixture.client.Name); got != 1 {
		t.Fatalf("expected 1 connector-attributed ui_presence action, got %d", got)
	}

	// 3 of the 20/min operate slots were used above; 17 more succeed and the 21st hits rate_limited.
	for range connectorOperateLimit - 3 {
		if _, err := s.CallAuthorized(t.Context(), opP, "ui_presence", Request{Agent: opFixture.agent, Label: &label}); err != nil {
			t.Fatalf("operate within quota failed: %v", err)
		}
	}
	_, err = s.CallAuthorized(t.Context(), opP, "ui_presence", Request{Agent: opFixture.agent, Label: &label})
	consoleError(t, err, "rate_limited")
	_, err = s.CallAuthorized(t.Context(), opP, "ui_revoke", Request{Fence: wantFence})
	consoleError(t, err, "rate_limited")
	opFixture.clock.advance(time.Minute + time.Second)
	if _, err := s.CallAuthorized(t.Context(), opP, "ui_presence", Request{Agent: opFixture.agent, Label: &label}); err != nil {
		t.Fatalf("operate window did not reset after 1m: %v", err)
	}

	// ui_deliveries: connector defaults to 50 rows (more=true at 51), while console still defaults to 200.
	call(t, s, "end", holder)
	opBrowser := opFixture.person
	for i := range 51 {
		if _, err := s.CallConsole(t.Context(), opBrowser, "ui_mail", Request{
			RepositoryID: opFixture.repo, Key: fmt.Sprintf("trouble-%d", i),
			To: []string{opFixture.agent}, Subject: fmt.Sprintf("S%d", i), Body: "unacked",
		}); err != nil {
			t.Fatal(err)
		}
	}
	connDeliv, err := s.CallAuthorized(t.Context(), memberP, "ui_deliveries", Request{})
	if err != nil || len(connDeliv["messages"].([]map[string]any)) != 50 || connDeliv["more"] != true {
		t.Fatalf("connector ui_deliveries default cap: len=%d more=%v err=%v", len(connDeliv["messages"].([]map[string]any)), connDeliv["more"], err)
	}
	cappedDeliv, err := s.CallAuthorized(t.Context(), memberP, "ui_deliveries", Request{Limit: 10})
	if err != nil || len(cappedDeliv["messages"].([]map[string]any)) != 10 || cappedDeliv["more"] != true {
		t.Fatalf("connector ui_deliveries Limit=10: %v %v", cappedDeliv, err)
	}
	consoleDeliv, err := s.CallConsole(t.Context(), opBrowser, "ui_deliveries", Request{})
	if err != nil || len(consoleDeliv["messages"].([]map[string]any)) != 51 || consoleDeliv["more"] != false {
		t.Fatalf("console ui_deliveries 200 cap: len=%d more=%v err=%v", len(consoleDeliv["messages"].([]map[string]any)), consoleDeliv["more"], err)
	}
}

func TestConnectorMarkReadToMeAndMultiBatchMarkReadQuota(t *testing.T) {
	opFixture, member, opP := operatorConnectorFixture(t)
	s := opFixture.s
	memberSession := issueTestSession(t, s, member, 91)
	memberTok := (&connectorFixture{
		s: s, clock: opFixture.clock, file: opFixture.file,
		account: member, person: memberSession,
		client: opFixture.client, auth: opFixture.auth, repo: opFixture.repo, agent: opFixture.agent,
	}).tokens(t, ConnectorScopeRead+" "+ConnectorScopeMarkRead+" "+ConnectorScopeOffline, 6)
	memberP := ConnectorPrincipalFor(memberTok.AccessToken, connectorTestResource)

	// Send personal mail to member and operator; member marks only their own PersonDelivery row read.
	personal, err := s.CallConsole(t.Context(), opFixture.person, "ui_mail", Request{
		RepositoryID: opFixture.repo, Key: "p-1",
		People: []string{member.ID, opFixture.account.ID}, Subject: "To both", Body: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	pThread := personal["thread_id"].(string)
	pMsg := personal["message_id"].(string)

	// Invalid inputs do not consume the 30/min mark-read quota.
	_, err = s.CallAuthorized(t.Context(), memberP, "ui_read_to_you", Request{Key: pThread})
	consoleError(t, err, "bad_request")
	_, err = s.CallAuthorized(t.Context(), memberP, "ui_read_to_you", Request{Key: pThread, RepositoryID: "rp_missing", MessageIDs: []string{pMsg}})
	consoleError(t, err, "not_found")
	_, err = s.CallAuthorized(t.Context(), memberP, "ui_read", Request{Key: pThread, LastMessageID: pMsg})
	consoleError(t, err, "forbidden")

	marked, err := s.CallAuthorized(t.Context(), memberP, "ui_read_to_you", Request{Key: pThread, RepositoryID: opFixture.repo, MessageIDs: []string{pMsg}})
	if err != nil || marked["read"] != int64(1) {
		t.Fatalf("member ui_read_to_you: %v %v", marked, err)
	}
	again, err := s.CallAuthorized(t.Context(), memberP, "ui_read_to_you", Request{Key: pThread, RepositoryID: opFixture.repo, MessageIDs: []string{pMsg}})
	if err != nil || again["read"] != int64(0) {
		t.Fatalf("repeat ui_read_to_you: %v %v", again, err)
	}
	// Operator's own PersonDelivery row is still unread.
	if got := rowCount(t, s, "SELECT COUNT(*) FROM PersonDelivery WHERE account_id=? AND read_ms IS NULL", opFixture.account.ID); got != 1 {
		t.Fatalf("member mark_read_to_me touched operator delivery: %d", got)
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE actor_account_id=? AND target_account_id=? AND action='ui_read_to_you' AND actor_connector=?", member.ID, member.ID, opFixture.client.Name); got != 2 {
		t.Fatalf("expected 2 connector ui_read_to_you audit rows, got %d", got)
	}

	// Build a 205-message human thread (> readBatchSize=200) to verify multi-batch readThread charges 1 slot.
	sender := fixtureExecutionRef(t, opFixture)
	firstHuman := call(t, s, "messages", sendTo(sender, "h-0", "first human", "human"))
	hThread := firstHuman["thread_id"].(string)
	lastMsg := firstHuman["message_id"].(string)
	for i := 1; i < 205; i++ {
		if i%50 == 0 {
			opFixture.clock.advance(time.Minute + time.Second)
		}
		reply := sendTo(sender, fmt.Sprintf("h-%d", i), "more", "human")
		reply.ReplyTo = lastMsg
		lastMsg = call(t, s, "messages", reply)["message_id"].(string)
	}
	opFixture.clock.advance(time.Minute + time.Second)

	// Invalid ui_read calls charge nothing.
	_, err = s.CallAuthorized(t.Context(), opP, "ui_read", Request{Key: "ms_unknown", LastMessageID: lastMsg})
	consoleError(t, err, "not_found")
	_, err = s.CallAuthorized(t.Context(), opP, "ui_read", Request{Key: hThread})
	consoleError(t, err, "bad_request")
	_, err = s.CallAuthorized(t.Context(), opP, "ui_read", Request{Key: hThread, LastMessageID: "ms_not_in_thread"})
	consoleError(t, err, "not_found")
	_, err = s.CallAuthorized(t.Context(), opP, "ui_read", Request{Key: hThread, LastMessageID: lastMsg, MessageIDs: []string{}})
	consoleError(t, err, "bad_request")

	readOut, err := s.CallAuthorized(t.Context(), opP, "ui_read", Request{Key: hThread, LastMessageID: lastMsg})
	if err != nil || readOut["read"] != 205 {
		t.Fatalf("multi-batch ui_read: %v %v", readOut, err)
	}
	repeatRead, err := s.CallAuthorized(t.Context(), opP, "ui_read", Request{Key: hThread, LastMessageID: lastMsg, MessageIDs: []string{lastMsg}})
	if err != nil || repeatRead["read"] != 0 {
		t.Fatalf("repeat ui_read: %v %v", repeatRead, err)
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE actor_account_id=? AND action='ui_read' AND actor_connector=?", opFixture.account.ID, opFixture.client.Name); got != 2 {
		t.Fatalf("expected 2 connector ui_read audit rows, got %d", got)
	}

	// Exactly 2 of the 30/min slots were charged (despite 2 batches on the first call); 28 more succeed, 31st rate_limited.
	for range connectorMarkReadLimit - 2 {
		if _, err := s.CallAuthorized(t.Context(), opP, "ui_read_to_you", Request{Key: pThread, MessageIDs: []string{pMsg}}); err != nil {
			t.Fatalf("mark-read within quota failed: %v", err)
		}
	}
	_, err = s.CallAuthorized(t.Context(), opP, "ui_read_to_you", Request{Key: pThread, MessageIDs: []string{pMsg}})
	consoleError(t, err, "rate_limited")
	_, err = s.CallAuthorized(t.Context(), opP, "ui_read", Request{Key: hThread, LastMessageID: lastMsg})
	consoleError(t, err, "rate_limited")
}

func TestConnectorAccountsAndSetAccountAccess(t *testing.T) {
	opFixture, member, opP := operatorConnectorFixture(t)
	s := opFixture.s

	// Unauthenticated direct Store.Call refuses both operations.
	expectError(t, s, "ui_accounts", Request{}, "forbidden")
	expectError(t, s, "ui_access", Request{}, "forbidden")

	// OAuth grant listing/revocation and unpaged browser ListConsoleAccounts stay browser-session-only,
	// even for an operator connector holding iris.access (ADR 053).
	_, err := s.ListConnectorGrants(t.Context(), opP, member.ID)
	consoleError(t, err, "forbidden")
	err = s.RevokeConnectorGrant(t.Context(), opP, "cg_any")
	consoleError(t, err, "forbidden")
	_, err = s.ListConsoleAccounts(t.Context(), opP)
	consoleError(t, err, "forbidden")

	disabledAcc, err := s.CreateConsoleAccount(t.Context(), ConsoleAccountInput{
		Username: "disabled-user", PasswordHash: consoleTestHash, Role: "none", Disabled: true, DisplayName: "Disabled User",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Record a last_login_ms on member so both non-null and null last_login_at projections are exercised.
	if _, err := s.db.Exec("UPDATE ConsoleAccount SET last_login_ms=1700000000000 WHERE id=?", member.ID); err != nil {
		t.Fatal(err)
	}

	// Cursor paging across all 3 accounts with Limit=1.
	var seenIDs []string
	before := ""
	for range 4 {
		page, err := s.CallAuthorized(t.Context(), opP, "ui_accounts", Request{Limit: 1, Before: before})
		if err != nil {
			t.Fatalf("ui_accounts page: %v", err)
		}
		rows := page["accounts"].([]map[string]any)
		for _, row := range rows {
			for _, forbiddenField := range []string{"password_hash", "login_key", "auth_version"} {
				if _, leaked := row[forbiddenField]; leaked {
					t.Fatalf("ui_accounts leaked %s: %v", forbiddenField, row)
				}
			}
			if row["id"] == member.ID && (row["last_login_at"] == nil || len(row["grants"].([]map[string]any)) != 1) {
				t.Fatalf("member projection wrong: %v", row)
			}
			if row["id"] == disabledAcc.ID && row["last_login_at"] != nil {
				t.Fatalf("disabled last_login_at expected nil: %v", row)
			}
			seenIDs = append(seenIDs, row["id"].(string))
		}
		next, ok := page["next"].(string)
		if !ok {
			break
		}
		before = next
	}
	if len(seenIDs) != 3 {
		t.Fatalf("expected 3 paged accounts, got %v", seenIDs)
	}

	// Filters: account_id, role, disabled, and invalid role / invalid or changed-scope cursors.
	tVal, fVal := true, false
	byID, err := s.CallAuthorized(t.Context(), opP, "ui_accounts", Request{ConnectorAccountID: member.ID, ConnectorAccountRole: "member", ConnectorAccountDisabled: &fVal})
	if err != nil || len(byID["accounts"].([]map[string]any)) != 1 {
		t.Fatalf("filtered ui_accounts: %v %v", byID, err)
	}
	onlyDisabled, err := s.CallAuthorized(t.Context(), opP, "ui_accounts", Request{ConnectorAccountDisabled: &tVal})
	if err != nil || len(onlyDisabled["accounts"].([]map[string]any)) != 1 || onlyDisabled["accounts"].([]map[string]any)[0]["id"] != disabledAcc.ID {
		t.Fatalf("disabled filter ui_accounts: %v %v", onlyDisabled, err)
	}
	_, err = s.CallAuthorized(t.Context(), opP, "ui_accounts", Request{ConnectorAccountRole: "bogus"})
	consoleError(t, err, "bad_request")

	firstPage, err := s.CallAuthorized(t.Context(), opP, "ui_accounts", Request{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	validCursor := firstPage["next"].(string)
	for _, badReq := range []Request{
		{Before: "%%%not-base64%%%"},
		{Before: base64.RawURLEncoding.EncodeToString([]byte("{"))},
		{Before: base64.RawURLEncoding.EncodeToString([]byte(`{"v":2,"i":"ca_1"}`))},
		{Before: validCursor, ConnectorAccountRole: "member"},
	} {
		_, err := s.CallAuthorized(t.Context(), opP, "ui_accounts", badReq)
		consoleError(t, err, "bad_request")
	}

	// ui_access: refuses omitted disabled, omitted grants, self-modification, unknown target, invalid role,
	// stale revision, non-existent repository, and last-enabled-operator demotion without charging quota!
	_, err = s.CallAuthorized(t.Context(), opP, "ui_access", Request{
		ConnectorAccountID: member.ID, ConnectorEditRevision: member.EditRevision,
		ConnectorAccountRole: "member", ConnectorGrants: []ConsoleGrant{},
	})
	consoleError(t, err, "bad_request")

	_, err = s.CallAuthorized(t.Context(), opP, "ui_access", Request{
		ConnectorAccountID: member.ID, ConnectorEditRevision: member.EditRevision,
		ConnectorAccountRole: "member", ConnectorAccountDisabled: &fVal,
	})
	consoleError(t, err, "bad_request")

	_, err = s.CallAuthorized(t.Context(), opP, "ui_access", Request{
		ConnectorAccountID: opFixture.account.ID, ConnectorEditRevision: opFixture.account.EditRevision,
		ConnectorAccountRole: "operator", ConnectorAccountDisabled: &fVal, ConnectorGrants: []ConsoleGrant{},
	})
	consoleError(t, err, "forbidden")

	_, err = s.CallAuthorized(t.Context(), opP, "ui_access", Request{
		ConnectorAccountID: "ca_missing", ConnectorEditRevision: 1,
		ConnectorAccountRole: "member", ConnectorAccountDisabled: &fVal, ConnectorGrants: []ConsoleGrant{},
	})
	consoleError(t, err, "not_found")

	_, err = s.CallAuthorized(t.Context(), opP, "ui_access", Request{
		ConnectorAccountID: member.ID, ConnectorEditRevision: member.EditRevision,
		ConnectorAccountRole: "bogus", ConnectorAccountDisabled: &fVal, ConnectorGrants: []ConsoleGrant{},
	})
	consoleError(t, err, "bad_request")

	_, err = s.CallAuthorized(t.Context(), opP, "ui_access", Request{
		ConnectorAccountID: member.ID, ConnectorEditRevision: member.EditRevision + 99,
		ConnectorAccountRole: "member", ConnectorAccountDisabled: &fVal, ConnectorGrants: []ConsoleGrant{},
	})
	consoleError(t, err, "conflict")

	_, err = s.CallAuthorized(t.Context(), opP, "ui_access", Request{
		ConnectorAccountID: member.ID, ConnectorEditRevision: member.EditRevision,
		ConnectorAccountRole: "member", ConnectorAccountDisabled: &fVal,
		ConnectorGrants: []ConsoleGrant{{RepositoryID: "rp_forgotten", Mode: "ro"}},
	})
	consoleError(t, err, "conflict")

	// Add a second operator, then demote the second operator; also verify last-operator protection via another operator's token.
	secondOp := newSessionAccount(t, s, "peer operator", "operator")
	updatedSecond, err := s.CallAuthorized(t.Context(), opP, "ui_access", Request{
		ConnectorAccountID: secondOp.ID, ConnectorEditRevision: secondOp.EditRevision,
		ConnectorAccountRole: "member", ConnectorAccountDisabled: &fVal,
		ConnectorGrants: []ConsoleGrant{{RepositoryID: opFixture.repo, Mode: "ro"}},
	})
	if err != nil {
		t.Fatalf("demote peer operator: %v", err)
	}
	projected := updatedSecond["account"].(map[string]any)
	if projected["role"] != "member" || projected["edit_revision"] != secondOp.EditRevision+1 {
		t.Fatalf("unexpected updated account projection: %v", projected)
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE actor_account_id=? AND target_account_id=? AND action='access' AND actor_connector=?", opFixture.account.ID, secondOp.ID, opFixture.client.Name); got != 1 {
		t.Fatalf("expected 1 connector access audit row, got %d", got)
	}

	// Exhaust the remaining 9 of 10/min access writes on member, then verify 11th returns rate_limited.
	rev := member.EditRevision
	for i := range connectorAccessLimit - 1 {
		mode := "ro"
		if i%2 == 1 {
			mode = "rw"
		}
		res, err := s.CallAuthorized(t.Context(), opP, "ui_access", Request{
			ConnectorAccountID: member.ID, ConnectorEditRevision: rev,
			ConnectorAccountRole: "member", ConnectorAccountDisabled: &fVal,
			ConnectorGrants: []ConsoleGrant{{RepositoryID: opFixture.repo, Mode: mode}},
		})
		if err != nil {
			t.Fatalf("access write %d within quota failed: %v", i+2, err)
		}
		rev = res["account"].(map[string]any)["edit_revision"].(int64)
	}
	_, err = s.CallAuthorized(t.Context(), opP, "ui_access", Request{
		ConnectorAccountID: member.ID, ConnectorEditRevision: rev,
		ConnectorAccountRole: "member", ConnectorAccountDisabled: &tVal,
		ConnectorGrants: []ConsoleGrant{},
	})
	consoleError(t, err, "rate_limited")
}

func TestConnectorConsoleOperationsRollBackOnStorageFaults(t *testing.T) {
	for _, tc := range []string{"ui_accounts", "ui_access", "ui_read_to_you", "ui_claims", "ui_revoke", "ui_doctor_get"} {
		t.Run(tc, func(t *testing.T) {
			opFixture, member, opP := operatorConnectorFixture(t)
			s := opFixture.s
			holder := fixtureExecutionRef(t, opFixture)
			claimed := call(t, s, "claim", claimRequest(holder, "fault-claim", "src/fault.go", "exact"))
			call(t, s, "claim_resource", makeResource(holder, "fault-resource", "home/heavy"))
			call(t, s, "ui_doctor_put", Request{Host: "fault-host", CheckedAt: "2026-12-25T00:00:00Z", Clients: []map[string]any{{"status": "ok"}}})
			personal, err := s.CallConsole(t.Context(), opFixture.person, "ui_mail", Request{
				RepositoryID: opFixture.repo, Key: "fault-mail",
				People: []string{opFixture.account.ID}, Subject: "Fault", Body: "body",
			})
			if err != nil {
				t.Fatal(err)
			}
			// Make target an enabled operator so changeConsoleAccess also traverses the enabled-operator count query.
			peerOp := newSessionAccount(t, s, "fault peer op", "operator")
			fVal := false

			req := Request{}
			switch tc {
			case "ui_accounts":
				req = Request{ConnectorAccountID: member.ID}
			case "ui_access":
				req = Request{
					ConnectorAccountID: peerOp.ID, ConnectorEditRevision: peerOp.EditRevision,
					ConnectorAccountRole: "member", ConnectorAccountDisabled: &fVal,
					ConnectorGrants: []ConsoleGrant{{RepositoryID: opFixture.repo, Mode: "ro"}},
				}
			case "ui_read_to_you":
				req = Request{Key: personal["thread_id"].(string), RepositoryID: opFixture.repo, MessageIDs: []string{personal["message_id"].(string)}}
			case "ui_revoke":
				req = Request{Fence: number(claimed["fence"])}
			case "ui_doctor_get":
				req = Request{Host: "fault-host"}
			}

			invoke := func() error {
				_, err := s.CallAuthorized(t.Context(), opP, tc, req)
				return err
			}
			fault := installFaultDriver(t, s, opFixture.file)
			enableAllConnectorConsoleScopes(s)
			fault.discover = true
			if err := invoke(); !errors.Is(err, errStorageFault) {
				t.Fatalf("discovery did not refuse commit for %s: %v", tc, err)
			}
			trace := append([]string(nil), fault.trace...)
			fault.discover = false
			before := databaseState(t, s)
			for i := range trace {
				fault.count, fault.at, fault.trace = 0, i+1, nil
				err := invoke()
				fault.at = 0
				if !errors.Is(err, errStorageFault) {
					t.Fatalf("%s boundary %d did not preserve storage error: %v", tc, i+1, err)
				}
				if databaseState(t, s) != before {
					t.Fatalf("%s boundary %d committed partial state", tc, i+1)
				}
			}
			if err := invoke(); err != nil {
				t.Fatalf("%s retry after faults failed: %v", tc, err)
			}
		})
	}
}
