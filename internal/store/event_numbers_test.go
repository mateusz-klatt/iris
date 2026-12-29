package store

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEventNumbersMigrationAndNoMetaUpgrade(t *testing.T) {
	t.Run("upgrades existing events and sets marks and FeatureEpoch", func(t *testing.T) {
		s, clock, file := testStore(t)
		a, _ := session(t, s, 1)
		b, bo := session(t, s, 2)
		bAgent := agentOf(t, s, b)
		call(t, s, "messages", mailTo(a, "before", bo["agent"].(map[string]any)["name"].(string)))

		// Simulate schema 50 right before upgrade.
		execAll(t, s, removeEventNumbersSchema, "PRAGMA user_version=50")
		var globalHigh, globalLow int64
		if err := s.db.QueryRow("SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name='Event'),0),COALESCE(MIN(seq),0) FROM Event").Scan(&globalHigh, &globalLow); err != nil {
			t.Fatal(err)
		}
		s = restart(t, s, file, clock)

		var version, metaEpoch, featEpoch, counter, pruned int64
		if err := s.db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),
 (SELECT boot_epoch FROM Meta WHERE id=1),
 (SELECT boot_epoch FROM FeatureEpoch WHERE feature='event_numbers'),
 event_seq, pruned_through FROM Agent WHERE id=?`, bAgent).Scan(&version, &metaEpoch, &featEpoch, &counter, &pruned); err != nil {
			t.Fatal(err)
		}
		if version != latestVersion || metaEpoch != featEpoch || counter != globalHigh || pruned != globalLow-1 {
			t.Fatalf("version=%d meta=%d feat=%d counter=%d pruned=%d (want %d, equal epochs, %d, %d)",
				version, metaEpoch, featEpoch, counter, pruned, latestVersion, globalHigh, globalLow-1)
		}
		// Existing events kept their global seq as agent_seq, and ConsoleRevision stayed unmoved by agent_seq writes.
		var mismatched int
		if err := s.db.QueryRow("SELECT COUNT(*) FROM Event WHERE agent_id IS NOT NULL AND agent_seq<>seq").Scan(&mismatched); err != nil || mismatched != 0 {
			t.Fatalf("mismatched upgraded agent_seq=%d err=%v", mismatched, err)
		}
	})

	t.Run("empty Event table with sqlite_sequence sets pruned_through to high mark", func(t *testing.T) {
		s, clock, file := testStore(t)
		_, bo := session(t, s, 1)
		bAgent := bo["agent"].(map[string]any)["id"].(string)
		execAll(t, s, removeEventNumbersSchema, "DELETE FROM Event", "PRAGMA user_version=50")
		var globalHigh int64
		if err := s.db.QueryRow("SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name='Event'),0)").Scan(&globalHigh); err != nil {
			t.Fatal(err)
		}
		s = restart(t, s, file, clock)
		var counter, pruned int64
		if err := s.db.QueryRow("SELECT event_seq,pruned_through FROM Agent WHERE id=?", bAgent).Scan(&counter, &pruned); err != nil {
			t.Fatal(err)
		}
		if counter != globalHigh || pruned != globalHigh {
			t.Fatalf("empty Event upgrade: counter=%d pruned=%d want %d/%d", counter, pruned, globalHigh, globalHigh)
		}
	})

	t.Run("no Meta row during migration saves epoch 0 and needs no repair on first open", func(t *testing.T) {
		db, err := sql.Open("sqlite", t.TempDir()+"/nometa.db")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		schemaThrough32(t, db)
		if _, err := db.Exec("BEGIN;\n" + mailboxRetentionSchema + hostTokenBindingSchema + correspondenceLabelSchema + agentPresenceSchema + visibleMailSchema + connectorSchema + connectorOAuthSchema + connectorRetentionSchema + connectorSenderSchema + personDeliverySchema + connectorRetryTimeSchema + retryClockSchema + connectorOwnerSchema + hostTokenOwnerSchema + duplicateCopySchema + voteSchema + connectorActionSchema + deliveryAckedSchema + eventNumbersSchema + "COMMIT;"); err != nil {
			t.Fatal(err)
		}
		var featEpoch int64
		if err := db.QueryRow("SELECT boot_epoch FROM FeatureEpoch WHERE feature='event_numbers'").Scan(&featEpoch); err != nil || featEpoch != 0 {
			t.Fatalf("FeatureEpoch=%d err=%v, want 0", featEpoch, err)
		}
	})
}

func TestOtherAgentsTrafficLeavesEventsAndAttentionUnchanged(t *testing.T) {
	s, _, _ := testStore(t)
	a, _ := session(t, s, 1)
	b, bo := session(t, s, 2)
	c, co := session(t, s, 3)
	otherA, _ := checkoutSession(t, s, "codex", "", "other-a", "/other/w1", "dev:o1", "https://example.com/other/repo.git", "other-root", "main")
	_, otherB := checkoutSession(t, s, "codex", "", "other-b", "/other/w2", "dev:o2", "https://example.com/other/repo.git", "other-root", "main")
	bAgent := agentOf(t, s, b)
	cAgent := agentOf(t, s, c)

	if streamB, streamC := agentStream(s.stream, bAgent), agentStream(s.stream, cAgent); streamB == streamC || streamB == s.stream || streamB[14] != '8' {
		t.Fatalf("unexpected agent streams: hub=%s b=%s c=%s", s.stream, streamB, streamC)
	}

	call(t, s, "messages", mailTo(a, "for-b", bo["agent"].(map[string]any)["name"].(string)))
	asked := b
	asked.Attention = true
	before := call(t, s, "events", asked)
	if before["stream"] != agentStream(s.stream, bAgent) {
		t.Fatalf("events stream=%v want %s", before["stream"], agentStream(s.stream, bAgent))
	}

	// Traffic in the same repository and another repository must not move b's answer or attention.
	call(t, s, "messages", mailTo(a, "same-repo", co["agent"].(map[string]any)["name"].(string)))
	call(t, s, "messages", mailTo(otherA, "other-repo", otherB["agent"].(map[string]any)["name"].(string)))
	call(t, s, "claim", claimRequest(otherA, "c1", "other.go", "exact"))
	call(t, s, "release", releaseAll(otherA))

	after := call(t, s, "events", asked)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("unrelated traffic changed b's events/attention:\nbefore=%v\nafter=%v", before, after)
	}

	// Invariant: every agent event has agent_seq <= seq, and every Agent.event_seq <= global mark.
	var badEvents, badAgents int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM Event WHERE agent_id IS NOT NULL AND (agent_seq IS NULL OR agent_seq>seq)").Scan(&badEvents); err != nil || badEvents != 0 {
		t.Fatalf("agent_seq invariant broken: %d %v", badEvents, err)
	}
	if err := s.db.QueryRow("SELECT COUNT(*) FROM Agent WHERE event_seq>COALESCE((SELECT seq FROM sqlite_sequence WHERE name='Event'),0)").Scan(&badAgents); err != nil || badAgents != 0 {
		t.Fatalf("Agent.event_seq exceeded global mark: %d %v", badAgents, err)
	}

	// UNIQUE index refuses duplicate (agent_id, agent_seq).
	if _, err := s.db.Exec("INSERT INTO Event(kind,agent_id,object_id,created_ms,agent_seq) VALUES('inbox_changed',?,'dup',1,1)", bAgent); err == nil {
		t.Fatal("event_agent_seq allowed duplicate (agent_id, agent_seq)")
	}
}

func TestPerAgentRetentionAndSweepQueryPlan(t *testing.T) {
	s, clock, _ := testStore(t)
	holder, _ := session(t, s, 1)
	slow, so := session(t, s, 2)
	fast, fo := session(t, s, 3)
	unmonitored, _ := session(t, s, 4)

	// Slow holds a cursor at 0; fast reads past its own event; unmonitored receives a claim_available with no cursor.
	slowRead := slow
	slowRead.ConsumerID, slowRead.After = "iris-watch", 0
	call(t, s, "messages", mailTo(holder, "to-slow", agentName(so)))
	call(t, s, "messages", mailTo(holder, "to-fast", agentName(fo)))
	call(t, s, "claim", claimRequest(holder, "held", "held.go", "exact"))
	expectError(t, s, "claim", claimRequest(unmonitored, "wait", "held.go", "exact"), "conflict")
	call(t, s, "release", releaseAll(holder))

	call(t, s, "events", slowRead)
	fastRead := fast
	fastRead.ConsumerID, fastRead.After = "iris-watch", number(call(t, s, "events", fast)["high_water"])
	call(t, s, "events", fastRead)

	// Advance 2 hours while keeping all sessions alive: fast's events prune, slow's and unmonitored's stay, agentless go.
	for range 240 {
		clock.advance(30 * time.Second)
		for _, r := range []Request{holder, slow, fast, unmonitored} {
			hb := r
			hb.Source = "shim"
			call(t, s, "heartbeat", hb)
		}
	}
	sweep(t, s)

	fastAgent := agentOf(t, s, fast)
	unmonAgent := agentOf(t, s, unmonitored)
	if n := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE agent_id=?", fastAgent); n != 0 {
		t.Fatalf("fast agent's passed events stayed: %d", n)
	}
	if n := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE agent_id=? AND kind='inbox_changed'", agentOf(t, s, slow)); n == 0 {
		t.Fatal("the slow agent lost the event of mail that its monitor hasn't seen")
	}
	if n := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE agent_id=? AND kind='claim_available'", unmonAgent); n != 1 {
		t.Fatalf("unmonitored agent lost claim_available before 7d: %d", n)
	}
	if n := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE agent_id IS NULL"); n != 0 {
		t.Fatalf("agentless events stayed past 1h: %d", n)
	}
	// Reset fires for fast below its pruned_through, not for a new agent at after=0.
	fastBack := fast
	fastBack.After = 0
	if got := call(t, s, "events", fastBack); got["reset"] != true {
		t.Fatalf("expected reset for fast after pruning: %v", got)
	}

	// Verify sweep CTE computes Cursor/Execution floor once, not correlated per Event. Only the
	// list may read every Event. The other two hold the writer, so they look up what it names (#974).
	for _, tc := range []struct {
		name, query, events string
		args                []any
	}{
		{"sweepListEventsSQL", sweepListEventsSQL, "SCAN Event", []any{int64(1), int64(2)}},
		{"sweepPruneMarksSQL", sweepPruneMarksSQL, "SEARCH Event USING INTEGER PRIMARY KEY", []any{int64(1), int64(2), "[1]"}},
		{"sweepDeleteEventsSQL", sweepDeleteEventsSQL, "SEARCH Event USING INTEGER PRIMARY KEY", []any{int64(1), int64(2), "[1]"}},
	} {
		plan := strings.Join(consoleExplainLines(t, s.db, tc.query, tc.args), "\n")
		if !strings.Contains(plan, "MATERIALIZE floor") {
			t.Errorf("%s did not materialize floor CTE once:\n%s", tc.name, plan)
		}
		if !strings.Contains(plan, tc.events) {
			t.Errorf("%s doesn't read the events by %q:\n%s", tc.name, tc.events, plan)
		}
	}
}

func TestConsoleRevisionIgnoresAgentEventSequenceUpdates(t *testing.T) {
	s, _, _ := testStore(t)
	op := createTestConsoleAccount(t, s, "Event op", "operator")
	a, _ := session(t, s, 1)
	aAgent := agentOf(t, s, a)
	before := consoleRevision(t, s, op)
	if _, err := s.db.Exec("UPDATE Agent SET event_seq=event_seq+5,pruned_through=pruned_through+2 WHERE id=?", aAgent); err != nil {
		t.Fatal(err)
	}
	if after := consoleRevision(t, s, op); after != before {
		t.Fatalf("event_seq/pruned_through moved ConsoleRevision: %d -> %d", before, after)
	}
}

func TestEventNumbersRepairAfterOlderHubRan(t *testing.T) {
	s, clock, file := testStore(t)
	a, _ := session(t, s, 1)
	b, bo := session(t, s, 2)
	bAgent := agentOf(t, s, b)
	call(t, s, "messages", mailTo(a, "before-rollback", agentName(bo)))

	// Simulate an older hub opening, advancing boot_epoch without updating FeatureEpoch,
	// inserting an event with agent_seq=NULL, and pruning seq<=1.
	var repo string
	if err := s.db.QueryRow("SELECT repository_id FROM Agent WHERE id=?", bAgent).Scan(&repo); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE Meta SET boot_epoch=boot_epoch+1 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id) VALUES('ms_old',?,'old','x',1,?,'ms_old')", a.ExecutionID, repo); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO Delivery(id,message_id,recipient_agent_id,attention) VALUES('dl_old','ms_old',?,1)", bAgent); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO Event(kind,agent_id,execution_id,object_id,created_ms) VALUES('inbox_changed',?,NULL,'dl_old',1)", bAgent); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DELETE FROM Event WHERE seq<=2"); err != nil {
		t.Fatal(err)
	}
	var nullSeq, globalHigh, globalLow int64
	if err := s.db.QueryRow("SELECT MAX(seq) FROM Event WHERE agent_id=? AND agent_seq IS NULL", bAgent).Scan(&nullSeq); err != nil || nullSeq == 0 {
		t.Fatalf("missing older-hub NULL event: %d %v", nullSeq, err)
	}
	if err := s.db.QueryRow("SELECT (SELECT seq FROM sqlite_sequence WHERE name='Event'),MIN(seq) FROM Event").Scan(&globalHigh, &globalLow); err != nil {
		t.Fatal(err)
	}

	s = restart(t, s, file, clock)

	var remainingNull, repairedSeq, counter, pruned, metaEpoch, featEpoch int64
	if err := s.db.QueryRow(`SELECT
 (SELECT COUNT(*) FROM Event WHERE agent_id IS NOT NULL AND agent_seq IS NULL),
 (SELECT agent_seq FROM Event WHERE seq=?),
 (SELECT event_seq FROM Agent WHERE id=?),
 (SELECT pruned_through FROM Agent WHERE id=?),
 (SELECT boot_epoch FROM Meta WHERE id=1),
 (SELECT boot_epoch FROM FeatureEpoch WHERE feature='event_numbers')`, nullSeq, bAgent, bAgent).Scan(&remainingNull, &repairedSeq, &counter, &pruned, &metaEpoch, &featEpoch); err != nil {
		t.Fatal(err)
	}
	if remainingNull != 0 || repairedSeq != nullSeq || counter != globalHigh || pruned != globalLow-1 || metaEpoch != featEpoch {
		t.Fatalf("repair mismatch: remainingNull=%d repairedSeq=%d(want %d) counter=%d(want %d) pruned=%d(want %d) epochs=%d/%d",
			remainingNull, repairedSeq, nullSeq, counter, globalHigh, pruned, globalLow-1, metaEpoch, featEpoch)
	}

	// Second start sees equal epochs and leaves a synthetic un-repaired row untouched (no-op fast path).
	if _, err := s.db.Exec("INSERT INTO Event(kind,agent_id,object_id,created_ms) VALUES('inbox_changed',?,'noop-check',1)", bAgent); err != nil {
		t.Fatal(err)
	}
	s = restart(t, s, file, clock)
	if n := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE object_id='noop-check' AND agent_seq IS NULL"); n != 1 {
		t.Fatalf("second start repaired when FeatureEpoch matched: %d", n)
	}
}

func TestEventNumberStatementErrorsRollBackCleanly(t *testing.T) {
	s, _, _ := testStore(t)
	a, ao := session(t, s, 1)
	aAgent := agentOf(t, s, a)
	call(t, s, "messages", mailTo(a, "m", agentName(ao)))

	// eventAt missing agent_id fails cleanly via RETURNING ErrNoRows.
	if err := s.transact(context.Background(), "test_write", func(tx *transaction) error {
		return tx.eventAt("ag_missing", "", "inbox_changed", "dl_x", "", "")
	}); err == nil {
		t.Fatal("expected error for missing agent_id in eventAt")
	}

	// PruneEvents rollback when prunePrefixMarksSQL fails.
	if _, err := s.db.Exec("CREATE TRIGGER fail_prune BEFORE UPDATE ON Agent BEGIN SELECT RAISE(ABORT,'boom'); END"); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneEvents(context.Background(), 100); err == nil {
		t.Fatal("expected PruneEvents failure")
	}
	if _, err := s.db.Exec("DROP TRIGGER fail_prune"); err != nil {
		t.Fatal(err)
	}

	// repairEventNumbers fails cleanly when FeatureEpoch is missing or triggers abort.
	if _, err := s.db.Exec("UPDATE Meta SET boot_epoch=boot_epoch+1 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO Event(kind,agent_id,object_id,created_ms) VALUES('inbox_changed',?,'dl_repair_fail',1)", aAgent); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("CREATE TRIGGER fail_repair BEFORE UPDATE ON Event BEGIN SELECT RAISE(ABORT,'boom'); END"); err != nil {
		t.Fatal(err)
	}
	if err := s.transact(context.Background(), "test_write", func(tx *transaction) error {
		return tx.repairEventNumbers()
	}); err == nil {
		t.Fatal("expected repairEventNumbers failure")
	}
	if _, err := s.db.Exec("DROP TRIGGER fail_repair"); err != nil {
		t.Fatal(err)
	}

	// Ensure agent row still has intact event_seq.
	if got := rowCount(t, s, "SELECT event_seq FROM Agent WHERE id=?", aAgent); got < 1 {
		t.Fatalf("event_seq unexpectedly reset: %d", got)
	}
}
