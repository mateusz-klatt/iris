package store

import (
	"context"
	"encoding/json"
	"github.com/mateusz-klatt/iris/internal/tone"
	"strings"
	"testing"
)

const presenceSecret = "ZebraLabel557"

func presence(label, tone string) (labelPtr, tonePtr *string) {
	return &label, &tone
}

func assertNoPresenceSecret(t *testing.T, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), presenceSecret) || strings.Contains(string(raw), "Ada") {
		t.Fatalf("model-facing result contains a label: %s", raw)
	}
}

func TestAgentPresenceStaysOutOfModelContext(t *testing.T) {
	s, _, _ := testStore(t)
	a, ao := session(t, s, 1)
	b, bo := session(t, s, 2)
	label, tone := presence(presenceSecret, "bell")
	saved := call(t, s, "agent_presence", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Label: label, Tone: tone})
	if saved["saved"] != true || len(saved) != 1 {
		t.Fatalf("presence result repeated a value: %v", saved)
	}
	assertNoPresenceSecret(t, saved)

	// Omitting a value leaves it. An empty string clears it. The other agent is untouched.
	kept := call(t, s, "agent_presence", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Tone: tone})
	if kept["saved"] != true {
		t.Fatal(kept)
	}
	var gotLabel, gotTone string
	if err := s.db.QueryRow("SELECT label,tone FROM Agent WHERE id=?", ao["agent"].(map[string]any)["id"]).Scan(&gotLabel, &gotTone); err != nil || gotLabel != presenceSecret || gotTone != "bell" {
		t.Fatalf("label %q tone %q err %v", gotLabel, gotTone, err)
	}
	otherLabel, otherTone := presence("Other", "click")
	call(t, s, "agent_presence", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Label: otherLabel, Tone: otherTone})
	if err := s.db.QueryRow("SELECT label,tone FROM Agent WHERE id=?", ao["agent"].(map[string]any)["id"]).Scan(&gotLabel, &gotTone); err != nil || gotLabel != presenceSecret || gotTone != "bell" {
		t.Fatalf("another execution changed this agent: %q %q %v", gotLabel, gotTone, err)
	}

	blank, blankTone := "", ""
	call(t, s, "agent_presence", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Label: &blank})
	if err := s.db.QueryRow("SELECT label,tone FROM Agent WHERE id=?", ao["agent"].(map[string]any)["id"]).Scan(&gotLabel, &gotTone); err != nil || gotLabel != "" || gotTone != "bell" {
		t.Fatalf("clear label: %q %q %v", gotLabel, gotTone, err)
	}
	call(t, s, "agent_presence", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Label: label, Tone: &blankTone})
	if err := s.db.QueryRow("SELECT label,tone FROM Agent WHERE id=?", ao["agent"].(map[string]any)["id"]).Scan(&gotLabel, &gotTone); err != nil || gotLabel != presenceSecret || gotTone != "" {
		t.Fatalf("clear tone: %q %q %v", gotLabel, gotTone, err)
	}
	call(t, s, "agent_presence", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Tone: tone})

	padded, spacedTone := "  Ada  ", " chime "
	call(t, s, "agent_presence", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Label: &padded, Tone: &spacedTone})
	var trimmed, trimmedTone string
	if err := s.db.QueryRow("SELECT label,tone FROM Agent WHERE id=?", bo["agent"].(map[string]any)["id"]).Scan(&trimmed, &trimmedTone); err != nil || trimmed != "Ada" || trimmedTone != "chime" {
		t.Fatalf("trim: %q %q %v", trimmed, trimmedTone, err)
	}
	wide := strings.Repeat("á", 40)
	call(t, s, "agent_presence", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Label: &wide})
	if err := s.db.QueryRow("SELECT label FROM Agent WHERE id=?", bo["agent"].(map[string]any)["id"]).Scan(&trimmed); err != nil || trimmed != wide {
		t.Fatalf("40 characters were not kept: %q %v", trimmed, err)
	}
	ada := "Ada"
	call(t, s, "agent_presence", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Label: &ada})
	tooWide := strings.Repeat("á", 41)
	expectError(t, s, "agent_presence", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Label: &tooWide}, "bad_request")
	badUTF8 := "bad\xffutf8"
	expectError(t, s, "agent_presence", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Label: &badUTF8}, "bad_request")
	broken := "line\nbreak"
	expectError(t, s, "agent_presence", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Label: &broken}, "bad_request")
	format := "hid\u200bden"
	expectError(t, s, "agent_presence", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Label: &format}, "bad_request")
	separator := "bad\u2028line"
	expectError(t, s, "agent_presence", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Label: &separator}, "bad_request")
	url := "https://example.invalid/tone.mp3"
	expectError(t, s, "agent_presence", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Tone: &url}, "bad_request")
	titled := "Chime"
	expectError(t, s, "agent_presence", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Tone: &titled}, "bad_request")
	expectError(t, s, "agent_presence", Request{ExecutionID: a.ExecutionID, Label: label}, "bad_request")
	expectError(t, s, "agent_presence", Request{ExecutionID: a.ExecutionID, Generation: a.Generation + 9, Label: label}, "lost")
	if _, err := s.Call(context.Background(), "ui_presence", Request{Agent: ao["agent"].(map[string]any)["id"].(string), Label: label}); err == nil || !strings.Contains(err.Error(), "console account") {
		t.Fatal(err)
	}

	// Restore a distinctive label for the leak checks. b keeps "Ada", which must also stay out.
	call(t, s, "agent_presence", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Label: label, Tone: tone})
	sent := call(t, s, "messages", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Key: "presence-mail", To: []string{agentName(bo)}, Body: "hello from a"})
	messageID := sent["message_id"].(string)
	for _, probe := range []struct {
		op string
		r  Request
	}{
		{"agents", Request{ExecutionID: b.ExecutionID, Generation: b.Generation}},
		{"agents", Request{All: true}},
		{"inbox", b},
		{"history", b},
		{"thread", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Key: messageID}},
		{"read_message_body", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Key: messageID}},
		{"claims", Request{ExecutionID: b.ExecutionID, Generation: b.Generation}},
		{"sessions", Request{Client: "codex", Host: "host", Cwd: "/repo/w1", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", SessionID: "1", Source: "hook"}},
	} {
		assertNoPresenceSecret(t, call(t, s, probe.op, probe.r))
	}
	call(t, s, "claim", claimRequest(a, "presence-hold", "presence.go", "exact"))
	_, err := s.Call(context.Background(), "claim", claimRequest(b, "presence-other", "presence.go", "exact"))
	if err == nil || strings.Contains(err.Error(), presenceSecret) || strings.Contains(err.Error(), "Ada") {
		t.Fatalf("claim refusal leaked a label: %v", err)
	}

	operator := createTestConsoleAccount(t, s, "Presence operator", "operator")
	principal := readConsolePrincipal(t, s, operator)
	overview := accountRead(t, s, principal, "ui_overview", Request{})
	var saw bool
	for _, item := range overview["agents"].([]map[string]any) {
		if item["name"] == agentName(ao) {
			saw = item["label"] == presenceSecret && item["tone"] == "bell"
		}
		if item["name"] == agentName(bo) && item["label"] != "Ada" {
			t.Fatalf("trimmed label was not kept: %v", item)
		}
	}
	if !saw {
		t.Fatalf("overview hid the label: %v", overview["agents"])
	}
	thread := accountRead(t, s, principal, "ui_thread", Request{Key: messageID})
	messages := thread["messages"].([]map[string]any)
	if messages[0]["sender_label"] != presenceSecret {
		t.Fatalf("thread did not show the current label: %v", messages[0])
	}
	recipient := messages[0]["recipients"].([]map[string]any)[0]
	if recipient["name"] != agentName(bo) || recipient["label"] != "Ada" {
		t.Fatalf("recipient label: %v", recipient)
	}
	threads := accountRead(t, s, principal, "ui_threads", Request{})
	var participants any
	for _, item := range threads["threads"].([]map[string]any) {
		if item["id"] == messageID {
			participants = item["participant_labels"]
		}
	}
	labels, _ := participants.(map[string]string)
	if labels[agentName(ao)] != presenceSecret || labels[agentName(bo)] != "Ada" {
		t.Fatalf("participant labels: %v", participants)
	}
	var held bool
	for _, item := range overview["claims"].([]map[string]any) {
		if item["holder"] == agentName(ao) && item["holder_label"] == presenceSecret {
			held = true
		}
	}
	if !held {
		t.Fatalf("claim row hid the holder's label: %v", overview["claims"])
	}
	renamed, _ := presence("Renamed", "bell")
	accountRead(t, s, principal, "ui_presence", Request{Agent: ao["agent"].(map[string]any)["id"].(string), Label: renamed, Tone: tone})
	thread = accountRead(t, s, principal, "ui_thread", Request{Key: messageID})
	if thread["messages"].([]map[string]any)[0]["sender_label"] != "Renamed" {
		t.Fatal("the message kept a copy of the old label", thread)
	}
	empty := ""
	var revision int64
	if err = s.db.QueryRow("SELECT revision FROM ConsoleRevision WHERE account_id=?", operator.ID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	accountRead(t, s, principal, "ui_presence", Request{Agent: ao["agent"].(map[string]any)["id"].(string), Label: &empty, Tone: &empty})
	var next int64
	if err = s.db.QueryRow("SELECT revision FROM ConsoleRevision WHERE account_id=?", operator.ID).Scan(&next); err != nil || next == revision {
		t.Fatalf("clearing did not refresh the console: %d %d %v", revision, next, err)
	}
	accountRead(t, s, principal, "ui_presence", Request{Agent: ao["agent"].(map[string]any)["id"].(string), Label: &empty, Tone: &empty})
	var unchanged int64
	if err = s.db.QueryRow("SELECT revision FROM ConsoleRevision WHERE account_id=?", operator.ID).Scan(&unchanged); err != nil || unchanged != next {
		t.Fatalf("repeating an empty presence refreshed the console: %d %d %v", next, unchanged, err)
	}
	thread = accountRead(t, s, principal, "ui_thread", Request{Key: messageID})
	if _, ok := thread["messages"].([]map[string]any)[0]["sender_label"]; ok {
		t.Fatal("a cleared label was still shown", thread)
	}

	call(t, s, "messages", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Key: "to-the-person", To: []string{"human"}, Body: "for the person"})
	var humanID string
	if err = s.db.QueryRow("SELECT id FROM Agent WHERE client='human' LIMIT 1").Scan(&humanID); err != nil {
		t.Fatal(err)
	}
	_, err = s.CallConsole(context.Background(), principal, "ui_presence", Request{Agent: humanID, Label: label})
	consoleError(t, err, "bad_request")
	_, err = s.CallConsole(context.Background(), principal, "ui_presence", Request{Agent: "ag_missing", Label: label})
	consoleError(t, err, "not_found")
	member := createTestConsoleAccount(t, s, "Presence member", "member")
	_, err = s.CallConsole(context.Background(), readConsolePrincipal(t, s, member), "ui_presence", Request{Agent: bo["agent"].(map[string]any)["id"].(string), Label: label})
	consoleError(t, err, "forbidden")
	if got := rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE actor_account_id=? AND target_account_id IS NULL AND action='ui_presence' AND outcome='accepted'", operator.ID); got != 3 {
		t.Fatalf("expected 3 accepted ui_presence audit rows for operator, got %d", got)
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE actor_account_id=? AND action='ui_presence'", member.ID); got != 0 {
		t.Fatalf("forbidden member ui_presence wrote %d audit rows", got)
	}

	if _, err = s.db.Exec("UPDATE Agent SET retired_ms=1 WHERE id=?", bo["agent"].(map[string]any)["id"]); err != nil {
		t.Fatal(err)
	}
	var retiredLabel string
	if err = s.db.QueryRow("SELECT label FROM Agent WHERE id=?", bo["agent"].(map[string]any)["id"]).Scan(&retiredLabel); err != nil || retiredLabel != "Ada" {
		t.Fatalf("retirement dropped the label: %q %v", retiredLabel, err)
	}
	call(t, s, "end", b)
	call(t, s, "release", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, All: true})
	call(t, s, "end", a)
	call(t, s, "forget", Request{Agent: agentName(ao)})
	var left int
	if err = s.db.QueryRow("SELECT COUNT(*) FROM Agent WHERE name=?", agentName(ao)).Scan(&left); err != nil || left != 0 {
		t.Fatalf("forget left the agent: %d %v", left, err)
	}
}

