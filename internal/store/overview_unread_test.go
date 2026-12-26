package store

import (
	"strings"
	"testing"
)

// The overview gives each agent its own unread count and reads only unacked deliveries once for
// all of them via migration 050's partial index delivery_unacked_recipient (#778).
func TestOverviewCountsUnreadMailWithOneReadOfDeliveries(t *testing.T) {
	s, clock, _ := testStore(t)
	a, joinedA := session(t, s, 1)
	b, joinedB := session(t, s, 2)
	_, joinedC := session(t, s, 3)
	name := func(joined map[string]any) string { return joined["agent"].(map[string]any)["name"].(string) }
	for _, m := range []Request{mailTo(a, "one", name(joinedB)), mailTo(a, "two", name(joinedB)), mailTo(a, "three", name(joinedB)), mailTo(a, "four", name(joinedC))} {
		call(t, s, "messages", m)
	}
	first := call(t, s, "inbox", b)["deliveries"].([]map[string]any)[0]
	call(t, s, "ack", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Attempt: number(first["attempt"]), Key: first["id"].(string)})
	want := map[string]int{name(joinedA): 0, name(joinedB): 2, name(joinedC): 1}
	agents := call(t, s, "ui_overview", Request{})["agents"].([]map[string]any)
	if len(agents) != len(want) {
		t.Fatalf("agents %v", agents)
	}
	for _, agent := range agents {
		if got := agent["unread"]; got != want[agent["name"].(string)] {
			t.Errorf("%s has %v unread, want %d", agent["name"], got, want[agent["name"].(string)])
		}
	}

	for _, tc := range []struct {
		name  string
		query string
		args  []any
	}{
		{"full overview", overviewAgentsSQL + "1=1 ORDER BY a.name", nil},
		{"compact overview", overviewCompactAgentsSQL + "1=1 ORDER BY a.name", nil},
	} {
		plan := consoleExplainLines(t, s.db, tc.query, tc.args)
		reads := 0
		for _, line := range plan {
			if strings.Contains(line, "Ack") {
				t.Errorf("%s still probes Ack:\n%s", tc.name, strings.Join(plan, "\n"))
			}
			if strings.Contains(line, "delivery_unacked_recipient") {
				reads++
				if !strings.Contains(line, "COVERING INDEX delivery_unacked_recipient") {
					t.Errorf("%s did not cover unread count from delivery_unacked_recipient: %s", tc.name, line)
				}
			}
		}
		if reads != 1 {
			t.Errorf("%s read delivery_unacked_recipient %d times:\n%s", tc.name, reads, strings.Join(plan, "\n"))
		}
	}

	humanPlan := consoleExplainLines(t, s.db, overviewHumanUnreadSQL+"1=1", nil)
	if !planHas(humanPlan, "SCAN d USING COVERING INDEX delivery_unacked_recipient") || strings.Contains(strings.Join(humanPlan, "\n"), "Ack") {
		t.Errorf("overviewHumanUnreadSQL did not use delivery_unacked_recipient without Ack:\n%s", strings.Join(humanPlan, "\n"))
	}
	fleetPlan := queryPlan(t, s, connectorFleetAgentsSQL("1=1"), clock.Now().UnixMilli(), s.epoch, clock.Tick(), connectorFleetLimit+1)
	if !planHas(fleetPlan, "SEARCH d USING COVERING INDEX delivery_unacked_recipient (recipient_agent_id=?)") || strings.Contains(strings.Join(fleetPlan, "\n"), "Ack") {
		t.Errorf("connectorFleetAgentsSQL did not use delivery_unacked_recipient without Ack:\n%s", strings.Join(fleetPlan, "\n"))
	}
}

func TestMigration050BackfillsAndSyncsDeliveryAckedTriggers(t *testing.T) {
	s, clock, file := testStore(t)
	a, _ := session(t, s, 1)
	b, joinedB := session(t, s, 2)
	bName := joinedB["agent"].(map[string]any)["name"].(string)
	for _, subj := range []string{"one", "two"} {
		call(t, s, "messages", mailTo(a, subj, bName))
	}
	deliveries := call(t, s, "inbox", b)["deliveries"].([]map[string]any)
	ackedID := deliveries[0]["id"].(string)
	openID := deliveries[1]["id"].(string)
	call(t, s, "ack", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Attempt: number(deliveries[0]["attempt"]), Key: ackedID})

	// Simulate reopening from schema 49 with existing Ack and unacked rows.
	execAll(t, s, removeEventNumbersSchema, removeDeliveryAckedSchema, "PRAGMA user_version=49")
	s = restart(t, s, file, clock)

	var version, ackedVal, openVal int
	if err := s.db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),
 (SELECT acked FROM Delivery WHERE id=?),
 (SELECT acked FROM Delivery WHERE id=?)`, ackedID, openID).Scan(&version, &ackedVal, &openVal); err != nil {
		t.Fatal(err)
	}
	if version != latestVersion || ackedVal != 1 || openVal != 0 {
		t.Fatalf("after migration 050: version=%d acked=%d open=%d, want %d/1/0", version, ackedVal, openVal, latestVersion)
	}

	// CHECK constraint rejects values outside {0, 1}.
	if _, err := s.db.Exec(`UPDATE Delivery SET acked=2 WHERE id=?`, openID); err == nil {
		t.Fatal("CHECK(acked IN (0,1)) accepted acked=2")
	}

	// DELETE FROM Ack (as sessions.go does when reopening a settled duplicate copy) resets acked=0.
	if _, err := s.db.Exec(`DELETE FROM Ack WHERE delivery_id=?`, ackedID); err != nil {
		t.Fatal(err)
	}
	var reopened int
	if err := s.db.QueryRow(`SELECT acked FROM Delivery WHERE id=?`, ackedID).Scan(&reopened); err != nil || reopened != 0 {
		t.Fatalf("after DELETE FROM Ack: acked=%d err=%v, want 0", reopened, err)
	}
	agents := call(t, s, "ui_overview", Request{})["agents"].([]map[string]any)
	for _, agent := range agents {
		if agent["name"] == bName && agent["unread"] != 2 {
			t.Fatalf("after DELETE FROM Ack: unread=%v, want 2", agent["unread"])
		}
	}

	// INSERT INTO Ack sets acked=1 again.
	if _, err := s.db.Exec(`INSERT INTO Ack(delivery_id,execution_id,attempt,acked_ms) VALUES(?,?,1,?)`, ackedID, b.ExecutionID, clock.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT acked FROM Delivery WHERE id=?`, ackedID).Scan(&reopened); err != nil || reopened != 1 {
		t.Fatalf("after INSERT INTO Ack: acked=%d err=%v, want 1", reopened, err)
	}
}
