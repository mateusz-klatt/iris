//go:build compat

package store

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

type eventNumbersSession struct {
	Client      string `json:"client"`
	Host        string `json:"host"`
	SessionID   string `json:"session_id"`
	Cwd         string `json:"cwd"`
	Worktree    string `json:"worktree"`
	ExecutionID string `json:"execution_id"`
	Generation  int64  `json:"generation"`
	Name        string `json:"name"`
}

// eventNumbersHandover carries the database path and session identities between this hub
// (schema 51) and v1.0.0 during TestCompatAnOlderHubWritesAndPrunesOnSchema51.
type eventNumbersHandover struct {
	Database      string              `json:"database"`
	WallMS        int64               `json:"wall_ms"`
	A             eventNumbersSession `json:"a"`
	B             eventNumbersSession `json:"b"`
	C             eventNumbersSession `json:"c"`
	PruneThrough  int64               `json:"prune_through"`
	V100HighWater int64               `json:"v100_high_water"`
	V100Stream    string              `json:"v100_stream"`
	M3GlobalSeq   int64               `json:"m3_global_seq"`
	GlobalHigh    int64               `json:"global_high"`
	GlobalMin     int64               `json:"global_min"`
}

// TestCompatEventNumbersDriver runs inside v1.0.0's internal/store package against a schema-51
// database, writing NULL agent_seq events, pruning old rows and sweeping, so the caller can
// verify startup repair on return (ADR 048 Test 7).
func TestCompatEventNumbersDriver(t *testing.T) {
	file := os.Getenv("IRIS_COMPAT_EVENT_NUMBERS_HANDOVER")
	if file == "" {
		t.Skip("invoked by TestCompatAnOlderHubWritesAndPrunesOnSchema51")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var h eventNumbersHandover
	if err = json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{wall: time.UnixMilli(h.WallMS)}
	s, err := Open(h.Database, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	reattach := func(sess eventNumbersSession) {
		t.Helper()
		if _, err := s.Call(t.Context(), "sessions", Request{
			Client: sess.Client, Host: sess.Host, SessionID: sess.SessionID,
			Cwd: sess.Cwd, Worktree: sess.Worktree, Generation: sess.Generation,
		}); err != nil {
			t.Fatalf("v1.0.0 reattach %s: %v", sess.SessionID, err)
		}
	}
	reattach(h.A)
	reattach(h.B)
	reattach(h.C)

	clock.advance(time.Second)
	if _, err := s.Call(t.Context(), "messages", Request{
		ExecutionID: h.A.ExecutionID, Generation: h.A.Generation,
		Key: "m3-v100", To: []string{h.B.Name}, Body: "from v1.0.0 to b",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT MAX(seq) FROM Event WHERE kind='inbox_changed' AND agent_seq IS NULL").Scan(&h.M3GlobalSeq); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(t.Context(), "messages", Request{
		ExecutionID: h.A.ExecutionID, Generation: h.A.Generation,
		Key: "m4-v100", To: []string{h.C.Name}, Body: "from v1.0.0 to c",
	}); err != nil {
		t.Fatal(err)
	}
	ev, err := s.Call(t.Context(), "events", Request{
		ExecutionID: h.B.ExecutionID, Generation: h.B.Generation,
		ConsumerID: "iris-watch", After: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.V100HighWater = ev["high_water"].(int64)
	h.V100Stream = ev["stream"].(string)

	if err := s.PruneEvents(t.Context(), h.PruneThrough); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name='Event'),0),COALESCE(MIN(seq),0) FROM Event").Scan(&h.GlobalHigh, &h.GlobalMin); err != nil {
		t.Fatal(err)
	}
	h.WallMS = clock.wall.UnixMilli()
	if raw, err = json.Marshal(h); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
