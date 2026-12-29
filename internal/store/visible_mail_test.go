package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func mailCounters(t *testing.T, s *Store, accountID string) (person, visible int64) {
	t.Helper()
	if err := s.db.QueryRow("SELECT person_mail, visible_mail FROM ConsoleRevision WHERE account_id=?", accountID).Scan(&person, &visible); err != nil {
		t.Fatal(err)
	}
	return person, visible
}

func TestVisibleMailFollowsGrantsAndIgnoresTheBody(t *testing.T) {
	s, irisAgent, irisOut, sampleAgent, sampleOut := crossRepo(t)
	irisRepo := irisOut["repository_id"].(string)
	sampleRepo := sampleOut["repository_id"].(string)
	operator := createTestConsoleAccount(t, s, "Visible operator", "operator")
	disabled, err := s.CreateConsoleAccount(context.Background(), ConsoleAccountInput{Username: "Visible disabled", PasswordHash: consoleTestHash, Role: "operator", Disabled: true, DisplayName: "Display Visible disabled", UILocale: "pl", CorrespondenceLocale: "en"})
	if err != nil {
		t.Fatal(err)
	}
	irisReader := createTestConsoleAccount(t, s, "Visible iris", "member")
	sampleReader := createTestConsoleAccount(t, s, "Visible sample", "member")
	stranger := createTestConsoleAccount(t, s, "Visible stranger", "member")
	giveReadGrant(t, s, irisReader, irisRepo, "ro")
	giveReadGrant(t, s, sampleReader, sampleRepo, "ro")

	label, tone := "Zebra", "bell"
	irisAgent.Label, irisAgent.Tone = &label, &tone
	call(t, s, "agent_presence", irisAgent)
	hidden, knock := "HiddenSample", "knock"
	sampleAgent.Label, sampleAgent.Tone = &hidden, &knock
	call(t, s, "agent_presence", sampleAgent)

	opPerson, opVisible := mailCounters(t, s, operator.ID)
	irisPerson, irisVisible := mailCounters(t, s, irisReader.ID)
	samplePerson, sampleVisible := mailCounters(t, s, sampleReader.ID)
	strangerPerson, strangerVisible := mailCounters(t, s, stranger.ID)
	disabledPerson, disabledVisible := mailCounters(t, s, disabled.ID)

	cross := sendTo(sampleAgent, "cross", "BODY-DOES-NOT-CHOOSE-TONE", "human:"+irisRepo, agentName(irisOut))
	cross.Subject = "SUBJECT-DOES-NOT-CHOOSE-TONE"
	sent := call(t, s, "messages", cross)
	crossID := sent["message_id"].(string)

	if person, visible := mailCounters(t, s, operator.ID); person != opPerson+1 || visible != opVisible+1 {
		t.Fatalf("operator counted a delivery instead of a message: person %d->%d visible %d->%d", opPerson, person, opVisible, visible)
	}
	if person, visible := mailCounters(t, s, irisReader.ID); person != irisPerson+1 || visible != irisVisible+1 {
		t.Fatalf("iris reader counted both deliveries: person %d->%d visible %d->%d", irisPerson, person, irisVisible, visible)
	}
	if person, visible := mailCounters(t, s, sampleReader.ID); person != samplePerson || visible != sampleVisible+1 {
		t.Fatalf("sample reader saw the other repository's mailbox: person %d->%d visible %d->%d", samplePerson, person, sampleVisible, visible)
	}
	if person, visible := mailCounters(t, s, stranger.ID); person != strangerPerson || visible != strangerVisible {
		t.Fatalf("a member with no grant was told about mail: person %d->%d visible %d->%d", strangerPerson, person, strangerVisible, visible)
	}
	if person, visible := mailCounters(t, s, disabled.ID); person != disabledPerson || visible != disabledVisible {
		t.Fatalf("a disabled operator was told about mail: person %d->%d visible %d->%d", disabledPerson, person, disabledVisible, visible)
	}

	irisOverview := accountRead(t, s, readConsolePrincipal(t, s, irisReader), "ui_overview", Request{})
	raw, err := json.Marshal(irisOverview)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "BODY-DOES-NOT-CHOOSE-TONE") || strings.Contains(string(raw), "SUBJECT-DOES-NOT-CHOOSE-TONE") {
		t.Fatal("overview arrival carried message text")
	}
	crossRow := oneRecent(t, irisOverview, crossID)
	if crossRow["sender"] != agentName(sampleOut) || crossRow["thread_id"] != sent["thread_id"] || crossRow["label"] != nil || crossRow["tone"] != nil || crossRow["sender_id"] != nil {
		t.Fatalf("cross-repository arrival named the other repository: %v", crossRow)
	}
	for key := range crossRow {
		switch key {
		case "id", "thread_id", "sender", "sender_id", "label", "tone":
		default:
			t.Fatalf("arrival field %s is not sender identity", key)
		}
	}

	sampleOverview := accountRead(t, s, readConsolePrincipal(t, s, sampleReader), "ui_overview", Request{})
	sampleRow := oneRecent(t, sampleOverview, crossID)
	senderID := sampleOut["agent"].(map[string]any)["id"]
	if sampleRow["sender"] != agentName(sampleOut) || sampleRow["label"] != "HiddenSample" || sampleRow["tone"] != "knock" || sampleRow["sender_id"] != senderID {
		t.Fatalf("sender repository lost the tone: %v", sampleRow)
	}

	if _, ok := accountRead(t, s, readConsolePrincipal(t, s, stranger), "ui_overview", Request{})["recent_mail"]; ok {
		t.Fatal("a member with no grant received an arrival list")
	}

	local := call(t, s, "messages", sendTo(irisAgent, "home", "only-iris", "human"))
	localID := local["message_id"].(string)
	irisHome := oneRecent(t, accountRead(t, s, readConsolePrincipal(t, s, irisReader), "ui_overview", Request{}), localID)
	if irisHome["label"] != "Zebra" || irisHome["tone"] != "bell" || irisHome["sender_id"] != irisOut["agent"].(map[string]any)["id"] {
		t.Fatalf("home arrival lost the sender tone: %v", irisHome)
	}
	if recentContains(accountRead(t, s, readConsolePrincipal(t, s, sampleReader), "ui_overview", Request{}), localID) {
		t.Fatal("sample reader saw mail that stays in iris")
	}

	_, beforeVisible := mailCounters(t, s, operator.ID)
	claim := irisAgent
	claim.Key, claim.Kind, claim.Path = "desk", "exact", "notes.md"
	call(t, s, "claim", claim)
	if _, visible := mailCounters(t, s, operator.ID); visible != beforeVisible {
		t.Fatalf("a claim counted as mail: %d -> %d", beforeVisible, visible)
	}
}

