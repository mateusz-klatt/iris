package store

import (
	"context"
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
	for _, host := range []string{"host", "idle"} {
		call(t, s, "ui_doctor_put", Request{Host: host, CheckedAt: "2026-11-08T00:00:00Z"})
	}
	lastSeen := func(filter string) map[string]any {
		seen := map[string]any{}
		for _, report := range call(t, s, "ui_doctor_get", Request{Host: filter})["hosts"].([]map[string]any) {
			if at, known := report["last_seen"]; known {
				seen[report["host"].(string)] = at
			}
		}
		return seen
	}
	if seen := lastSeen(""); len(seen) != 0 {
		t.Fatal("a host without a session was seen", seen)
	}
	first, _ := session(t, s, 1)
	second, _ := session(t, s, 2)
	clock.advance(time.Second)
	call(t, s, "heartbeat", Request{ExecutionID: first.ExecutionID, Generation: first.Generation, Source: "shim"})
	want := clock.Now().UTC().Format(time.RFC3339Nano)
	clock.advance(time.Second)
	call(t, s, "end", first)
	call(t, s, "end", second)
	for _, filter := range []string{"", "host"} {
		if seen := lastSeen(filter); len(seen) != 1 || seen["host"] != want {
			t.Fatalf("filter %q: %v, want the first session's heartbeat at %s", filter, seen, want)
		}
	}
}

func testStoreOnly(t *testing.T) *Store {
	t.Helper()
	s, _, _ := testStore(t)
	return s
}

// A stored report that is not JSON is an error, not an empty host.
func TestACorruptHostReportIsAnError(t *testing.T) {
	s, _, _ := testStore(t)
	if _, err := s.db.Exec("INSERT INTO HostReport VALUES('mac','{')"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(context.Background(), "ui_doctor_get", Request{}); err == nil {
		t.Fatal("a corrupt report was read as a host")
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
