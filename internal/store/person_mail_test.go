package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestNewestPersonMailShowsTheCurrentLabelOnlyInsideTheRecipientRepository(t *testing.T) {
	s, irisAgent, irisOut, sampleAgent, sampleOut := crossRepo(t)
	if _, ok := call(t, s, "ui_overview", Request{})["newest_mail"]; ok {
		t.Fatal("an empty mailbox named a newest message")
	}
	label, tone := "Zebra", "bell"
	irisAgent.Label, irisAgent.Tone = &label, &tone
	call(t, s, "agent_presence", irisAgent)
	same := call(t, s, "messages", sendTo(irisAgent, "same", "for you", "human"))
	mail := call(t, s, "ui_overview", Request{})["newest_mail"].(map[string]any)
	if mail["id"] != same["message_id"] || mail["thread_id"] != same["thread_id"] || mail["sender"] != agentName(irisOut) || mail["label"] != "Zebra" || mail["tone"] != "bell" || len(mail) != 5 {
		t.Fatalf("newest mail: %v", mail)
	}
	cleared := ""
	irisAgent.Tone = &cleared
	call(t, s, "agent_presence", irisAgent)
	mail = call(t, s, "ui_overview", Request{})["newest_mail"].(map[string]any)
	if _, ok := mail["tone"]; ok || mail["label"] != "Zebra" {
		t.Fatalf("cleared tone stayed on the message: %v", mail)
	}

	hidden, knock := "HiddenSample", "knock"
	sampleAgent.Label, sampleAgent.Tone = &hidden, &knock
	call(t, s, "agent_presence", sampleAgent)
	irisRepo := irisOut["repository_id"].(string)
	sampleRepo := sampleOut["repository_id"].(string)
	call(t, s, "messages", sendTo(sampleAgent, "sample-box", "in sample", "human"))
	s.clock.(*fakeClock).advance(time.Second)
	cross := call(t, s, "messages", sendTo(sampleAgent, "cross", "across", "human:"+irisRepo))
	mail = call(t, s, "ui_overview", Request{})["newest_mail"].(map[string]any)
	if mail["id"] != cross["message_id"] || mail["thread_id"] != cross["thread_id"] || mail["sender"] != agentName(sampleOut) || len(mail) != 3 {
		t.Fatalf("cross-repository mail kept a label: %v", mail)
	}

	irisReader := createTestConsoleAccount(t, s, "Iris reader", "member")
	giveReadGrant(t, s, irisReader, irisRepo, "ro")
	seen := accountRead(t, s, readConsolePrincipal(t, s, irisReader), "ui_overview", Request{})["newest_mail"].(map[string]any)
	if seen["id"] != cross["message_id"] || seen["thread_id"] != cross["thread_id"] || seen["sender"] != agentName(sampleOut) || len(seen) != 3 {
		t.Fatalf("member saw a label from a repository they cannot read: %v", seen)
	}
	sampleReader := createTestConsoleAccount(t, s, "Sample reader", "member")
	giveReadGrant(t, s, sampleReader, sampleRepo, "ro")
	own := accountRead(t, s, readConsolePrincipal(t, s, sampleReader), "ui_overview", Request{})["newest_mail"].(map[string]any)
	if own["sender"] != agentName(sampleOut) || own["label"] != "HiddenSample" || own["tone"] != "knock" {
		t.Fatalf("member missed the label in a repository they can read: %v", own)
	}
}

func TestOverviewIdentifiesSharedAndPersonalMessagesIndividually(t *testing.T) {
	f := newPersonFixture(t)
	reader := readConsolePrincipal(t, f.s, f.reader)
	both := f.mail(t, f.operator, Request{
		RepositoryID: f.repoA, Key: "both", To: []string{"human"}, People: []string{f.reader.ID}, Body: "to both",
	})
	expectMail := func(sharedID, personalID any) {
		t.Helper()
		out := accountRead(t, f.s, reader, "ui_overview", Request{})
		shared := out["newest_mail"].(map[string]any)
		personal := out["newest_to_you"].(map[string]any)
		if shared["id"] != sharedID || personal["id"] != personalID ||
			shared["thread_id"] != both["thread_id"] || personal["thread_id"] != both["thread_id"] {
			t.Fatalf("newest shared %v and personal %v, want IDs %v and %v in thread %v", shared, personal, sharedID, personalID, both["thread_id"])
		}
	}
	expectMail(both["message_id"], both["message_id"])

	// The last stored message is the newest, also when the clock has stepped back.
	f.s.clock.(*fakeClock).wall = f.s.clock.Now().Add(-time.Hour)
	reader = readConsolePrincipal(t, f.s, f.reader)
	reply := consoleCall(t, f.s, readConsolePrincipal(t, f.s, f.operator), "ui_messages", Request{
		RepositoryID: f.repoA, Key: "shared-reply", To: []string{"human"}, Body: "shared reply", ReplyTo: both["message_id"].(string),
	})
	expectMail(reply["message_id"], both["message_id"])

	outside := accountRead(t, f.s, readConsolePrincipal(t, f.s, f.outside), "ui_overview", Request{})
	if outside["newest_mail"] != nil || outside["newest_to_you"] != nil {
		t.Fatalf("overview exposed inaccessible arrivals: %v", outside)
	}
}

