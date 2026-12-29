//go:build compat

package store

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/compattest"
)

// TestCompatAnOlderHubWritesAndPrunes verifies ADR 048 Test 7. A v1.0.0 hub opens the current
// schema, delivers mail, prunes events and sweeps. The new hub then repairs the per-agent cursors
// without losing pending mail. The older writer also maintains MessageScope through its triggers.
func TestCompatAnOlderHubWritesAndPrunes(t *testing.T) {
	bin := compattest.BuildPackageDriver(t, compattest.RepoRoot(t), compattest.HistoricalRefs["v1.0.0"], "internal/store", "compat_event_numbers_driver_test.go")
	s, clock, file := testStore(t)

	reg := func(id, cwd string) eventNumbersSession {
		t.Helper()
		out := call(t, s, "sessions", Request{
			Client: "claude", Host: "host", SessionID: id, Cwd: cwd, Worktree: cwd,
		})
		return eventNumbersSession{
			Client: "claude", Host: "host", SessionID: id, Cwd: cwd, Worktree: cwd,
			ExecutionID: out["execution_id"].(string),
			Generation:  out["generation"].(int64),
			Name:        agentName(out),
		}
	}
	a := reg("ev-a", "/repo/ev-a")
	b := reg("ev-b", "/repo/ev-b")
	c := reg("ev-c", "/repo/ev-c")
	bAgent := agentOf(t, s, Request{ExecutionID: b.ExecutionID})

	call(t, s, "messages", Request{
		ExecutionID: a.ExecutionID, Generation: a.Generation,
		Key: "m1-new", To: []string{b.Name}, Body: "before rollback",
	})
	var m1GlobalSeq int64
	if err := s.db.QueryRow("SELECT MAX(seq) FROM Event WHERE kind='inbox_changed' AND agent_id=?", bAgent).Scan(&m1GlobalSeq); err != nil {
		t.Fatal(err)
	}
	bBefore := call(t, s, "events", Request{
		ExecutionID: b.ExecutionID, Generation: b.Generation,
		ConsumerID: "iris-watch", After: 0,
	})
	bCursorBefore := bBefore["high_water"].(int64)
	call(t, s, "messages", Request{
		ExecutionID: a.ExecutionID, Generation: a.Generation,
		Key: "m2-new", To: []string{c.Name}, Body: "unrelated before rollback",
	})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	h := eventNumbersHandover{
		Database: file, WallMS: clock.Now().UnixMilli(),
		A: a, B: b, C: c, PruneThrough: m1GlobalSeq,
	}
	handover := filepath.Join(t.TempDir(), "handover.json")
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(handover, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestCompatEventNumbersDriver$", "-test.v")
	cmd.Env = append(compattest.ScrubEnv(os.Environ()), "IRIS_COMPAT_EVENT_NUMBERS_HANDOVER="+handover)
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestCompatEventNumbersDriver") {
		t.Fatalf("v1.0.0 driver failed: %v\n%s", err, out)
	}
	if raw, err = os.ReadFile(handover); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	if h.M3GlobalSeq <= m1GlobalSeq || h.V100HighWater < h.M3GlobalSeq {
		t.Fatalf("unexpected v1.0.0 handover sequence state: %+v", h)
	}

	clock.wall = time.UnixMilli(h.WallMS)
	reopened, err := Open(file, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	var message, originRepo, recipientRepo string
	if err := reopened.db.QueryRow("SELECT m.id,m.repository_id,a.repository_id FROM Event ev"+
		" JOIN Delivery d ON d.id=ev.object_id JOIN Message m ON m.id=d.message_id"+
		" JOIN Agent a ON a.id=d.recipient_agent_id WHERE ev.seq=?", h.M3GlobalSeq).
		Scan(&message, &originRepo, &recipientRepo); err != nil {
		t.Fatal(err)
	}
	assertMessageScope(t, reopened.db, message, slices.Compact([]string{originRepo, recipientRepo})...)

	var metaEpoch, featEpoch, remainingNull, m3AgentSeq, m3AttentionSeq, bHigh, bPruned int64
	if err := reopened.db.QueryRow(`SELECT
 (SELECT boot_epoch FROM Meta WHERE id=1),
 (SELECT boot_epoch FROM FeatureEpoch WHERE feature='event_numbers'),
 (SELECT COUNT(*) FROM Event WHERE agent_id IS NOT NULL AND agent_seq IS NULL),
 (SELECT agent_seq FROM Event WHERE seq=?),
 (SELECT attention_seq FROM Delivery WHERE id=(SELECT object_id FROM Event WHERE seq=?)),
 event_seq, pruned_through FROM Agent WHERE id=?`, h.M3GlobalSeq, h.M3GlobalSeq, bAgent).Scan(
		&metaEpoch, &featEpoch, &remainingNull, &m3AgentSeq, &m3AttentionSeq, &bHigh, &bPruned,
	); err != nil {
		t.Fatal(err)
	}
	wantPruned := h.GlobalHigh
	if h.GlobalMin > 0 {
		wantPruned = h.GlobalMin - 1
	}
	if metaEpoch != featEpoch || remainingNull != 0 || m3AgentSeq != h.M3GlobalSeq || m3AttentionSeq != h.M3GlobalSeq || bHigh < h.GlobalHigh || bHigh < h.V100HighWater || bPruned < wantPruned {
		t.Fatalf("repair after v1.0.0 mismatch: meta=%d feat=%d null=%d m3Seq=%d m3Att=%d(want %d) bHigh=%d(global=%d v100=%d) bPruned=%d(want>=%d)",
			metaEpoch, featEpoch, remainingNull, m3AgentSeq, m3AttentionSeq, h.M3GlobalSeq, bHigh, h.GlobalHigh, h.V100HighWater, bPruned, wantPruned)
	}

	for _, sess := range []eventNumbersSession{a, b, c} {
		call(t, reopened, "sessions", Request{
			Client: sess.Client, Host: sess.Host, SessionID: sess.SessionID,
			Cwd: sess.Cwd, Worktree: sess.Worktree, Generation: sess.Generation,
		})
	}
	// b's pre-rollback cursor is below the pruned prefix, so it gets a reset carrying both pending
	// messages (m1 and m3) and m3's repaired attention cursor, never going backwards from v1.0.0.
	bAfter := call(t, reopened, "events", Request{
		ExecutionID: b.ExecutionID, Generation: b.Generation,
		Stream: h.V100Stream, After: bCursorBefore, Attention: true,
	})
	if bAfter["reset"] != true || bAfter["pending"] != 2 || bAfter["high_water"].(int64) < h.V100HighWater {
		t.Fatalf("b after return did not reset with pending mail: %v", bAfter)
	}
	att := bAfter["attention"].(map[string]any)
	ident := att["identity"].(map[string]any)
	if ident["cursor"] != h.M3GlobalSeq || ident["stream"] != bAfter["stream"] {
		t.Fatalf("b attention identity after return=%v, want cursor %d stream %v", ident, h.M3GlobalSeq, bAfter["stream"])
	}

	// Unrelated mail to c after return must not move b's high_water, and b's next message steps by 1.
	highBeforeC := bAfter["high_water"].(int64)
	call(t, reopened, "messages", Request{
		ExecutionID: a.ExecutionID, Generation: a.Generation,
		Key: "m5-post-return", To: []string{c.Name}, Body: "unrelated after return",
	})
	if got := call(t, reopened, "events", Request{ExecutionID: b.ExecutionID, Generation: b.Generation})["high_water"].(int64); got != highBeforeC {
		t.Fatalf("unrelated mail to c moved b high_water after return: %d -> %d", highBeforeC, got)
	}
	call(t, reopened, "messages", Request{
		ExecutionID: a.ExecutionID, Generation: a.Generation,
		Key: "m6-post-return", To: []string{b.Name}, Body: "after return to b",
	})
	bNext := call(t, reopened, "events", Request{
		ExecutionID: b.ExecutionID, Generation: b.Generation,
		After: highBeforeC, Attention: true,
	})
	if bNext["high_water"].(int64) != highBeforeC+1 {
		t.Fatalf("b high_water did not step by 1 after return: %d -> %v", highBeforeC, bNext["high_water"])
	}
}
