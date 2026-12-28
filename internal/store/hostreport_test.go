package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// ADR 007: each host keeps its own report. A report replaces only its host's, and one from a
// doctor that names no host goes to "unknown", where it can never replace a real host's.
func TestDoctorReportsAreKeptPerHost(t *testing.T) {
	s, _, _ := testStore(t)
	put := func(host, status string) {
		call(t, s, "ui_doctor_put", Request{Host: host, CheckedAt: "2026-11-08T00:00:00Z", Clients: []map[string]any{{"client": "claude", "status": status}}})
	}
	put("mac", "ok")
	put("pc", "silent")
	put("", "needs_human") // an older doctor
	put("mac", "slow")     // the Mac again: only its own report changes
	hosts := call(t, s, "ui_doctor_get", Request{})["hosts"].([]map[string]any)
	want := map[string]string{"mac": "slow", "pc": "silent", "unknown": "needs_human"}
	if len(hosts) != len(want) {
		t.Fatal(hosts)
	}
	for _, h := range hosts {
		status := h["clients"].([]any)[0].(map[string]any)["status"]
		if status != want[h["host"].(string)] {
			t.Fatalf("%v: %v", h["host"], status)
		}
	}
	if len(call(t, testStoreOnly(t), "ui_doctor_get", Request{})["hosts"].([]map[string]any)) != 0 {
		t.Fatal("a hub with no report shows one")
	}
}

// Windows and WSL on one computer can share its name (#987). Each keeps its own report, and the hub's
// row starts with the newest, which is all that a hub before this reads.
func TestAHostHasAReportForEachOfItsSystems(t *testing.T) {
	s, _, _ := testStore(t)
	put := func(host, platform, status string) {
		t.Helper()
		call(t, s, "ui_doctor_put", Request{Host: host, Platform: platform, CheckedAt: "2026-12-28T00:00:00Z", Clients: []map[string]any{{"client": "claude", "status": status}}})
	}
	want := func(reports ...string) {
		t.Helper()
		got := []string{}
		for _, h := range call(t, s, "ui_doctor_get", Request{Host: "pc"})["hosts"].([]map[string]any) {
			if h["host"] != "pc" || h["others"] != nil {
				t.Fatal(h)
			}
			got = append(got, fmt.Sprint(h["platform"], " ", h["clients"].([]any)[0].(map[string]any)["status"]))
		}
		if !slices.Equal(got, reports) {
			t.Fatalf("%v, want %v", got, reports)
		}
	}
	put("pc", "", "ok") // a doctor that names no system
	put("mac", "darwin", "ok")
	put("pc", "windows", "silent") // it may have been this one
	want("windows silent")
	put("pc", "linux", "ok")
	want("linux ok", "windows silent")
	put("pc", "windows", "slow")
	want("linux ok", "windows slow")
	put("pc", "", "needs_human") // the older doctor again: it may be either, so both stay
	want("<nil> needs_human", "linux ok", "windows slow")
	put("pc", "plan9", "ok") // Iris isn't released for it, so it has no place of its own
	want("<nil> ok", "linux ok", "windows slow")
	put("pc", "linux", "silent")
	want("linux silent", "windows slow")

	var raw string
	if err := s.db.QueryRow("SELECT report FROM HostReport WHERE host='pc'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var row struct {
		Platform string `json:"platform"`
		Clients  []struct {
			Status string `json:"status"`
		} `json:"clients"`
	}
	if err := json.Unmarshal([]byte(raw), &row); err != nil || row.Platform != "linux" || row.Clients[0].Status != "silent" {
		t.Fatalf("an older hub reads %+v, %v", row, err)
	}
}

// A report without clients has an empty list, because the console reads it as one. An older hub stored
// null, and its row can still be there, also as another system's report.
func TestAReportWithoutClientsHasAnEmptyList(t *testing.T) {
	s, _, _ := testStore(t)
	if _, err := s.db.Exec(`INSERT INTO HostReport VALUES('pc','{"platform":"linux","checked_at":"","clients":null}')`); err != nil {
		t.Fatal(err)
	}
	call(t, s, "ui_doctor_put", Request{Host: "pc", Platform: "windows"})
	hosts := call(t, s, "ui_doctor_get", Request{})["hosts"].([]map[string]any)
	if len(hosts) != 2 {
		t.Fatalf("%v", hosts)
	}
	for _, h := range hosts {
		if clients, ok := h["clients"].([]any); !ok || len(clients) != 0 {
			t.Errorf("%v: clients %#v", h["platform"], h["clients"])
		}
	}
	var raw string
	if err := s.db.QueryRow("SELECT report FROM HostReport WHERE host='pc'").Scan(&raw); err != nil || strings.Contains(raw, "null") {
		t.Fatalf("stored %s, %v", raw, err)
	}
}

