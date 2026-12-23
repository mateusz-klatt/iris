package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestConsoleReceiptsRemainReadableAfterWriteDowngradeAndUseCurrentScope(t *testing.T) {
	s, _, ao, b, bo := crossRepo(t)
	origin, target := ao["repository_id"].(string), bo["repository_id"].(string)
	author := createTestConsoleAccount(t, s, "Receipt author", "member")
	giveReadGrant(t, s, author, origin, "rw")
	giveReadGrant(t, s, author, target, "rw")
	principal := readConsolePrincipal(t, s, author)
	request := Request{RepositoryID: origin, Key: "receipt-send", To: []string{bo["agent"].(map[string]any)["id"].(string)}, Body: "A named message"}
	sent := accountRead(t, s, principal, "ui_messages", request)
	messageID := sent["message_id"].(string)
	updated, err := s.ReplaceConsoleAccess(context.Background(), author.ID, author.EditRevision, "member", false, []ConsoleGrant{{origin, "ro"}, {target, "ro"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CallConsole(context.Background(), principal, "ui_receipts", Request{Key: messageID})
	consoleError(t, err, "unauthorized")
	principal = readConsolePrincipal(t, s, updated)
	_, err = s.CallConsole(context.Background(), principal, "ui_messages", request)
	consoleError(t, err, "forbidden")
	status := accountRead(t, s, principal, "ui_receipts", Request{Key: messageID})
	recipients := status["recipients"].([]map[string]any)
	if status["sender_account_id"] != author.ID || status["sender_username"] != author.Username || status["sender_display_name"] != author.DisplayName || status["sender_correspondence_locale"] != author.CorrespondenceLocale || status["reply_address"] != "human:"+origin || len(recipients) != 1 || recipients[0]["recipient"] != agentName(bo) || recipients[0]["repository_id"] != target || recipients[0]["state"] != "pending" || recipients[0]["at"] != nil {
		t.Fatal("downgraded reader lost accepted receipt facts", status)
	}
	inbox := call(t, s, "inbox", b)["deliveries"].([]map[string]any)
	acknowledgement := b
	acknowledgement.Key, acknowledgement.Attempt, acknowledgement.Handled = inbox[0]["id"].(string), number(inbox[0]["attempt"]), true
	call(t, s, "ack", acknowledgement)
	handled := accountRead(t, s, principal, "ui_receipts", Request{Key: messageID})["recipients"].([]map[string]any)[0]
	if handled["id"] != inbox[0]["id"] || handled["state"] != "handled" || handled["at"] == nil {
		t.Fatal("receipt did not describe actual recipient ACK and handled state", handled)
	}
	// Another reader shares the same transport state; there is no personal inbox.
	reader := createTestConsoleAccount(t, s, "Other receipt reader", "member")
	giveReadGrant(t, s, reader, origin, "ro")
	otherPrincipal := readConsolePrincipal(t, s, reader)
	scoped := accountRead(t, s, otherPrincipal, "ui_receipts", Request{Key: messageID})
	if scoped["sender_account_id"] != author.ID || len(scoped["recipients"].([]map[string]any)) != 0 {
		t.Fatal("receipt exposed outside destination state", scoped)
	}
	raw, marshalErr := json.Marshal(scoped)
	if marshalErr != nil || strings.Contains(string(raw), target) || strings.Contains(string(raw), agentName(bo)) {
		t.Fatal("receipt leaked destination metadata", marshalErr)
	}
	updated, err = s.ReplaceConsoleAccess(context.Background(), author.ID, updated.EditRevision, "member", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	principal = readConsolePrincipal(t, s, updated)
	for _, id := range []string{messageID, "guessed-message"} {
		_, err = s.CallConsole(context.Background(), principal, "ui_receipts", Request{Key: id})
		consoleError(t, err, "not_found")
	}
}

func TestConsoleReceiptsRedactIncomingOriginAndKeepAgentMessagesUnattributed(t *testing.T) {
	s, _, ao, b, bo := crossRepo(t)
	origin, target := ao["repository_id"].(string), bo["repository_id"].(string)
	author := createTestConsoleAccount(t, s, "Outside receipt author", "operator")
	accepted := acceptedConsoleSend(t, s, author, "outside", consoleMessageRequest{RepositoryID: origin, To: []string{bo["agent"].(map[string]any)["id"].(string)}, Body: "Cross-repository envelope"})
	reader := createTestConsoleAccount(t, s, "Incoming receipt reader", "member")
	giveReadGrant(t, s, reader, target, "ro")
	principal := readConsolePrincipal(t, s, reader)
	status := accountRead(t, s, principal, "ui_receipts", Request{Key: accepted.MessageID, RepositoryID: target})
	if status["sender_account_id"] != author.ID || status["repository_id"] != nil || status["reply_address"] != nil || len(status["recipients"].([]map[string]any)) != 1 {
		t.Fatal("incoming receipt exposed origin or hid visible facts", status)
	}
	sent := call(t, s, "messages", sendTo(b, "local-message", "Local agent message", agentName(bo)))
	agentStatus := accountRead(t, s, principal, "ui_receipts", Request{Key: sent["message_id"].(string)})
	if agentStatus["sender_account_id"] != nil || agentStatus["reply_address"] != nil || agentStatus["repository_id"] != target {
		t.Fatal("machine receipt asserted a named human author", agentStatus)
	}
}

func TestConnectorReceiptsStatesScopeAndPeopleGating(t *testing.T) {
	f := newConnectorFixture(t)
	agentA, agentAOut := session(t, f.s, 2)
	agentAID := agentAOut["agent"].(map[string]any)["id"].(string)
	_, agentBOut := thirdReadRepository(t, f.s, "receipts-repo-b")
	repoB := agentBOut["repository_id"].(string)
	agentBID := agentBOut["agent"].(map[string]any)["id"].(string)
	grantNamed(t, f.s, f.account, repoB, "ro")

	hiddenSender, agentCOut := thirdReadRepository(t, f.s, "receipts-repo-c-hidden")
	repoC := agentCOut["repository_id"].(string)
	agentCID := agentCOut["agent"].(map[string]any)["id"].(string)

	operator := createTestConsoleAccount(t, f.s, "Receipt Operator", "operator")
	colleague := createTestConsoleAccount(t, f.s, "Receipt Colleague", "operator")
	operatorPrincipal := readConsolePrincipal(t, f.s, operator)

	// Send one message from repo A (f.repo) to agents in A, B (both readable) and C (hidden),
	// plus both approving person f.account and colleague.
	sent, err := f.s.CallConsole(t.Context(), operatorPrincipal, "ui_mail", Request{
		RepositoryID: f.repo,
		Key:          "connector-receipts-1",
		To:           []string{agentAID, agentBID, agentCID},
		People:       []string{f.account.ID, colleague.ID},
		Subject:      "Delivery check",
		Body:         "Check all four states",
	})
	if err != nil {
		t.Fatal(err)
	}
	messageID := sent["message_id"].(string)

	// Connector with iris.read only vs connector with iris.read + iris.people.
	peopleReader := f.peopleSender(t, 1)
	readOnly := ConnectorPrincipalFor(f.anotherAssistant(t).tokens(t, ConnectorScopeRead, 2).AccessToken, connectorTestResource)

	// Find recipient row by repository_id.
	findRepo := func(out map[string]any, repo string) map[string]any {
		t.Helper()
		for _, r := range out["recipients"].([]map[string]any) {
			if r["repository_id"] == repo {
				return r
			}
		}
		t.Fatalf("missing recipient for repo %s in %v", repo, out["recipients"])
		return nil
	}

	// 1. pending (at == nil): explicit repository_id=A selects the message through A and returns
	// recipients across ALL readable repositories (A and B) while hiding C; iris.read omits people
	// but keeps to_you (unread).
	pending, err := f.s.CallAuthorized(t.Context(), readOnly, "ui_receipts", Request{Key: messageID, RepositoryID: f.repo})
	if err != nil {
		t.Fatal(err)
	}
	if pending["message_id"] != messageID || pending["repository_id"] != f.repo || pending["people"] != nil {
		t.Fatalf("unexpected pending read-only receipt: %v", pending)
	}
	if toYou, _ := pending["to_you"].(map[string]any); toYou == nil || toYou["read_at"] != nil {
		t.Fatalf("expected unread to_you: %v", pending["to_you"])
	}
	if recs := pending["recipients"].([]map[string]any); len(recs) != 2 {
		t.Fatalf("expected 2 readable recipients (A+B, excluding hidden C), got %v", recs)
	}
	recA := findRepo(pending, f.repo)
	recB := findRepo(pending, repoB)
	if recA["state"] != "pending" || recA["at"] != nil || recB["state"] != "pending" || recB["at"] != nil {
		t.Fatalf("expected pending with nil at: A=%v B=%v", recA, recB)
	}
	deliveryIDA := recA["id"].(string)
	if !strings.HasPrefix(deliveryIDA, "dl_") || deliveryIDA == agentAID {
		t.Fatalf("recipient id must be delivery ID, got %q (agent=%q)", deliveryIDA, agentAID)
	}
	rawPending, _ := json.Marshal(pending)
	if strings.Contains(string(rawPending), repoC) || strings.Contains(string(rawPending), agentName(agentCOut)) {
		t.Fatalf("receipt leaked hidden repo C: %s", rawPending)
	}

	// With iris.people granted, people lists both f.account and colleague, and reading leaves to_you unread.
	withPeople, err := f.s.CallAuthorized(t.Context(), peopleReader, "ui_receipts", Request{Key: messageID, RepositoryID: f.repo})
	if err != nil {
		t.Fatal(err)
	}
	if named, _ := withPeople["people"].([]map[string]any); len(named) != 2 {
		t.Fatalf("expected 2 named people with iris.people, got %v", withPeople["people"])
	}
	if toYou, _ := withPeople["to_you"].(map[string]any); toYou == nil || toYou["read_at"] != nil {
		t.Fatalf("reading receipts mutated to_you.read_at: %v", withPeople["to_you"])
	}

	// 2. inflight (at == nil): agentA fetches inbox; reading receipts does not change delivery state.
	fetched := call(t, f.s, "inbox", agentA)["deliveries"].([]map[string]any)
	if len(fetched) != 1 || fetched[0]["id"] != deliveryIDA {
		t.Fatalf("unexpected inbox fetch: %v", fetched)
	}
	inflight, err := f.s.CallAuthorized(t.Context(), readOnly, "ui_receipts", Request{Key: messageID})
	if err != nil {
		t.Fatal(err)
	}
	if r := findRepo(inflight, f.repo); r["id"] != deliveryIDA || r["state"] != "inflight" || r["at"] != nil {
		t.Fatalf("expected inflight with nil at: %v", r)
	}
	// Reading a second time leaves state unchanged.
	inflightAgain, err := f.s.CallAuthorized(t.Context(), readOnly, "ui_receipts", Request{Key: messageID})
	if err != nil {
		t.Fatal(err)
	}
	if r := findRepo(inflightAgain, f.repo); r["state"] != "inflight" || r["at"] != nil {
		t.Fatalf("second read changed inflight state: %v", r)
	}

	// 3. acked (at == acked timestamp, Handled == false).
	f.clock.advance(2 * time.Second)
	wantAckedAt := f.clock.Now().UTC().Format(time.RFC3339Nano)
	call(t, f.s, "ack", Request{ExecutionID: agentA.ExecutionID, Generation: agentA.Generation, Key: deliveryIDA, Attempt: number(fetched[0]["attempt"])})
	acked, err := f.s.CallAuthorized(t.Context(), readOnly, "ui_receipts", Request{Key: messageID})
	if err != nil {
		t.Fatal(err)
	}
	if r := findRepo(acked, f.repo); r["id"] != deliveryIDA || r["state"] != "acked" || r["at"] != wantAckedAt {
		t.Fatalf("expected acked at %q, got %v", wantAckedAt, r)
	}

	// 4. handled (at == handled timestamp, Handled == true).
	f.clock.advance(3 * time.Second)
	wantHandledAt := f.clock.Now().UTC().Format(time.RFC3339Nano)
	call(t, f.s, "ack", Request{ExecutionID: agentA.ExecutionID, Generation: agentA.Generation, Key: deliveryIDA, Attempt: number(fetched[0]["attempt"]), Handled: true})
	handled, err := f.s.CallAuthorized(t.Context(), readOnly, "ui_receipts", Request{Key: messageID})
	if err != nil {
		t.Fatal(err)
	}
	if r := findRepo(handled, f.repo); r["id"] != deliveryIDA || r["state"] != "handled" || r["at"] != wantHandledAt {
		t.Fatalf("expected handled at %q, got %v", wantHandledAt, r)
	}
	if toYou, _ := handled["to_you"].(map[string]any); toYou == nil || toYou["read_at"] != nil {
		t.Fatalf("receipts checks mutated to_you.read_at: %v", handled["to_you"])
	}

	// Incoming cross-repo message from hidden repo C -> readable repo A omits hidden origin repository_id and reply_address.
	incoming := call(t, f.s, "messages", sendTo(hiddenSender, "from-hidden-c", "cross repo", agentAID))
	inReceipt, err := f.s.CallAuthorized(t.Context(), readOnly, "ui_receipts", Request{Key: incoming["message_id"].(string), RepositoryID: f.repo})
	if err != nil {
		t.Fatal(err)
	}
	if inReceipt["repository_id"] != nil || inReceipt["reply_address"] != nil || len(inReceipt["recipients"].([]map[string]any)) != 1 {
		t.Fatalf("incoming receipt leaked hidden origin: %v", inReceipt)
	}

	// Explicit unreadable repository_id fails in authorization with not_found ("unknown repository") before message lookup.
	_, err = f.s.CallAuthorized(t.Context(), readOnly, "ui_receipts", Request{Key: messageID, RepositoryID: repoC})
	consoleError(t, err, "not_found")
	var domain *Error
	if !errors.As(err, &domain) || domain.Message != "unknown repository" {
		t.Fatalf("expected unknown repository error, got %v", err)
	}

	// Unknown or unreadable message returns not_found ("unknown message").
	hiddenOnly := call(t, f.s, "messages", sendTo(hiddenSender, "hidden-only", "secret", agentCID))
	for _, id := range []string{"ms_does_not_exist", hiddenOnly["message_id"].(string)} {
		_, err = f.s.CallAuthorized(t.Context(), readOnly, "ui_receipts", Request{Key: id})
		consoleError(t, err, "not_found")
		if !errors.As(err, &domain) || domain.Message != "unknown message" {
			t.Fatalf("expected unknown message error for %s, got %v", id, err)
		}
	}

	// Connector grant without iris.read gets insufficient_scope.
	noReadClient := f.anotherAssistant(t)
	noRead := ConnectorPrincipalFor(noReadClient.tokens(t, ConnectorScopeRead, 3).AccessToken, connectorTestResource)
	if _, err := f.s.db.Exec("UPDATE ConnectorGrant SET access_scopes='offline_access' WHERE client_id=?", noReadClient.client.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.CallAuthorized(t.Context(), noRead, "ui_receipts", Request{Key: messageID})
	consoleError(t, err, "insufficient_scope")
}
