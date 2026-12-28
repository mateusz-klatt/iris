//go:build compat

package store

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

type resourcesSession struct {
	ExecutionID string `json:"execution_id"`
	Generation  int64  `json:"generation"`
}

// resourcesHandover is what this hub and v1.8.2 tell each other about the database that they use in
// turn.
type resourcesHandover struct {
	Database     string           `json:"database"`
	WallMS       int64            `json:"wall_ms"`
	RepositoryID string           `json:"repository_id"`
	Record       string           `json:"record"`
	Holder       resourcesSession `json:"holder"`
	Waiter       resourcesSession `json:"waiter"`
}

// TestCompatResourcesDriver is the older hub. It is built into the tests of v1.8.2, so it may use only
// what that version has.
func TestCompatResourcesDriver(t *testing.T) {
	file := os.Getenv("IRIS_COMPAT_RESOURCES_HANDOVER")
	if file == "" {
		t.Skip("invoked by TestCompatAnOlderHubKeepsTheResources")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var h resourcesHandover
	if err = json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{wall: time.UnixMilli(h.WallMS)}
	s, err := Open(h.Database, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, r := range []resourcesSession{h.Holder, h.Waiter} {
		call(t, s, "heartbeat", Request{ExecutionID: r.ExecutionID, Generation: r.Generation, Source: "shim"})
	}

	// Its hourly sweep leaves the reservation and the wait alone. The project's list has no such claim,
	// and the holder gives it back like any other.
	if _, err := s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if list := call(t, s, "claims", Request{RepositoryID: h.RepositoryID})["claims"].([]map[string]any); len(list) != 0 {
		t.Fatalf("the project's claims: %v", list)
	}
	call(t, s, "release", Request{ExecutionID: h.Holder.ExecutionID, Generation: h.Holder.Generation, All: true})
	if n := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='claim_available' AND execution_id=?", h.Waiter.ExecutionID); n != 1 {
		t.Fatalf("the session that waits was woken %d times", n)
	}

	// To an operator the record is a context outside git, and to a member nothing at all.
	member := newSessionAccount(t, s, "member", "member")
	operator := newSessionAccount(t, s, "operator", "operator")
	grantNamed(t, s, member, h.RepositoryID, "rw")
	shown := func(account ConsoleAccount) map[string]any {
		t.Helper()
		for _, repository := range consoleCall(t, s, consoleTestPrincipal(t, s, account), "ui_overview", Request{})["repositories"].([]map[string]any) {
			if repository["id"] == h.Record {
				return repository
			}
		}
		return nil
	}
	if record := shown(operator); record["kind"] != "outside" || record["host"] != "shared resources" {
		t.Fatalf("an operator sees the record as %v", record)
	}
	if record := shown(member); record != nil {
		t.Fatalf("a member sees the record: %v", record)
	}

	// Its sweep keeps the names, however long nobody uses them.
	for range 4 {
		clock.advance(31 * 24 * time.Hour)
		if _, err := s.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	h.WallMS = clock.Now().UnixMilli()
	if raw, err = json.Marshal(h); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