func TestDoctorReportsPersistOptionalMarkerHealth(t *testing.T) {
	s, _, _ := testStore(t)
	damaged, incomplete := 2, true
	call(t, s, "ui_doctor_put", Request{
		Host: "current", CheckedAt: "2026-11-24T00:00:00Z",
		CurrentDamagedEndMarkers: &damaged, EndMarkerScanIncomplete: &incomplete,
	})
	zero, complete := 0, false
	call(t, s, "ui_doctor_put", Request{
		Host: "zero", CheckedAt: "2026-11-24T00:00:00Z",
		CurrentDamagedEndMarkers: &zero, EndMarkerScanIncomplete: &complete,
	})
	call(t, s, "ui_doctor_put", Request{Host: "legacy", CheckedAt: "2026-11-24T00:00:00Z"})

	hosts := call(t, s, "ui_doctor_get", Request{})["hosts"].([]map[string]any)
	byHost := make(map[string]map[string]any, len(hosts))
	for _, report := range hosts {
		byHost[report["host"].(string)] = report
	}
	if got := byHost["current"]["current_damaged_end_markers"]; got != float64(damaged) {
		t.Fatalf("current damaged count = %v, want %d", got, damaged)
	}
	if got := byHost["current"]["end_marker_scan_incomplete"]; got != incomplete {
		t.Fatalf("current incomplete state = %v, want %v", got, incomplete)
	}
	if got, ok := byHost["zero"]["current_damaged_end_markers"]; !ok || got != float64(0) {
		t.Fatalf("explicit zero count = %v, present %v", got, ok)
	}
	if got, ok := byHost["zero"]["end_marker_scan_incomplete"]; !ok || got != false {
		t.Fatalf("explicit false incomplete state = %v, present %v", got, ok)
	}
	for _, field := range []string{"current_damaged_end_markers", "end_marker_scan_incomplete"} {
		if value, ok := byHost["legacy"][field]; ok {
			t.Fatalf("legacy report gained %s = %v", field, value)
		}
	}
}

// A report is as old as its doctor run, so the hub says apart from it when it last heard from the
// host: from any of its sessions, also after they ended, and never from another host's.
func TestADoctorReportSaysWhenItsHostWasLastSeen(t *testing.T) {
	s, clock, _ := testStore(t)
	report := func(host string) {
		call(t, s, "ui_doctor_put", Request{Host: host, CheckedAt: "2026-11-08T00:00:00Z"})
	}
	now := func() string { return clock.Now().UTC().Format(time.RFC3339Nano) }
	check := func(filter string, hosts, unreported map[string]any) {
		t.Helper()
		out := call(t, s, "ui_doctor_get", Request{Host: filter})
		for list, want := range map[string]map[string]any{"hosts": hosts, "unreported": unreported} {
			got := map[string]any{}
			for _, entry := range out[list].([]map[string]any) {
				got[entry["host"].(string)] = entry["last_seen"]
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("filter %q, %s: %v, want %v", filter, list, got, want)
			}
		}
	}
	none, idle := map[string]any{}, map[string]any{"idle": nil}
	report("idle")
	first, registered := session(t, s, 1)
	second, _ := session(t, s, 2)
	// A person who sends has an Execution too, but it is on no computer.
	olga := createTestConsoleAccount(t, s, "Olga", "operator")
	mustNamedSend(t, s, olga, Request{RepositoryID: registered["repository_id"].(string), Key: "k", To: []string{agentName(registered)}, Body: "Hello."})
	check("", idle, map[string]any{"host": now()})

	report("host")
	clock.advance(time.Second)
	call(t, s, "heartbeat", Request{ExecutionID: first.ExecutionID, Generation: first.Generation, Source: "shim"})
	check("host", map[string]any{"host": now()}, none)
	// A hook that touches files has a time of its own.
	clock.advance(time.Second)
	call(t, s, "touch", touchRequest(first, "edit", "a.go"))
	touched := now()
	clock.advance(time.Second)
	call(t, s, "end", first)
	call(t, s, "end", second)
	check("", map[string]any{"host": touched, "idle": nil}, none)
	check("idle", idle, none)
	check("elsewhere", none, none)
}

func testStoreOnly(t *testing.T) *Store {
	t.Helper()
	s, _, _ := testStore(t)
	return s
}

// A stored report that is not JSON is an error, not an empty host.
func TestACorruptHostReportIsAnError(t *testing.T) {
	s, _, _ := testStore(t)
	for _, corrupt := range []string{`{`, `null`, `{"platform":"linux","clients":[],"others":[null]}`} {
		if _, err := s.db.Exec("INSERT OR REPLACE INTO HostReport VALUES('mac',?)", corrupt); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(context.Background(), "ui_doctor_get", Request{}); err == nil {
			t.Fatalf("%s was read as a host", corrupt)
		}
		// The next doctor replaces it.
		call(t, s, "ui_doctor_put", Request{Host: "mac", Platform: "darwin", CheckedAt: "2026-12-28T00:00:00Z"})
		hosts := call(t, s, "ui_doctor_get", Request{})["hosts"].([]map[string]any)
		if len(hosts) != 1 || hosts[0]["platform"] != "darwin" {
			t.Fatalf("after %s: %v", corrupt, hosts)
		}
	}
}

// The single report kept before ADR 007 came from a doctor that named no host, so the
// migration keeps it under "unknown".
func TestTheOldReportMovesToUnknown(t *testing.T) {
	s, _, file := historicalStore(t, 23)
	for _, q := range []string{dropHistoricalWorktreeColumns, removeLeaseRenewedTickSchema, removeAttentionIdentitySchema, removeConsoleSchema, "DROP TABLE HostReport", "DROP TABLE WorktreeAlias", "DROP INDEX DeliveryReceiptDue", "ALTER TABLE Delivery DROP COLUMN receipt_due_ms", "CREATE TABLE DoctorReport(id INTEGER PRIMARY KEY CHECK(id=1),report TEXT NOT NULL)", `INSERT INTO DoctorReport VALUES(1,'{"checked_at":"x","clients":[]}')`, "PRAGMA user_version=13"} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()
	s.lock = nil
	n, err := Open(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	hosts := call(t, n, "ui_doctor_get", Request{})["hosts"].([]map[string]any)
	if len(hosts) != 1 || hosts[0]["host"] != "unknown" || hosts[0]["checked_at"] != "x" {
		t.Fatal(hosts)
	}
}
