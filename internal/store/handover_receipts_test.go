package store

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// processSession registers an Execution in the checkout that all client processes of these tests
// work in. A new session takes the checkout's first free mailbox: claude-host-w, then
// claude-host-w-2, and so on.
func processSession(t *testing.T, s *Store, r Request) (Request, string) {
	t.Helper()
	r.Client, r.Host, r.Cwd, r.Worktree = "claude", "host", "/repo/w", "/repo/w"
	r.RemoteURL, r.RootCommit, r.ClientPIDStartMS = "https://example.com/team/project.git", "root", 77
	out := call(t, s, "sessions", r)
	return Request{ExecutionID: out["execution_id"].(string), Generation: out["generation"].(int64)}, agentName(out)
}

// mcpFallback is the Execution that the client process pid's MCP server registers before a hook ran.
func mcpFallback(t *testing.T, s *Store, pid int64) (Request, string) {
	t.Helper()
	return processSession(t, s, Request{Source: "mcp", SessionID: fmt.Sprintf("mcp-%d-77", pid), ClientPID: pid, SingleSession: true, SuccessionProof: true})
}

// hookSession is the session that the hook of the client process pid registers.
func hookSession(t *testing.T, s *Store, pid int64) (Request, string) {
	t.Helper()
	return processSession(t, s, Request{Source: "hook", SessionID: fmt.Sprintf("session-%d", pid), ClientPID: pid})
}

func handOverTo(t *testing.T, s *Store, from, to Request) {
	t.Helper()
	from.HandOver = to.ExecutionID
	call(t, s, "end", from)
}

