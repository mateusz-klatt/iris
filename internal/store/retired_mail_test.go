package store

import (
	"errors"
	"slices"
	"testing"
)

func TestRetiredMailboxKeepsHistoricalMailAndRejectsNewAddresses(t *testing.T) {
	s, retired, mailbox, peer, peerMailbox := crossRepo(t)
	repo, peerRepo := mailbox["repository_id"].(string), peerMailbox["repository_id"].(string)
	agent := mailbox["agent"].(map[string]any)
	originalID, originalName := agent["id"].(string), agent["name"].(string)
	label := originalName + " (retired)"

	call(t, s, "contact", Request{RepositoryID: repo, Agent: originalID})
	sent := call(t, s, "messages", sendTo(retired, "sent", "outgoing retention evidence", agentName(peerMailbox)))
	threadID, sentID := sent["thread_id"].(string), sent["message_id"].(string)
	outgoingID := firstDelivery(sent)["id"].(string)
	reply := sendTo(peer, "reply", "reply retention evidence", "repo:"+repo)
	reply.ReplyTo = sentID
	replied := call(t, s, "messages", reply)
	replyID := replied["message_id"].(string)
	delivery := call(t, s, "inbox", retired)["deliveries"].([]map[string]any)[0]
	ack := retired
	ack.Key, ack.Attempt = delivery["id"].(string), number(delivery["attempt"])
	call(t, s, "ack", ack)
	before := receiptOf(t, s, peer, replyID)
	if before["state"] != "acked" || before["at"] == nil {
		t.Fatalf("missing accepted receipt before retirement: %v", before)
	}
	call(t, s, "end", retired)

	// Age the retention clock independently of the live peer's monotonic lease.
	clock := s.clock.(*fakeClock)
	clock.wall = clock.wall.Add(finishedHorizon)
	sweep(t, s)

	inbox := call(t, s, "inbox", peer)["deliveries"].([]map[string]any)
	if len(inbox) != 1 || inbox[0]["sender"] != label || inbox[0]["id"] != outgoingID || inbox[0]["attempt"] != int64(1) || inbox[0]["from_repository_id"] != repo || inbox[0]["cross_repository"] != true {
		t.Fatalf("retirement changed the queued cross-repository message: %v", inbox)
	}
	for op, key := range map[string]string{"read_body": outgoingID, "read_message_body": sentID} {
		read := peer
		read.Key = key
		got := call(t, s, op, read)
		if got["sender"] != label || got["body"] != "outgoing retention evidence" {
			t.Fatalf("%s changed mail attribution or body: %v", op, got)
		}
	}
	for _, op := range []string{"history", "thread"} {
		history := peer
		history.Key, history.Q = threadID, "outgoing"
		got := call(t, s, op, history)["messages"].([]map[string]any)
		if len(got) != 1 || got[0]["sender"] != label || got[0]["message_id"] != sentID || got[0]["thread_id"] != threadID {
			t.Fatalf("%s lost search results or attribution: %v", op, got)
		}
	}

	receipt := receiptOf(t, s, peer, replyID)
	if receipt["recipient"] != label || receipt["state"] != "acked" || receipt["at"] != before["at"] || receipt["repository_id"] != repo {
		t.Fatalf("retirement changed a settled receipt: before %v, after %v", before, receipt)
	}
	member := operationAccount(t, s, "RetiredMailReader")
	grantNamed(t, s, member, peerRepo, "rw")
	view := consoleTestPrincipal(t, s, member)
	thread := consoleCall(t, s, view, "ui_thread", Request{RepositoryID: peerRepo, Key: threadID})["messages"].([]map[string]any)
	if len(thread) != 2 || thread[0]["sender"] != label || thread[0]["repository_id"] != nil || len(thread[1]["recipients"].([]map[string]any)) != 0 {
		t.Fatalf("retirement changed the recipient repository's console envelope: %v", thread)
	}
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	threads := consoleCall(t, s, view, "ui_threads", Request{RepositoryID: peerRepo, Q: "outgoing"})["threads"].([]map[string]any)
	if len(threads) != 1 || threads[0]["id"] != threadID || !slices.Contains(threads[0]["participants"].([]string), label) {
		t.Fatalf("console search lost the retired participant: %v", threads)
	}
	grantNamed(t, s, member, repo, "rw")
	threads = consoleCall(t, s, view, "ui_threads", Request{Agent: originalID})["threads"].([]map[string]any)
	if len(threads) != 1 || threads[0]["id"] != threadID {
		t.Fatalf("the authorized historical participant filter no longer finds the thread: %v", threads)
	}
	gotThread := consoleCall(t, s, view, "ui_thread", Request{Key: threadID})["messages"].([]map[string]any)
	recipients := gotThread[1]["recipients"].([]map[string]any)
	if len(recipients) != 1 || recipients[0]["name"] != label || recipients[0]["state"] != "acked" {
		t.Fatalf("authorized console thread lost its recipient: %v", gotThread)
	}
	consoleReceipt := consoleCall(t, s, view, "ui_receipts", Request{Key: replyID})["recipients"].([]map[string]any)
	if len(consoleReceipt) != 1 || consoleReceipt[0]["recipient"] != label || consoleReceipt[0]["id"] != delivery["id"] || consoleReceipt[0]["at"] != before["at"] || consoleReceipt[0]["state"] != "acked" {
		t.Fatalf("authorized console receipt lost historical identity or state: %v", consoleReceipt)
	}

	for _, directory := range []struct {
		operation string
		request   Request
	}{{"ui_overview", Request{}}, {"agents", Request{All: true}}} {
		rows := call(t, s, directory.operation, directory.request)["agents"].([]map[string]any)
		if len(rows) != 1 || rows[0]["name"] != agentName(peerMailbox) {
			t.Fatalf("%s did not list only the remaining Agent: %v", directory.operation, rows)
		}
	}
	if peers := call(t, s, "agents", Request{RepositoryID: repo})["agents"].([]map[string]any); len(peers) != 0 {
		t.Fatalf("peers still listed the retired Agent: %v", peers)
	}
	for _, address := range []string{originalID, originalName, label} {
		expectError(t, s, "messages", sendTo(peer, "new", "retired address", address), "not_found")
		expectError(t, s, "contact", Request{RepositoryID: repo, Agent: address}, "bad_request")
	}
	_, err := s.CallConsole(t.Context(), view, "ui_messages", Request{RepositoryID: peerRepo, To: []string{originalID}, Key: "console-refused"})
	consoleError(t, err, "not_found")
	if rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND contact_agent_id IS NULL", repo) != 1 {
		t.Fatal("retirement left the repository's contact assigned")
	}
	fallback := firstDelivery(call(t, s, "messages", sendTo(peer, "new-contact", "human copy", "repo:"+repo)))
	if fallback["recipient"] != "human" || fallback["repository_id"] != repo {
		t.Fatalf("repository mail no longer reached its human inbox: %v", fallback)
	}

	replacement := call(t, s, "sessions", Request{Client: "claude", Host: "home", SessionID: "i", Cwd: "/src/iris", Worktree: "/src/iris", RemoteURL: "https://github.com/team/iris.git", RootCommit: "iris-root", Source: "hook"})
	if replacement["agent"].(map[string]any)["id"] == originalID {
		t.Fatalf("registration revived the retired mailbox: %v", replacement)
	}
	newOwner := Request{ExecutionID: replacement["execution_id"].(string), Generation: replacement["generation"].(int64), Key: ack.Key, Handled: true}
	expectError(t, s, "ack", newOwner, "not_found")
	newOwner.Key = sentID
	expectError(t, s, "read_message_body", newOwner, "not_found")
	if got := receiptOf(t, s, peer, replyID); got["state"] != "acked" || got["at"] != before["at"] {
		t.Fatalf("a replacement changed the old receipt: %v", got)
	}

	call(t, s, "forget", Request{Agent: originalName})
	if rowCount(t, s, "SELECT COUNT(*) FROM Message WHERE id=?", sentID) != 0 ||
		rowCount(t, s, "SELECT COUNT(*) FROM Delivery WHERE id=?", ack.Key) != 0 ||
		rowCount(t, s, "SELECT COUNT(*) FROM Message WHERE id=?", replyID) != 1 ||
		rowCount(t, s, "SELECT COUNT(*) FROM Delivery WHERE id=?", fallback["id"]) != 1 {
		t.Fatal("explicit forget did not remove the retired sender's message and incoming delivery while preserving the peer's mail")
	}
}