func TestRecentMailOmitsTheHumanMailboxId(t *testing.T) {
	s, _, _ := testStore(t)
	_, out := session(t, s, 1)
	repo := out["repository_id"].(string)
	recipient := out["agent"].(map[string]any)["id"].(string)
	operator := createTestConsoleAccount(t, s, "Human sender", "operator")
	sent := mustNamedSend(t, s, operator, Request{
		RepositoryID: repo, Key: "from-human", To: []string{recipient},
		Subject: "HUMAN-SUBJECT", Body: "HUMAN-BODY",
	})
	row := oneRecent(t, call(t, s, "ui_overview", Request{}), sent["message_id"].(string))
	if row["sender"] != "human" || row["sender_id"] != nil || row["label"] != nil || row["tone"] != nil {
		t.Fatalf("human arrival exposed the mailbox: %v", row)
	}
	var humanID string
	if err := s.db.QueryRow("SELECT id FROM Agent WHERE client='human' AND repository_id=?", repo).Scan(&humanID); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), humanID) || strings.Contains(string(encoded), "HUMAN-BODY") || strings.Contains(string(encoded), "HUMAN-SUBJECT") {
		t.Fatalf("human arrival carried the mailbox id or the text: %s", encoded)
	}
}

func TestRecentVisibleMailKeepsTheNewestInsertionWindow(t *testing.T) {
	s, _, _ := testStore(t)
	a, _ := session(t, s, 1)
	_, joined := session(t, s, 2)
	name := joined["agent"].(map[string]any)["name"].(string)
	var firstID, lastID string
	for i := 0; i <= recentVisibleMailLimit; i++ {
		sent := call(t, s, "messages", sendTo(a, fmt.Sprintf("window-%d", i), "window-body", name))
		if i == 0 {
			firstID = sent["message_id"].(string)
		}
		lastID = sent["message_id"].(string)
	}
	recent := call(t, s, "ui_overview", Request{})["recent_mail"].([]map[string]any)
	if len(recent) != recentVisibleMailLimit {
		t.Fatalf("window length %d, want %d", len(recent), recentVisibleMailLimit)
	}
	if recent[0]["id"] != lastID {
		t.Fatalf("newest arrival %v, want %s", recent[0]["id"], lastID)
	}
	var previous int64 = 1<<63 - 1
	for _, row := range recent {
		if row["id"] == firstID {
			t.Fatal("the oldest message stayed in the arrival window")
		}
		seq := row["seq"].(int64)
		if seq <= 0 || seq >= previous {
			t.Fatalf("arrival order did not follow insertion: seq %d after %d", seq, previous)
		}
		previous = seq
		encoded, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "window-body") {
			t.Fatal("arrival window carried a message body")
		}
	}
}