// expectReceipt compares all that the sender's receipt of a message says with one line for each
// recipient.
func expectReceipt(t *testing.T, s *Store, sender Request, message string, want ...string) {
	t.Helper()
	sender.Key = message
	var got []string
	for _, r := range call(t, s, "receipts", sender)["recipients"].([]map[string]any) {
		line := r["recipient"].(string) + ": " + r["state"].(string)
		if r["at"] != nil {
			line += " at " + r["at"].(string)
		}
		if r["duplicate_of"] != nil {
			line += ", duplicate of " + r["duplicate_of"].(string)
		}
		if r["unreachable"] == true {
			line += ", unreachable"
		}
		got = append(got, line)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the sender's receipt says\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// expectHandedOver expects one state for both copies of a message, which the checkout's first mailbox
// handed over to its second.
func expectHandedOver(t *testing.T, s *Store, sender Request, message, state string) {
	t.Helper()
	expectReceipt(t, s, sender, message, "claude-host-w: "+state+", duplicate of claude-host-w-2", "claude-host-w-2: "+state)
}

// ackOnly acknowledges the one delivery in an Execution's inbox.
func ackOnly(t *testing.T, s *Store, reader Request) Request {
	t.Helper()
	mail := call(t, s, "inbox", reader)["deliveries"].([]map[string]any)
	if len(mail) != 1 {
		t.Fatalf("the inbox has %d deliveries, want 1", len(mail))
	}
	reader.Key, reader.Attempt = mail[0]["id"].(string), mail[0]["attempt"].(int64)
	call(t, s, "ack", reader)
	return reader
}

// deliveryTo is the id of a message's delivery to the mailbox name.
func deliveryTo(t *testing.T, s *Store, message, name string) string {
	t.Helper()
	var id string
	if err := s.db.QueryRow("SELECT d.id FROM Delivery d JOIN Agent a ON a.id=d.recipient_agent_id WHERE d.message_id=? AND a.name=?", message, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A handover settles the stray copy of a message that both mailboxes have. Nobody has read it, so
// the sender sees the state of the copy that stays, and acked only once that one is.
func TestAReceiptFollowsTheCopyThatAHandoverKeeps(t *testing.T) {
	s, clock, _ := testStore(t)
	sender, _ := session(t, s, 9)
	fallback, stray := mcpFallback(t, s, 4242)
	hook, name := hookSession(t, s, 4242)
	at := func(state string) string { return state + " at " + clock.Now().UTC().Format(time.RFC3339Nano) }

	// The session has done the first message before the handover, and has not seen the second one.
	earlier := call(t, s, "messages", sendTo(sender, "earlier", "b", stray, name))["message_id"].(string)
	done := ackOnly(t, s, hook)
	done.Handled = true
	call(t, s, "ack", done)
	handled := at("handled")
	message := call(t, s, "messages", sendTo(sender, "both", "b", stray, name))["message_id"].(string)
	// The fallback has fetched both and acknowledged neither.
	call(t, s, "inbox", fallback)
	clock.advance(time.Second)
	handOverTo(t, s, fallback, hook)
	expectHandedOver(t, s, sender, earlier, handled)
	expectHandedOver(t, s, sender, message, "pending")

	call(t, s, "inbox", hook)
	expectHandedOver(t, s, sender, message, "inflight")
	clock.advance(time.Minute)
	read := ackOnly(t, s, hook)
	expectHandedOver(t, s, sender, message, at("acked"))
	clock.advance(time.Minute)
	read.Handled = true
	call(t, s, "ack", read)
	expectHandedOver(t, s, sender, message, at("handled"))
}

// A mailbox can hand over a message that an earlier handover left in it. The first copy then
// follows the last one, not the one between them, which nobody read either.
func TestAReceiptFollowsAChainOfHandovers(t *testing.T) {
	s, clock, _ := testStore(t)
	sender, _ := session(t, s, 9)
	first, one := mcpFallback(t, s, 1001)
	second, two := hookSession(t, s, 1001)
	third, three := hookSession(t, s, 1002)
	message := call(t, s, "messages", sendTo(sender, "three", "b", one, two, three))["message_id"].(string)
	handOverTo(t, s, first, second)
	// Neither session reads it. Two later processes work in the same checkout, and their sessions
	// take the three mailboxes.
	call(t, s, "end", second)
	call(t, s, "end", third)
	_, takesOne := hookSession(t, s, 1003)
	next, takesTwo := mcpFallback(t, s, 1004)
	last, takesThree := hookSession(t, s, 1004)
	if takesOne != one || takesTwo != two || takesThree != three {
		t.Fatalf("the later sessions have the mailboxes %s, %s and %s", takesOne, takesTwo, takesThree)
	}
	handOverTo(t, s, next, last)
	expectReceipt(t, s, sender, message, "claude-host-w: pending, duplicate of claude-host-w-3", "claude-host-w-2: pending, duplicate of claude-host-w-3", "claude-host-w-3: pending")
	ackOnly(t, s, last)
	acked := ": acked at " + clock.Now().UTC().Format(time.RFC3339Nano)
	expectReceipt(t, s, sender, message, "claude-host-w"+acked+", duplicate of claude-host-w-3", "claude-host-w-2"+acked+", duplicate of claude-host-w-3", "claude-host-w-3"+acked)
}

// A settled copy stands for the one that stays. With that one forgotten the hub no longer knows
// what became of the message, so the receipt leaves out both and says acked for neither.
func TestAReceiptLeavesOutADuplicateOfForgottenMail(t *testing.T) {
	s, _, _ := testStore(t)
	sender, _ := session(t, s, 9)
	fallback, stray := mcpFallback(t, s, 4242)
	hook, name := hookSession(t, s, 4242)
	message := call(t, s, "messages", sendTo(sender, "both", "b", stray, name))["message_id"].(string)
	handOverTo(t, s, fallback, hook)
	call(t, s, "end", hook)
	call(t, s, "forget", Request{Agent: name})
	expectReceipt(t, s, sender, message)

	// Forgetting the stray mailbox leaves the other copy as it was.
	fallback, stray = mcpFallback(t, s, 5151)
	hook, name = hookSession(t, s, 5151)
	message = call(t, s, "messages", sendTo(sender, "again", "b", stray, name))["message_id"].(string)
	handOverTo(t, s, fallback, hook)
	call(t, s, "forget", Request{Agent: stray})
	expectReceipt(t, s, sender, message, name+": pending")
}

// A merge moves mailboxes to another repository and keeps their deliveries, so a settled copy still
// finds the one that stays.
func TestAReceiptAfterAHandoverSurvivesARepositoryMerge(t *testing.T) {
	s, _, _ := testStore(t)
	fallback, stray := mcpFallback(t, s, 4242)
	hook, name := hookSession(t, s, 4242)
	_, here, sender, there := mergeSplit(t, s)
	message := call(t, s, "messages", sendTo(sender, "both", "b", stray, name))["message_id"].(string)
	handOverTo(t, s, fallback, hook)
	call(t, s, "merge", mergeRequest(here["repository_id"].(string), there["repository_id"].(string), false))
	expectHandedOver(t, s, sender, message, "pending")
	call(t, s, "inbox", hook)
	expectHandedOver(t, s, sender, message, "inflight")
}

// The next session of the stray mailbox can say neither acked nor handled for a copy that only a
// handover settled: handled needs an acknowledgement first (ADR 005).
func TestASettledDuplicateCannotBeAcknowledgedOrHandled(t *testing.T) {
	s, _, _ := testStore(t)
	sender, _ := session(t, s, 9)
	fallback, stray := mcpFallback(t, s, 4242)
	hook, name := hookSession(t, s, 4242)
	message := call(t, s, "messages", sendTo(sender, "both", "b", stray, name))["message_id"].(string)
	handOverTo(t, s, fallback, hook)
	next, mailbox := hookSession(t, s, 5151)
	if mailbox != stray {
		t.Fatalf("the next session has the mailbox %s, want %s", mailbox, stray)
	}
	next.Key, next.Attempt = deliveryTo(t, s, message, stray), 1
	expectError(t, s, "ack", next, "conflict")
	next.Handled = true
	expectError(t, s, "ack", next, "conflict")
	expectHandedOver(t, s, sender, message, "pending")
}

// olderReceipt is what a hub from before duplicate_of tells a sender, with that hub's own query.
func olderReceipt(t *testing.T, s *Store, message string) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT `+mailAgentLabel+`,a.repository_id,d.state,COALESCE(d.handled_ms,d.acked_ms),
 a.client<>'human' AND d.state IN ('pending','inflight') AND NOT EXISTS(SELECT 1 FROM Execution x WHERE x.agent_id=a.id AND x.state='active')
 FROM DeliveryState d JOIN Agent a ON a.id=d.recipient_agent_id WHERE d.message_id=? ORDER BY a.name`, message)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var name, repo, state string
		var at sql.NullInt64
		var unreachable bool
		if err := rows.Scan(&name, &repo, &state, &at, &unreachable); err != nil {
			t.Fatal(err)
		}
		got = append(got, name+": "+state)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// An older hub on the migrated schema after a rollback gives the right state for the copies that
// this hub settled. It settles its own with an acknowledgement like any other, and nothing can tell
// that one from a reader's: such a copy stays acked, here and there.
func TestAnOlderHubSettlesACopyWithAPlainAcknowledgement(t *testing.T) {
	s, clock, _ := testStore(t)
	sender, _ := session(t, s, 9)
	fallback, stray := mcpFallback(t, s, 4242)
	hook, name := hookSession(t, s, 4242)
	message := call(t, s, "messages", sendTo(sender, "ours", "b", stray, name))["message_id"].(string)
	handOverTo(t, s, fallback, hook)
	if got := olderReceipt(t, s, message); !slices.Equal(got, []string{"claude-host-w: pending", "claude-host-w-2: pending"}) {
		t.Fatalf("the older hub says %q for a copy that this hub settled", got)
	}

	message = call(t, s, "messages", sendTo(sender, "theirs", "b", stray, name))["message_id"].(string)
	settled := deliveryTo(t, s, message, stray)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE Delivery SET execution_id=?,attempt=?,attention=0,receipt_due_ms=NULL WHERE id=?", []any{fallback.ExecutionID, 1, settled}},
		{"INSERT INTO Ack(delivery_id,execution_id,attempt,acked_ms) VALUES(?,?,?,?)", []any{settled, fallback.ExecutionID, 1, clock.Now().UnixMilli()}},
	} {
		if _, err := s.db.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	if got := olderReceipt(t, s, message); !slices.Equal(got, []string{"claude-host-w: acked", "claude-host-w-2: pending"}) {
		t.Fatalf("the older hub says %q for a copy that it settled", got)
	}
	expectReceipt(t, s, sender, message, "claude-host-w: acked at "+clock.Now().UTC().Format(time.RFC3339Nano), "claude-host-w-2: pending")
}

// The upgrade keeps what the database says about earlier handovers and acknowledgements. It can't
// tell the two apart, and it doesn't guess.
func TestTheUpgradeKeepsEarlierReceipts(t *testing.T) {
	s, clock, file := testStore(t)
	sender, _ := session(t, s, 9)
	fallback, stray := mcpFallback(t, s, 4242)
	hook, name := hookSession(t, s, 4242)
	read := call(t, s, "messages", sendTo(sender, "read", "b", name))["message_id"].(string)
	ackOnly(t, s, hook)
	both := call(t, s, "messages", sendTo(sender, "both", "b", stray, name))["message_id"].(string)
	handOverTo(t, s, fallback, hook)
	call(t, s, "end", sender)
	// Without the column, the handover has left what an older hub leaves.
	if _, err := s.db.Exec(removeDuplicateCopySchema + fmt.Sprintf("PRAGMA user_version=%d", latestVersion-1)); err != nil {
		t.Fatal(err)
	}
	before := append(olderReceipt(t, s, read), olderReceipt(t, s, both)...)
	if want := []string{"claude-host-w-2: acked", "claude-host-w: acked", "claude-host-w-2: pending"}; !slices.Equal(before, want) {
		t.Fatalf("before the upgrade the receipts say %q, want %q", before, want)
	}
	s = restart(t, s, file, clock)
	sender, _ = session(t, s, 9)
	acked := ": acked at " + clock.Now().UTC().Format(time.RFC3339Nano)
	expectReceipt(t, s, sender, read, name+acked)
	expectReceipt(t, s, sender, both, stray+acked, name+": pending")
}

// A receipt costs a few index lookups for each copy of its message. The view finds the settlement,
// the copy that stays and that one's acknowledgement by their keys, and never reads a whole table.
func TestReceiptsLookUpOnlyTheCopiesOfTheirMessage(t *testing.T) {
	tr := &sqlTracer{}
	s, err := openDatabase(t.TempDir()+"/receipts.db", newSyncFakeClock(time.Unix(1800000000, 0)), registerTraceDriver(tr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	sender, out := session(t, s, 9)
	fallback, stray := mcpFallback(t, s, 4242)
	hook, name := hookSession(t, s, 4242)
	sent := call(t, s, "messages", sendTo(sender, "both", "b", stray, name))
	message := sent["message_id"].(string)
	handOverTo(t, s, fallback, hook)
	member := createTestConsoleAccount(t, s, "Member", "member")
	giveReadGrant(t, s, member, out["repository_id"].(string), "ro")
	principal := readConsolePrincipal(t, s, member)

	for op, read := range map[string]func(){
		"receipts":    func() { expectHandedOver(t, s, sender, message, "pending") },
		"ui_receipts": func() { accountRead(t, s, principal, "ui_receipts", Request{Key: message}) },
		"ui_thread":   func() { accountRead(t, s, principal, "ui_thread", Request{Key: sent["thread_id"].(string)}) },
	} {
		tr.reset(true)
		read()
		statements := tr.snapshot()
		tr.reset(false)
		views := 0
		for _, st := range statements {
			if !strings.Contains(st.SQL, "FROM DeliveryState") {
				continue
			}
			views++
			plan := consoleExplainLines(t, s.db, st.SQL, st.Args)
			scans := slices.ContainsFunc(plan, func(line string) bool { return strings.HasPrefix(line, "SCAN") })
			if scans || !planHas(plan,
				"SEARCH d USING INDEX sqlite_autoindex_Delivery_2 (message_id=?)",
				"SEARCH own USING INDEX sqlite_autoindex_Ack_1 (delivery_id=?) LEFT-JOIN",
				"SEARCH kept USING INDEX sqlite_autoindex_Delivery_1 (id=?)",
				"SEARCH a USING INDEX sqlite_autoindex_Ack_1 (delivery_id=?) LEFT-JOIN") {
				t.Errorf("%s does not look up the copies of one message:\n%s", op, strings.Join(plan, "\n"))
			}
		}
		if views != 1 {
			t.Errorf("%s read the states %d times", op, views)
		}
	}
}

// Whether the message can reach a reader is asked where its copy stays. The stray mailbox doesn't
// deliver it any more, whoever works there next.
func TestASettledDuplicateIsAsReachableAsTheCopyThatStays(t *testing.T) {
	s, _, _ := testStore(t)
	sender, _ := session(t, s, 9)
	fallback, stray := mcpFallback(t, s, 4242)
	hook, name := hookSession(t, s, 4242)
	message := call(t, s, "messages", sendTo(sender, "both", "b", stray, name))["message_id"].(string)
	handOverTo(t, s, fallback, hook)
	expectHandedOver(t, s, sender, message, "pending")

	call(t, s, "end", hook)
	if _, mailbox := hookSession(t, s, 5151); mailbox != stray {
		t.Fatalf("the next session has the mailbox %s, want %s", mailbox, stray)
	}
	expectReceipt(t, s, sender, message, "claude-host-w: pending, duplicate of claude-host-w-2, unreachable", "claude-host-w-2: pending, unreachable")

	// The name is the one that the receipt gives the other recipient, also for a retired mailbox.
	if _, err := s.db.Exec("UPDATE Agent SET retired_ms=1 WHERE name=?", name); err != nil {
		t.Fatal(err)
	}
	expectReceipt(t, s, sender, message, "claude-host-w: pending, duplicate of claude-host-w-2 (retired), unreachable", "claude-host-w-2 (retired): pending, unreachable")
}

// A session's mailboxes can be in two repositories, since its hook reports the checkout it runs in.
// The state of a settled copy is the state of the other one, so an account that can't read the other
// one's repository gets neither: not in the receipts and not in the thread.
func TestAnAccountSeesASettledCopyOnlyWithTheOneThatStays(t *testing.T) {
	s, _, _ := testStore(t)
	sender, out := session(t, s, 9)
	origin := out["repository_id"].(string)
	fallback, stray := mcpFallback(t, s, 4242)
	elsewhere := call(t, s, "sessions", Request{Client: "claude", Host: "host", SessionID: "session-4242", Cwd: "/repo/other", Worktree: "/repo/other",
		RemoteURL: "https://example.com/team/other.git", RootCommit: "other", Source: "hook", ClientPID: 4242, ClientPIDStartMS: 77})
	hook := Request{ExecutionID: elsewhere["execution_id"].(string), Generation: elsewhere["generation"].(int64)}
	sent := call(t, s, "messages", sendTo(sender, "both", "b", stray, agentName(elsewhere)))
	handOverTo(t, s, fallback, hook)
	call(t, s, "inbox", hook)

	one := createTestConsoleAccount(t, s, "One repository", "member")
	giveReadGrant(t, s, one, origin, "ro")
	both := createTestConsoleAccount(t, s, "Both repositories", "member")
	giveReadGrant(t, s, both, origin, "ro")
	giveReadGrant(t, s, both, elsewhere["repository_id"].(string), "ro")
	line := func(recipient map[string]any, name string) string {
		return fmt.Sprintf("%v: %v, duplicate of %v", recipient[name], recipient["state"], recipient["duplicate_of"])
	}
	for _, c := range []struct {
		reader ConsoleAccount
		want   []string
	}{
		{one, nil},
		{both, []string{"claude-host-other: inflight, duplicate of <nil>", "claude-host-w: inflight, duplicate of claude-host-other"}},
	} {
		principal := readConsolePrincipal(t, s, c.reader)
		var receipts, thread []string
		for _, r := range accountRead(t, s, principal, "ui_receipts", Request{Key: sent["message_id"].(string)})["recipients"].([]map[string]any) {
			receipts = append(receipts, line(r, "recipient"))
		}
		for _, r := range accountRead(t, s, principal, "ui_thread", Request{Key: sent["thread_id"].(string)})["messages"].([]map[string]any)[0]["recipients"].([]map[string]any) {
			thread = append(thread, line(r, "name"))
		}
		if !slices.Equal(receipts, c.want) || !slices.Equal(thread, c.want) {
			t.Errorf("%s reads %q in the receipts and %q in the thread, want %q", c.reader.Username, receipts, thread, c.want)
		}
	}
}

// A member's agent may ask what became of its own mail. The answer names no mailbox in a repository
// that the member can't read, as in the console: neither one that a handover brought the mail to, nor
// one that the member could write to when the mail was sent.
func TestAMembersReceiptsLeaveOutAHiddenMailbox(t *testing.T) {
	h := newMemberHub(t)
	own := h.open(t, "alpha")
	// One client process has its MCP server's mailbox in alpha and its session's in gamma.
	mailbox := func(project, session, source string) (Request, string) {
		t.Helper()
		r := projectCheckout("office", project)
		r.Cwd, r.Worktree, r.WorktreeID = r.Cwd+"-two", r.Worktree+"-two", r.WorktreeID+"-two"
		r.SessionID, r.Source, r.ClientPID, r.ClientPIDStartMS = session, source, 4242, 77
		r.SingleSession, r.SuccessionProof = source == "mcp", source == "mcp"
		out := call(t, h.s, "sessions", r)
		return sessionIn(out), agentName(out)
	}
	server, stray := mailbox("alpha", "mcp-4242-77", "mcp")
	hook, elsewhere := mailbox("gamma", "session-4242", "hook")
	write := func(key string, to ...string) string {
		t.Helper()
		return machineTestCall(t, h.s, h.home, "messages", sendTo(own, key, "text", to...))["message_id"].(string)
	}
	moved := write("moved", stray)
	h.access(t, "member", false, map[string]string{"alpha": "rw", "gamma": "rw"})
	both := write("both", stray, elsewhere, "claude-office-alpha")
	h.access(t, "member", false, map[string]string{"alpha": "rw"})
	handOverTo(t, h.s, server, hook)

	expect := func(message string, want ...string) {
		t.Helper()
		ask := own
		ask.Key = message
		for reader, out := range map[string]map[string]any{
			"the agent":  machineTestCall(t, h.s, h.home, "receipts", ask),
			"the person": accountRead(t, h.s, readConsolePrincipal(t, h.s, h.member), "ui_receipts", Request{Key: message}),
		} {
			var got []string
			for _, r := range out["recipients"].([]map[string]any) {
				got = append(got, fmt.Sprintf("%v: %v, duplicate of %v", r["recipient"], r["state"], r["duplicate_of"]))
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s reads %q, want %q", reader, got, want)
			}
		}
	}
	expect(moved)
	expect(both, "claude-office-alpha: pending, duplicate of <nil>")
	h.access(t, "member", false, map[string]string{"alpha": "rw", "gamma": "ro"})
	expect(moved, "claude-office-gamma-two: pending, duplicate of <nil>")
	expect(both, "claude-office-alpha: pending, duplicate of <nil>", "claude-office-alpha-two: pending, duplicate of claude-office-gamma-two", "claude-office-gamma-two: pending, duplicate of <nil>")
}

// The other way round: the mailbox that gave its mail away is the hidden one, and the copy that stays
// lies in a repository that the member can read.
func TestAMembersReceiptsLeaveOutASettledCopyInAHiddenMailbox(t *testing.T) {
	h := newMemberHub(t)
	own := h.open(t, "alpha")
	mailbox := func(project, session, source string) (Request, string) {
		t.Helper()
		r := projectCheckout("office", project)
		r.Cwd, r.Worktree, r.WorktreeID = r.Cwd+"-two", r.Worktree+"-two", r.WorktreeID+"-two"
		r.SessionID, r.Source, r.ClientPID, r.ClientPIDStartMS = session, source, 4242, 77
		r.SingleSession, r.SuccessionProof = source == "mcp", source == "mcp"
		out := call(t, h.s, "sessions", r)
		return sessionIn(out), agentName(out)
	}
	server, gives := mailbox("gamma", "mcp-4242-77", "mcp")
	hook, keeps := mailbox("alpha", "session-4242", "hook")
	h.access(t, "member", false, map[string]string{"alpha": "rw", "gamma": "rw"})
	ask := own
	ask.Key = machineTestCall(t, h.s, h.home, "messages", sendTo(own, "both", "text", gives, keeps))["message_id"].(string)
	h.access(t, "member", false, map[string]string{"alpha": "rw"})
	handOverTo(t, h.s, server, hook)
	for reader, out := range map[string]map[string]any{
		"the agent":  machineTestCall(t, h.s, h.home, "receipts", ask),
		"the person": accountRead(t, h.s, readConsolePrincipal(t, h.s, h.member), "ui_receipts", Request{Key: ask.Key}),
	} {
		var got []string
		for _, r := range out["recipients"].([]map[string]any) {
			got = append(got, fmt.Sprintf("%v: %v, duplicate of %v", r["recipient"], r["state"], r["duplicate_of"]))
		}
		if want := []string{keeps + ": pending, duplicate of <nil>"}; !slices.Equal(got, want) {
			t.Errorf("%s reads %q, want %q", reader, got, want)
		}
	}
}
