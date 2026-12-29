//go:build compat

package store

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/compattest"
)

func TestCompatMessageScopeAcrossV194Rollback(t *testing.T) {
	bin := compattest.BuildPackageDriver(t, compattest.RepoRoot(t), compattest.HistoricalRefs["v1.9.4"], "internal/store", "compat_message_scope_driver_test.go")
	dir := t.TempDir()
	file := filepath.Join(dir, "handover.json")
	clock := &fakeClock{wall: time.Unix(1_800_000_000, 0)}
	h := messageScopeCompatHandover{
		Database: filepath.Join(dir, "hub.db"), WallMS: clock.Now().UnixMilli(), CurrentSchema: repositorySearchVersion,
	}
	runOlder := func(stage string) {
		t.Helper()
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "-test.run=^TestCompatMessageScopeDriver$", "-test.v")
		cmd.Env = append(compattest.ScrubEnv(os.Environ()), messageScopeCompatHandoverEnv+"="+file)
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestCompatMessageScopeDriver") {
			t.Fatalf("v1.9.4 %s: %v\n%s", stage, err, out)
		}
		raw, err = os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &h); err != nil {
			t.Fatal(err)
		}
	}
	openCurrent := func() *Store {
		t.Helper()
		s, err := Open(h.Database, clock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if s.lock != nil {
				_ = s.Close()
			}
		})
		assertMessageScopeCompatSchema(t, s, repositorySearchVersion)
		return s
	}

	runOlder("seed")
	s := openCurrent()
	assertMessageScopeCompatContents(t, s, h.Before)
	sender, _ := messageScopeCompatPeer(t, s, "origin", "sender", 1)
	recipient, info := messageScopeCompatPeer(t, s, "recipient", "reader", 1)
	ackOnly(t, s, recipient)
	h.CurrentAcknowledged = call(t, s, "messages", sendTo(sender, "pre-rollback-ack", "acknowledged before downgrade", agentName(info)))["message_id"].(string)
	ackOnly(t, s, recipient)
	h.CurrentPending = call(t, s, "messages", sendTo(sender, "pre-rollback-pending", "queued before downgrade", agentName(info)))["message_id"].(string)
	call(t, s, "claim", claimRequest(sender, "pre-rollback-claim", "before-rollback.txt", "exact"))
	assertMessageScopeCompatContents(t, s, h.Before, h.CurrentAcknowledged, h.CurrentPending)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	runOlder("rollback")
	s = openCurrent()
	assertMessageScopeCompatContents(t, s, h.Before, h.CurrentAcknowledged, h.CurrentPending, h.Acknowledged, h.Pending)

	if n := rowCount(t, s, `SELECT COUNT(*) FROM Ack a JOIN Delivery d ON d.id=a.delivery_id
 WHERE d.message_id IN (?,?,?,?)`, h.Before, h.CurrentAcknowledged, h.CurrentPending, h.Acknowledged); n != 4 {
		t.Fatalf("retained acknowledgments = %d, want 4", n)
	}
	sender, _ = messageScopeCompatPeer(t, s, "origin", "sender", 1)
	if n := rowCount(t, s, `SELECT COUNT(*) FROM Claim WHERE execution_id=? AND revoked_ms IS NULL
 AND path IN ('before-rollback.txt','work.txt')`, sender.ExecutionID); n != 2 {
		t.Fatalf("recovered live claims = %d, want 2", n)
	}
	if n := rowCount(t, s, "SELECT COUNT(*) FROM Message WHERE id=?", h.Forgotten); n != 0 {
		t.Fatalf("discarded message still has %d rows", n)
	}
	recipient, _ = messageScopeCompatPeer(t, s, "recipient", "reader", 1)
	inbox := call(t, s, "inbox", recipient)["deliveries"].([]map[string]any)
	if len(inbox) != 1 || inbox[0]["message_id"] != h.Pending || inbox[0]["body"] != "queued on v1.9.4" {
		t.Fatalf("pending inbox on return = %v, want the queued v1.9.4 message", inbox)
	}
}

func assertMessageScopeCompatContents(t *testing.T, s *Store, messages ...string) {
	t.Helper()
	const differences = `WITH expected(message_id,repository_id,thread_id,created_ms,arrival_seq) AS (
 SELECT m.id,m.repository_id,m.thread_id,m.created_ms,a.seq
 FROM Message m LEFT JOIN MessageArrival a ON a.message_id=m.id WHERE m.repository_id IS NOT NULL
 UNION
 SELECT m.id,recipient.repository_id,m.thread_id,m.created_ms,a.seq
 FROM Delivery d JOIN Agent recipient ON recipient.id=d.recipient_agent_id JOIN Message m ON m.id=d.message_id
 LEFT JOIN MessageArrival a ON a.message_id=m.id
), actual AS (
 SELECT message_id,repository_id,thread_id,created_ms,arrival_seq FROM MessageScope
)
 SELECT (SELECT COUNT(*) FROM (SELECT * FROM expected EXCEPT SELECT * FROM actual))
      + (SELECT COUNT(*) FROM (SELECT * FROM actual EXCEPT SELECT * FROM expected))
      + (SELECT COUNT(*) FROM (SELECT id FROM Message EXCEPT SELECT message_id FROM MessageArrival))
      + (SELECT COUNT(*) FROM (SELECT message_id FROM MessageArrival EXCEPT SELECT id FROM Message))`
	if n := rowCount(t, s, differences); n != 0 {
		t.Errorf("durable mail and its scope or arrivals differ in %d records", n)
	}
	var arrivals string
	if err := s.db.QueryRow(`SELECT group_concat(message_id, ',') FROM
 (SELECT message_id FROM MessageArrival ORDER BY seq)`).Scan(&arrivals); err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(messages, ","); arrivals != want {
		t.Errorf("retained arrivals = %q, want %q", arrivals, want)
	}
}