func TestRetirementPreservesAnOutstandingConsoleRetry(t *testing.T) {
	s, clock, _ := testStore(t)
	recipient, mailbox := session(t, s, 1)
	repo := mailbox["repository_id"].(string)
	agentID := mailbox["agent"].(map[string]any)["id"].(string)
	account := operationAccount(t, s, "RetainedConsoleAuthor")
	grantNamed(t, s, account, repo, "rw")
	principal := consoleTestPrincipal(t, s, account)
	request := Request{RepositoryID: repo, To: []string{agentID}, Key: "accepted", Body: "reviewed content"}
	accepted := consoleCall(t, s, principal, "ui_messages", request)
	if _, err := s.EditConsoleProfile(t.Context(), principal, account.EditRevision, "Changed display name", "en", "en"); err != nil {
		t.Fatal(err)
	}
	fetched := call(t, s, "inbox", recipient)["deliveries"].([]map[string]any)[0]
	ack := recipient
	ack.Key, ack.Attempt = fetched["id"].(string), number(fetched["attempt"])
	call(t, s, "ack", ack)

	// A wall-clock correction can leave the accepted retry inside its horizon even
	// when the end timestamp is old enough for retention. Leases use the other clock.
	now := clock.wall
	clock.wall = now.Add(-finishedHorizon)
	call(t, s, "end", recipient)
	clock.wall = now
	sweep(t, s)

	replayed := consoleCall(t, s, principal, "ui_messages", request)
	if replayed["message_id"] != accepted["message_id"] || firstDelivery(replayed)["id"] != ack.Key || firstDelivery(replayed)["recipient"] != agentName(mailbox)+" (retired)" || replayed["sender_account_id"] != account.ID || replayed["sender_display_name"] != account.DisplayName {
		t.Fatalf("retirement changed the accepted console send or its authorship: %v", replayed)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Message") != 1 || rowCount(t, s, "SELECT COUNT(*) FROM Delivery") != 1 {
		t.Fatal("console replay sent another copy")
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE actor_account_id=? AND target_account_id=? AND action='profile'", account.ID, account.ID) != 1 {
		t.Fatal("retirement changed the account's audit history")
	}
}