// The newest mail to people comes from their mailboxes. Reading all the deliveries of the hub
// first took four tenths of a second of every overview (#778).
func TestNewestPersonMailReadsOnlyThePeoplesMailboxes(t *testing.T) {
	tr := &sqlTracer{}
	s, err := openDatabase(t.TempDir()+"/newest.db", newSyncFakeClock(time.Unix(1800000000, 0)), registerTraceDriver(tr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	a, aOut := thirdReadRepository(t, s, "readable")
	b, bOut := thirdReadRepository(t, s, "other")
	aRepo := aOut["repository_id"].(string)
	first := call(t, s, "messages", sendTo(a, "first", "to a's human", "human"))["message_id"]
	second := call(t, s, "messages", sendTo(b, "second", "to b's human", "human"))["message_id"]
	read := call(t, s, "messages", sendTo(a, "read", "to a's human", "human"))
	call(t, s, "ui_read", Request{Key: read["thread_id"].(string), RepositoryID: aRepo, LastMessageID: read["message_id"].(string)})
	call(t, s, "messages", sendTo(a, "agents", "to b", agentName(bOut)))
	member := createTestConsoleAccount(t, s, "Member", "member")
	giveReadGrant(t, s, member, aRepo, "ro")

	for _, c := range []struct {
		reader ConsoleAccount
		want   any
	}{
		{createTestConsoleAccount(t, s, "Operator", "operator"), second},
		{member, first},
	} {
		principal := readConsolePrincipal(t, s, c.reader)
		tr.reset(true)
		mail := accountRead(t, s, principal, "ui_overview", Request{})["newest_mail"].(map[string]any)
		statements := tr.snapshot()
		tr.reset(false)
		if mail["id"] != c.want {
			t.Errorf("the %s got %v, want %v", c.reader.Role, mail["id"], c.want)
		}
		reads := 0
		for _, st := range statements {
			if !strings.HasPrefix(st.SQL, newestPersonMailSQL) {
				continue
			}
			reads++
			if plan := consoleExplainLines(t, s.db, st.SQL, st.Args); !planHas(plan,
				"SCAN human",
				"SEARCH d USING INDEX retention_delivery_recipient (recipient_agent_id=?)",
				"SEARCH Ack USING COVERING INDEX sqlite_autoindex_Ack_1 (delivery_id=?)",
				"SEARCH m USING INDEX sqlite_autoindex_Message_1 (id=?)") {
				t.Errorf("the %s does not start at the people's mailboxes:\n%s", c.reader.Role, strings.Join(plan, "\n"))
			}
		}
		if reads != 1 {
			t.Errorf("the %s read the newest mail %d times", c.reader.Role, reads)
		}
	}
}

func TestNewestPersonMailBreaksSameMillisecondTiesByInsertionOrder(t *testing.T) {
	s, _, _ := testStore(t)
	a, _ := session(t, s, 1)
	s.clock.(*fakeClock).advance(time.Second)

	// Keep clock frozen so every message shares created_ms, and force a random delivery id
	// ordering inversion so id DESC would pick an older message while rowid DESC picks newest.
	first := call(t, s, "messages", sendTo(a, "tie-0", "first", "human"))
	maxDeliveryID := firstDelivery(first)["id"].(string)
	var latestThread string
	for i := 1; i <= 64; i++ {
		sent := call(t, s, "messages", sendTo(a, fmt.Sprintf("tie-%d", i), "later", "human"))
		latestThread = sent["thread_id"].(string)
		did := firstDelivery(sent)["id"].(string)
		if did < maxDeliveryID {
			break
		}
		maxDeliveryID = did
	}
	mail := call(t, s, "ui_overview", Request{})["newest_mail"].(map[string]any)
	if mail["thread_id"] != latestThread {
		t.Fatalf("same-millisecond tie picked %v instead of newest insertion %s", mail["thread_id"], latestThread)
	}
}