func TestPresenceMigrationUpgradesFrom35(t *testing.T) {
	s, clock, file := testStore(t)
	req, out := session(t, s, 1)
	op := createTestConsoleAccount(t, s, "Presence upgrade operator", "operator")
	if _, err := s.db.Exec(removeVisibleMailSchema + removeAgentPresenceSchema + "PRAGMA user_version=35"); err != nil {
		t.Fatal(err)
	}
	var rewoundVersion, labelCols, mailCols int
	if err := s.db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),
 (SELECT COUNT(*) FROM pragma_table_info('Agent') WHERE name IN ('label','tone')),
 (SELECT COUNT(*) FROM pragma_table_info('ConsoleRevision') WHERE name='person_mail')`).Scan(&rewoundVersion, &labelCols, &mailCols); err != nil || rewoundVersion != 35 || labelCols != 0 || mailCols != 0 {
		t.Fatalf("rewind to 35 left presence schema: version=%d labelCols=%d mailCols=%d err=%v", rewoundVersion, labelCols, mailCols, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.lock = nil
	reopened, err := Open(file, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	var version, personMail int
	var gotLabel, gotTone string
	var visibleMail int
	if err = reopened.db.QueryRow("SELECT (SELECT user_version FROM pragma_user_version),(SELECT label FROM Agent WHERE id=?),(SELECT tone FROM Agent WHERE id=?),(SELECT person_mail FROM ConsoleRevision WHERE account_id=?),(SELECT visible_mail FROM ConsoleRevision WHERE account_id=?)", out["agent"].(map[string]any)["id"], out["agent"].(map[string]any)["id"], op.ID, op.ID).Scan(&version, &gotLabel, &gotTone, &personMail, &visibleMail); err != nil || version != latestVersion || gotLabel != "" || gotTone != "" || personMail != 0 || visibleMail != 0 {
		t.Fatalf("upgraded migrations 036 and 037: version=%d label=%q tone=%q person_mail=%d visible_mail=%d err=%v", version, gotLabel, gotTone, personMail, visibleMail, err)
	}
	beforeRev := consoleRevision(t, reopened, op)
	call(t, reopened, "heartbeat", Request{ExecutionID: req.ExecutionID, Generation: req.Generation, Source: "shim"})
	label, tone := presence(presenceSecret, "bell")
	call(t, reopened, "agent_presence", Request{ExecutionID: req.ExecutionID, Generation: req.Generation, Label: label, Tone: tone})
	if consoleRevision(t, reopened, op) == beforeRev {
		t.Fatal("upgraded agent update trigger did not advance console revision")
	}
	call(t, reopened, "messages", sendTo(req, "upgraded-human", "hello", "human"))
	if err = reopened.db.QueryRow("SELECT person_mail, visible_mail FROM ConsoleRevision WHERE account_id=?", op.ID).Scan(&personMail, &visibleMail); err != nil || personMail != 1 || visibleMail != 1 {
		t.Fatalf("upgraded mail triggers did not increment once: person_mail=%d visible_mail=%d err=%v", personMail, visibleMail, err)
	}
}

func TestMergeKeepsTargetPresenceAndFillsEmpty(t *testing.T) {
	s, targetReq, targetOut, sourceReq, sourceOut := crossRepo(t)
	targetID := targetOut["agent"].(map[string]any)["id"].(string)
	sourceID := sourceOut["agent"].(map[string]any)["id"].(string)
	keep, fillTone := "Keep", ""
	fromLabel, fromTone := "FromSource", "knock"
	call(t, s, "agent_presence", Request{ExecutionID: targetReq.ExecutionID, Generation: targetReq.Generation, Label: &keep, Tone: &fillTone})
	call(t, s, "agent_presence", Request{ExecutionID: sourceReq.ExecutionID, Generation: sourceReq.Generation, Label: &fromLabel, Tone: &fromTone})
	if _, err := s.db.Exec(`UPDATE Agent SET host=(SELECT host FROM Agent WHERE id=?1), client=(SELECT client FROM Agent WHERE id=?1), worktree=(SELECT worktree FROM Agent WHERE id=?1), slot=(SELECT slot FROM Agent WHERE id=?1) WHERE id=?2`, targetID, sourceID); err != nil {
		t.Fatal(err)
	}
	from, into := sourceOut["repository_id"].(string), targetOut["repository_id"].(string)
	dry := call(t, s, "merge", mergeRequest(from, into, true))
	if dry["dry_run"] != true {
		t.Fatal(dry)
	}
	var label, tone string
	if err := s.db.QueryRow("SELECT label,tone FROM Agent WHERE id=?", targetID).Scan(&label, &tone); err != nil || label != "Keep" || tone != "" {
		t.Fatalf("dry run wrote presence: %q %q %v", label, tone, err)
	}
	call(t, s, "merge", mergeRequest(from, into, false))
	if err := s.db.QueryRow("SELECT label,tone FROM Agent WHERE id=?", targetID).Scan(&label, &tone); err != nil || label != "Keep" || tone != "knock" {
		t.Fatalf("target presence: %q %q %v", label, tone, err)
	}
	if err := s.db.QueryRow("SELECT label,tone FROM Agent WHERE id=?", sourceID).Scan(&label, &tone); err != nil || label != "FromSource" || tone != "knock" {
		t.Fatalf("source presence: %q %q %v", label, tone, err)
	}
}

func TestMemberSeesALabelOnlyInAReadableRepository(t *testing.T) {
	s, irisReq, irisOut, sampleReq, sampleOut := crossRepo(t)
	label, tone := presence(presenceSecret, "sparkle")
	sampleLabel := "HiddenSample"
	call(t, s, "agent_presence", Request{ExecutionID: irisReq.ExecutionID, Generation: irisReq.Generation, Label: label, Tone: tone})
	call(t, s, "agent_presence", Request{ExecutionID: sampleReq.ExecutionID, Generation: sampleReq.Generation, Label: &sampleLabel, Tone: tone})
	sent := call(t, s, "messages", Request{ExecutionID: sampleReq.ExecutionID, Generation: sampleReq.Generation, Key: "cross-label", To: []string{agentName(irisOut)}, Body: "from the other repository"})
	account := createTestConsoleAccount(t, s, "Scoped reader", "member")
	giveReadGrant(t, s, account, irisOut["repository_id"].(string), "ro")
	principal := readConsolePrincipal(t, s, account)
	overview := accountRead(t, s, principal, "ui_overview", Request{})
	raw, _ := json.Marshal(overview)
	if strings.Contains(string(raw), sampleLabel) || !strings.Contains(string(raw), presenceSecret) {
		t.Fatalf("member overview: %s", raw)
	}
	thread := accountRead(t, s, principal, "ui_thread", Request{Key: sent["message_id"].(string)})
	message := thread["messages"].([]map[string]any)[0]
	if _, ok := message["sender_label"]; ok || strings.Contains(message["sender"].(string), sampleLabel) {
		t.Fatalf("member saw the other repository's label: %v", message)
	}
	reply := call(t, s, "messages", Request{ExecutionID: irisReq.ExecutionID, Generation: irisReq.Generation, Key: "home-label", To: []string{agentName(sampleOut)}, Body: "from home", ReplyTo: sent["message_id"].(string)})
	home := accountRead(t, s, principal, "ui_thread", Request{Key: reply["thread_id"].(string)})
	var sawHome bool
	for _, item := range home["messages"].([]map[string]any) {
		if item["sender"] == agentName(irisOut) {
			sawHome = item["sender_label"] == presenceSecret
		}
	}
	if !sawHome {
		t.Fatalf("member missed a label in a repository they can read: %v", home["messages"])
	}
}

func TestCrossRepositoryClaimHolderLabelRespectsRepositoryVisibility(t *testing.T) {
	s, irisReq, irisOut, _, sampleOut := crossRepo(t)
	label, tone := presence(presenceSecret, "sparkle")
	call(t, s, "agent_presence", Request{ExecutionID: irisReq.ExecutionID, Generation: irisReq.Generation, Label: label, Tone: tone})

	sub := ClaimGroup{
		Worktree:   "/src/iris/vendor/sample",
		RemoteURL:  "https://github.com/team/sample.git",
		RootCommit: "sample-root",
		Prefix:     "vendor/sample",
	}
	crossClaim := claimRequest(irisReq, "cross-repo-claim", "vendor/sample/lib.go", "exact")
	crossClaim.Checkout = &sub
	call(t, s, "claim_files", crossClaim)

	irisRepo := irisOut["repository_id"].(string)
	sampleRepo := sampleOut["repository_id"].(string)

	// An operator (who may read both repositories) sees holder_label on the cross-repository claim.
	operator := createTestConsoleAccount(t, s, "Claim operator", "operator")
	opOverview := accountRead(t, s, readConsolePrincipal(t, s, operator), "ui_overview", Request{})
	var opSaw bool
	for _, item := range opOverview["claims"].([]map[string]any) {
		if item["repository_id"] == sampleRepo && item["holder"] == agentName(irisOut) {
			opSaw = item["holder_label"] == presenceSecret
		}
	}
	if !opSaw {
		t.Fatalf("operator missed holder_label on cross-repository claim: %v", opOverview["claims"])
	}

	// A member who can read both repositories also sees holder_label.
	bothReader := createTestConsoleAccount(t, s, "Both reader", "member")
	giveReadGrant(t, s, bothReader, sampleRepo, "ro")
	giveReadGrant(t, s, bothReader, irisRepo, "ro")
	bothOverview := accountRead(t, s, readConsolePrincipal(t, s, bothReader), "ui_overview", Request{})
	var bothSaw bool
	for _, item := range bothOverview["claims"].([]map[string]any) {
		if item["repository_id"] == sampleRepo && item["holder"] == agentName(irisOut) {
			bothSaw = item["holder_label"] == presenceSecret
		}
	}
	if !bothSaw {
		t.Fatalf("dual-repo member missed holder_label on cross-repository claim: %v", bothOverview["claims"])
	}

	// A member who can read only the claim's repository sees the holder's hub name
	// and never leaks the holder's label from the unreadable repository.
	sampleOnly := createTestConsoleAccount(t, s, "Sample-only reader", "member")
	giveReadGrant(t, s, sampleOnly, sampleRepo, "ro")
	scopedOverview := accountRead(t, s, readConsolePrincipal(t, s, sampleOnly), "ui_overview", Request{})
	raw, _ := json.Marshal(scopedOverview)
	if strings.Contains(string(raw), presenceSecret) {
		t.Fatalf("cross-repository claim leaked an unreadable repository's holder_label: %s", raw)
	}
	var sawUnlabeled bool
	for _, item := range scopedOverview["claims"].([]map[string]any) {
		if item["repository_id"] == sampleRepo && item["holder"] == agentName(irisOut) {
			_, hasLabel := item["holder_label"]
			sawUnlabeled = !hasLabel
		}
	}
	if !sawUnlabeled {
		t.Fatalf("sample-only member missed the cross-repository claim row: %v", scopedOverview["claims"])
	}
}

// Every tone the console offers passes the hub's validation and migration 036's CHECK
// constraint on the Agent table.
func TestEveryConsoleToneIsStored(t *testing.T) {
	s, _, _ := testStore(t)
	req, info := session(t, s, 1)
	agentID := info["agent"].(map[string]any)["id"].(string)
	for _, name := range tone.Names() {
		call(t, s, "agent_presence", Request{ExecutionID: req.ExecutionID, Generation: req.Generation, Tone: &name})
		var stored string
		if err := s.db.QueryRow("SELECT tone FROM Agent WHERE id=?", agentID).Scan(&stored); err != nil || stored != name {
			t.Fatalf("stored tone %q != %q (err=%v)", stored, name, err)
		}
	}
}