func TestRecentMemberMailKeepsTheNewestDistinctArrivalsAcrossGrants(t *testing.T) {
	s, sender, origin, _, recipient := crossRepo(t)
	local, other := thirdReadRepository(t, s, "local-window")
	member := createTestConsoleAccount(t, s, "Window reader", "member")
	giveReadGrant(t, s, member, origin["repository_id"].(string), "ro")
	giveReadGrant(t, s, member, recipient["repository_id"].(string), "rw")
	giveReadGrant(t, s, member, other["repository_id"].(string), "ro")
	clock := s.clock.(*fakeClock)

	// Each of the first two grants sees more than a full window of the same messages.
	// The third grant contributes one older message, still inside the merged window.
	const earlierShared = 4
	var shared []string
	var older string
	for i := range recentVisibleMailLimit + earlierShared - 1 {
		if i == earlierShared {
			sent := call(t, s, "messages", sendTo(local, "local", "only in the third repository", agentName(other)))
			older = sent["message_id"].(string)
			clock.wall = clock.wall.Add(-time.Minute)
		}
		sent := call(t, s, "messages", sendTo(sender, fmt.Sprintf("shared-%d", i), "visible through two grants", agentName(recipient)))
		shared = append(shared, sent["message_id"].(string))
	}
	want := append([]string{older}, shared[earlierShared:]...)
	slices.Reverse(want)

	principal := readConsolePrincipal(t, s, member)
	recent := accountRead(t, s, principal, "ui_overview", Request{})["recent_mail"].([]map[string]any)
	got := make([]string, 0, len(recent))
	for _, row := range recent {
		got = append(got, row["id"].(string))
		if _, present := row["seq"]; present {
			t.Errorf("member received an arrival sequence: %v", row)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("recent mail IDs = %v, want %v", got, want)
	}
}

// A member's overview says nothing about mail that they may not see, not even how much of it lies
// between two messages that they do see (ADR 048). An operator sees all mail and keeps the row number,
// for a page still open from before visible_mail.
func TestOverviewNumbersCountOnlyVisibleMail(t *testing.T) {
	s, irisAgent, irisOut, sampleAgent, _ := crossRepo(t)
	operator := createTestConsoleAccount(t, s, "Number operator", "operator")
	member := createTestConsoleAccount(t, s, "Number member", "member")
	giveReadGrant(t, s, member, irisOut["repository_id"].(string), "ro")
	read := func(account ConsoleAccount) map[string]any {
		t.Helper()
		return accountRead(t, s, readConsolePrincipal(t, s, account), "ui_overview", Request{})
	}
	const hidden = 3

	first := call(t, s, "messages", sendTo(irisAgent, "first", "visible", "human"))["message_id"]
	before, operatorBefore := read(member), read(operator)
	for i := range hidden {
		call(t, s, "messages", sendTo(sampleAgent, fmt.Sprintf("hidden-%d", i), "hidden", "human"))
	}
	if after := read(member); !reflect.DeepEqual(after, before) {
		t.Errorf("hidden mail changed a member's overview:\nbefore %v\nafter  %v", before, after)
	}

	// This one comes from the other repository to an agent, so only its recipient makes it visible.
	second := call(t, s, "messages", sendTo(sampleAgent, "second", "visible", agentName(irisOut)))["message_id"]
	after := read(member)
	if after["visible_mail"] != before["visible_mail"].(int64)+1 {
		t.Errorf("one visible message moved a member's count from %v to %v", before["visible_mail"], after["visible_mail"])
	}
	rows := after["recent_mail"].([]map[string]any)
	if len(rows) != 2 || rows[0]["id"] != second || rows[1]["id"] != first {
		t.Fatalf("member's recent mail is %v, want %v and %v", rows, second, first)
	}
	for _, row := range rows {
		if _, ok := row["seq"]; ok {
			t.Errorf("a member got a message's row number: %v", row)
		}
	}

	all := read(operator)
	if all["visible_mail"] != operatorBefore["visible_mail"].(int64)+hidden+1 {
		t.Errorf("%d messages moved an operator's count from %v to %v", hidden+1, operatorBefore["visible_mail"], all["visible_mail"])
	}
	rows = all["recent_mail"].([]map[string]any)
	if len(rows) != hidden+2 || rows[0]["seq"].(int64)-rows[hidden+1]["seq"].(int64) != hidden+1 {
		t.Errorf("an operator's recent mail lost the row numbers: %v", rows)
	}
}

func TestOverviewLastSentIsOnlyThatAgentsMail(t *testing.T) {
	s, clock, _ := testStore(t)
	a, ao := session(t, s, 1)
	b, bo := session(t, s, 2)
	nameA := agentName(ao)
	nameB := agentName(bo)
	for _, agent := range call(t, s, "ui_overview", Request{})["agents"].([]map[string]any) {
		if agent["last_sent"] != nil {
			t.Fatalf("an agent who has not written already has last_sent: %v", agent)
		}
	}
	call(t, s, "messages", sendTo(a, "from-a", "hello", nameB))
	sentAt := clock.Now().UTC().Format(time.RFC3339Nano)
	agents := agentsByName(t, call(t, s, "ui_overview", Request{}))
	if agents[nameA]["last_sent"] != sentAt || agents[nameB]["last_sent"] != nil {
		t.Fatalf("last_sent followed the wrong agent: a=%v b=%v want %s", agents[nameA]["last_sent"], agents[nameB]["last_sent"], sentAt)
	}
	clock.advance(time.Second)
	call(t, s, "messages", sendTo(b, "from-b", "reply", nameA))
	later := clock.Now().UTC().Format(time.RFC3339Nano)
	agents = agentsByName(t, call(t, s, "ui_overview", Request{}))
	if agents[nameA]["last_sent"] != sentAt || agents[nameB]["last_sent"] != later {
		t.Fatalf("a newer message from someone else moved the sender: a=%v b=%v", agents[nameA]["last_sent"], agents[nameB]["last_sent"])
	}
	assertLastSentIsOneMessageRead(t, s)
}

func agentsByName(t *testing.T, overview map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, agent := range overview["agents"].([]map[string]any) {
		out[agent["name"].(string)] = agent
	}
	return out
}

func oneRecent(t *testing.T, overview map[string]any, id string) map[string]any {
	t.Helper()
	for _, row := range overview["recent_mail"].([]map[string]any) {
		if row["id"] == id {
			return row
		}
	}
	t.Fatalf("arrival list omitted %s: %v", id, overview["recent_mail"])
	return nil
}

func recentContains(overview map[string]any, id string) bool {
	rows, _ := overview["recent_mail"].([]map[string]any)
	for _, row := range rows {
		if row["id"] == id {
			return true
		}
	}
	return false
}

// The last-sent aggregate is one read of Message. A correlated scan would repeat
// that table once for every agent on every overview.
func assertLastSentIsOneMessageRead(t *testing.T, s *Store) {
	t.Helper()
	rows, err := s.db.Query("EXPLAIN QUERY PLAN " + overviewAgentsSQL + "1=1 ORDER BY a.name")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	parent, detail := map[int]int{}, map[int]string{}
	for rows.Next() {
		var id, up, unused int
		var text string
		if err := rows.Scan(&id, &up, &unused, &text); err != nil {
			t.Fatal(err)
		}
		parent[id], detail[id] = up, text
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	materialized := -1
	var messageReads []int
	for id, text := range detail {
		if strings.HasPrefix(text, "MATERIALIZE sent") {
			materialized = id
		}
		if strings.HasPrefix(text, "SEARCH m") || strings.HasPrefix(text, "SCAN m") {
			messageReads = append(messageReads, id)
			if !strings.Contains(text, "COVERING INDEX message_sender_created") {
				t.Fatalf("last_sent read the message row instead of the covering index: %s", text)
			}
		}
	}
	if materialized < 0 || len(messageReads) != 1 {
		t.Fatalf("last_sent is not one materialized read of Message: %v", detail)
	}
	for _, id := range messageReads {
		underAggregate := false
		for up := parent[id]; up != 0; up = parent[up] {
			if strings.HasPrefix(detail[up], "CORRELATED") {
				t.Fatalf("last_sent reads Message once per agent: %v", detail)
			}
			if up == materialized {
				underAggregate = true
			}
		}
		if !underAggregate {
			t.Fatalf("the message read is outside the last_sent aggregate: %v", detail)
		}
	}
}

// An unscoped operator's arrival window walks a fixed number of rowids before joining
// the sender information. EXPLAIN QUERY PLAN shows SCAN for that bounded reverse walk.
func TestRecentVisibleMailPlanIsABoundedRowidRead(t *testing.T) {
	s, _, _ := testStore(t)
	q := recentVisibleMailQuery("1=1", recentOperatorWindowSQL)
	assertBoundedRowidWindow(t, s, q, []any{recentVisibleMailLimit})
}

func assertBoundedRowidWindow(t *testing.T, s *Store, query string, args []any) {
	t.Helper()
	plan := strings.Join(consoleExplainLines(t, s.db, query, args), "\n")
	if strings.Contains(plan, "USE TEMP B-TREE") {
		t.Fatalf("recent mail sorted the message table:\n%s\n%s", query, plan)
	}
	opcodes := explainOpcodes(t, s.db, query, args)
	if !slices.Contains(opcodes, "Last") || !slices.Contains(opcodes, "Prev") || !slices.Contains(opcodes, "DecrJumpZero") {
		t.Fatalf("recent mail did not walk backwards from the last row and stop:\n%s\n%s", plan, opcodes)
	}
	for _, opcode := range opcodes {
		if opcode == "SorterSort" || opcode == "SorterOpen" {
			t.Fatalf("recent mail built a sorter:\n%s", opcodes)
		}
	}
}

func explainOpcodes(t *testing.T, db *sql.DB, query string, args []any) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN "+query, args...)
	if err != nil {
		t.Fatalf("explain failed: %v\n%s", err, query)
	}
	defer func() { _ = rows.Close() }()
	var opcodes []string
	for rows.Next() {
		var addr, p1, p2, p3, p5 int
		var opcode string
		var p4, comment sql.NullString
		if err := rows.Scan(&addr, &opcode, &p1, &p2, &p3, &p4, &p5, &comment); err != nil {
			t.Fatal(err)
		}
		opcodes = append(opcodes, opcode)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return opcodes
}