func TestOperatorRepositoryLookupSkipsRetiredTombstones(t *testing.T) {
	s, clock, _ := testStore(t)
	recipient, mailbox := session(t, s, 1)
	repo := mailbox["repository_id"].(string)
	agentID := mailbox["agent"].(map[string]any)["id"].(string)
	agentOriginalName := agentName(mailbox)

	operator := createTestConsoleAccount(t, s, "RetiredLookupOperator", "operator")
	principal := consoleTestPrincipal(t, s, operator)
	// Accept one operator send with no explicit repository_id before retirement so we
	// also verify its cached replay still succeeds after the recipient becomes a tombstone.
	priorReq := Request{To: []string{agentID}, Key: "operator-pre-retire", Body: "sent before retirement"}
	accepted := consoleCall(t, s, principal, "ui_messages", priorReq)
	fetched := call(t, s, "inbox", recipient)["deliveries"].([]map[string]any)[0]
	ack := recipient
	ack.Key, ack.Attempt = fetched["id"].(string), number(fetched["attempt"])
	call(t, s, "ack", ack)

	now := clock.wall
	clock.wall = now.Add(-finishedHorizon)
	call(t, s, "end", recipient)
	clock.wall = now
	if removed := sweep(t, s); removed["agents"] != 1 {
		t.Fatalf("recipient did not retire: %+v", removed)
	}

	// Both legacy and named-operator sends without repository_id must fail at
	// operatorRepository lookup ("unknown recipient") instead of resolving the tombstone.
	before := databaseState(t, s)
	for _, target := range []string{agentID, agentOriginalName} {
		_, err := s.Call(t.Context(), "ui_messages", Request{To: []string{target}, Key: "legacy-" + target, Body: "blocked"})
		var storeErr *Error
		if !errors.As(err, &storeErr) || storeErr.Code != "not_found" || storeErr.Message != "unknown recipient" {
			t.Fatalf("legacy ui_messages(%s) = %v, want not_found unknown recipient", target, err)
		}
		_, err = s.CallConsole(t.Context(), principal, "ui_messages", Request{To: []string{target}, Key: "console-" + target, Body: "blocked"})
		if !errors.As(err, &storeErr) || storeErr.Code != "not_found" || storeErr.Message != "unknown recipient" {
			t.Fatalf("console ui_messages(%s) = %v, want not_found unknown recipient", target, err)
		}
	}
	if databaseState(t, s) != before {
		t.Fatal("refused operator lookup against retired tombstone mutated the database")
	}

	// The pre-retirement named-operator retry still replays cleanly before operatorRepository runs.
	replayed := consoleCall(t, s, principal, "ui_messages", priorReq)
	if replayed["message_id"] != accepted["message_id"] || firstDelivery(replayed)["recipient"] != agentOriginalName+" (retired)" {
		t.Fatalf("pre-retirement operator retry changed: %+v", replayed)
	}

	// A new live agent in the same repository still resolves cleanly via operatorRepository.
	_, live := session(t, s, 2)
	sent := consoleCall(t, s, principal, "ui_messages", Request{To: []string{agentName(live)}, Key: "operator-to-live", Body: "live recipient"})
	if sent["reply_address"] != "human:"+repo || firstDelivery(sent)["repository_id"] != repo || firstDelivery(sent)["recipient"] != agentName(live) {
		t.Fatalf("operator send without repository_id did not infer repository from live agent: %+v", sent)
	}
}
