package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// queryPlan is SQLite's plan for query, one detail per step.
func queryPlan(t *testing.T, s *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return details
}

// Migration 023 reads Event once, however many events and pending deliveries there are. One pass
// gathers each delivery's newest inbox_changed event, and each delivery then finds its own by
// key; no delivery reads the events again.
func TestTheAttentionMigrationReadsTheEventsOnce(t *testing.T) {
	s, _, _ := testStore(t)
	for _, query := range []string{attentionHighWaterSQL, attentionNewestEventSQL} {
		details := queryPlan(t, s, query)
		plan := strings.Join(details, "; ")
		t.Log(plan)
		scans := 0
		for _, detail := range details {
			if strings.Contains(detail, "CORRELATED") {
				t.Errorf("a step runs once per row: %s", plan)
			}
			if strings.HasPrefix(detail, "SCAN Event") {
				scans++
			}
		}
		if scans > 1 {
			t.Errorf("Event is read %d times: %s", scans, plan)
		}
	}
}

// Session renewal and inbox run under the writer lock. Read the actual
// statements so a change to either count or the page cannot walk old mail.
func TestSessionAndInboxSeekOnlyUnsettledDeliveries(t *testing.T) {
	tr := &sqlTracer{}
	s, err := openDatabase(t.TempDir()+"/unread.db", newSyncFakeClock(time.Unix(1800000000, 0)), registerTraceDriver(tr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	r, joined := session(t, s, 1)
	agent := joined["agent"].(map[string]any)["id"].(string)
	repo := joined["repository_id"].(string)
	for _, scope := range []hostScope{nil, {repo: true}} {
		tr.reset(true)
		err = s.transact(t.Context(), "test", func(tx *transaction) error {
			tx.scope = scope
			if _, err := tx.unreadMail(agent); err != nil {
				return err
			}
			_, err := tx.inbox(r)
			return err
		})
		statements := tr.snapshot()
		tr.reset(false)
		if err != nil {
			t.Fatal(err)
		}
		reads := 0
		for _, st := range statements {
			if !strings.Contains(st.SQL, "FROM Delivery ") {
				continue
			}
			reads++
			plan := strings.Join(queryPlan(t, s, st.SQL, st.Args...), "\n")
			if !strings.Contains(plan, "delivery_unacked_recipient (recipient_agent_id=?)") || strings.Contains(plan, "Ack") {
				t.Errorf("scope %v reads historical mail for %s:\n%s", scope, st.SQL, plan)
			}
		}
		if reads != 3 {
			t.Errorf("scope %v: got %d queries, want session unread count, inbox page and remaining count", scope, reads)
		}
	}
}

func TestIdleCoordinationPlansAvoidScanningHistoricalRows(t *testing.T) {
	for _, history := range []int{200, 2000} {
		t.Run(fmt.Sprint(history), func(t *testing.T) {
			s, clock, _ := testStore(t)
			r, registered := session(t, s, 1)
			agent := registered["agent"].(map[string]any)["id"].(string)
			repo := registered["repository_id"].(string)
			call(t, s, "claim", claimRequest(r, "live-claim", "live.go", "exact"))
			call(t, s, "messages", Request{ExecutionID: r.ExecutionID, Generation: r.Generation, Key: "live-mail", To: []string{agent}, Body: "live attention"})
			tx, err := s.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			for i := range history {
				ex, message, delivery := fmt.Sprint("plan-ex-", i), fmt.Sprint("plan-mail-", i), fmt.Sprint("plan-delivery-", i)
				for _, statement := range []struct {
					query string
					args  []any
				}{
					{`INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,deadline_tick_ms,state,client_pid,client_pid_start_ms,single_session) VALUES(?,?,?,'host','codex',?,1,'/repo/w1','old',1,0,'ended',0,0,1)`, []any{ex, agent, repo, ex}},
					{`INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch,revoked_ms) VALUES(?,?,'exact',?,?,'explicit',1,1)`, []any{ex, repo, ex, ex}},
					{`INSERT INTO Message(id,sender_execution_id,repository_id,thread_id,subject,body,created_ms) VALUES(?,?,?,?,'old','historical content',1)`, []any{message, ex, repo, message}},
					{`INSERT INTO Delivery(id,message_id,recipient_agent_id,execution_id,attempt,attention) VALUES(?,?,?,?,1,0)`, []any{delivery, message, agent, ex}},
					{`INSERT INTO Ack(delivery_id,execution_id,attempt,acked_ms) VALUES(?,?,1,1)`, []any{delivery, ex}},
					{`INSERT INTO Event(kind,agent_id,object_id,created_ms) VALUES('inbox_changed',?,?,1)`, []any{agent, delivery}},
				} {
					if _, err := tx.Exec(statement.query, statement.args...); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			// A member's token sees only the mail of its repositories. That condition must not make the
			// hub read all of their mail (#795).
			visible, scope := hostScope{repo: true}.mail()
			member := func(before ...any) []any { return append(before, scope...) }
			message := "Message EXISTS USING INDEX sqlite_autoindex_Message_1 (id=?)"
			waiting := []string{"delivery_attention_recipient", message}
			// An event looks up its own delivery, and not all mail that waits for some agent.
			page := []string{"event_agent_seq", "Delivery USING INDEX sqlite_autoindex_Delivery_1 (id=?)"}
			for _, query := range []struct {
				name, sql string
				args      []any
				indexes   []string
			}{
				{"a member's attention count", pendingDeliveriesSQL + visible, member(agent), waiting},
				{"a member's pending mail", pendingMailSQL + visible, member(agent), waiting},
				{"a member's mail to replay", pendingReplaySQL + visible, member(int64(1), agent), waiting},
				{"a member's event page", fmt.Sprintf(agentEventsSQL, visible), append(member(), int64(0), agent, r.ExecutionID, 100), append(page, message)},
				{"a member's repositories", memberScopeSQL, []any{"account", "outside:host"}, []string{"RepositoryAlias USING COVERING INDEX sqlite_autoindex_RepositoryAlias_1 (alias>? AND alias<?)"}},
				{"stall credit", creditStallSQL, []any{clock.Tick(), stallStepMS, stallCapMS, s.epoch, clock.Tick() - 10000, clock.Tick(), stallCapMS, clock.Tick()}, []string{"execution_active_deadline"}},
				{"execution expiry", expireExecutionsSQL, []any{clock.Now().UnixMilli(), s.epoch, clock.Tick()}, []string{"execution_active_deadline"}},
				{"claim expiry", expiredClaimsSQL, []any{clock.Now().UnixMilli()}, []string{"claim_unrevoked_execution"}},
				{"transition requeue", requeueExecutionSQL, []any{r.ExecutionID}, []string{"delivery_execution", "sqlite_autoindex_Ack_1"}},
				{"missed receipt", missedReceiptsSQL, []any{clock.Now().UnixMilli()}, []string{"DeliveryReceiptDue"}},
				{"console expiry", expireConsoleSessionsSQL, []any{clock.Now().UnixMilli()}, []string{"console_session_expiry"}},
				{"attention count", pendingDeliveriesSQL, []any{agent}, []string{"delivery_attention_recipient"}},
				{"pending mail and its identity", pendingMailSQL, []any{agent}, []string{"delivery_attention_recipient"}},
				{"freed paths and their identity", freedPathsSQL, []any{agent, r.ExecutionID}, []string{"SEARCH Event USING INDEX event_execution (execution_id=?)"}},
				{"event page", fmt.Sprintf(agentEventsSQL, ""), []any{int64(0), agent, r.ExecutionID, 100}, page},
			} {
				details := queryPlan(t, s, query.sql, query.args...)
				plan := strings.Join(details, "; ")
				t.Logf("%s with %d historical rows: %s", query.name, history, plan)
				for _, index := range query.indexes {
					if !strings.Contains(plan, index) {
						t.Errorf("%s does not use %s: %s", query.name, index, plan)
					}
				}
				for _, detail := range details {
					if detail == "SCAN Execution" || detail == "SCAN Delivery" || detail == "SCAN c" || strings.HasPrefix(detail, "SCAN Message") || strings.Contains(detail, "retention_message_origin") {
						t.Errorf("%s reads history: %s", query.name, plan)
					}
				}
			}
		})
	}
}

func TestChoiceAExistsUsesPartialAndSessionIndexes(t *testing.T) {
	for _, history := range []int{200, 2000} {
		t.Run(fmt.Sprint(history), func(t *testing.T) {
			s, clock, _ := testStore(t)
			first := call(t, s, "sessions", Request{
				Client: "cursor", Host: "host", SessionID: "real-plan",
				Cwd: "/repo/w", Worktree: "/repo/w", Branch: "main", Source: "hook",
				ClientPID: 42, ClientPIDStartMS: 100, SingleSession: true,
			})
			agent := first["agent"].(map[string]any)["id"].(string)
			repo := first["repository_id"].(string)
			tx, err := s.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			for i := range history {
				ex := fmt.Sprint("plan-ca-", i)
				hookSeen := int64(0)
				if i%2 == 0 {
					hookSeen = clock.Now().UnixMilli()
				}
				if _, err := tx.Exec(
					`INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,deadline_tick_ms,lease_renewed_tick_ms,state,client_pid,client_pid_start_ms,single_session,hook_seen_ms) VALUES(?,?,?,'host','cursor',?,1,'/repo/w','old',1,0,0,'ended',?,?,1,?)`,
					ex, agent, repo, ex, int64(1000+i), int64(2000+i), hookSeen,
				); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name, sql, wantIndex string
				args                 []any
			}{
				{
					name:      "process Choice A EXISTS",
					sql:       choiceAProcessExistsSQL,
					args:      []any{"host", "cursor", int64(42), int64(100)},
					wantIndex: "execution_process_hook",
				},
				{
					name:      "session Choice A EXISTS",
					sql:       choiceASessionExistsSQL,
					args:      []any{"host", "cursor", "real-plan"},
					wantIndex: "sqlite_autoindex_Execution_2",
				},
			} {
				details := queryPlan(t, s, tc.sql, tc.args...)
				plan := strings.Join(details, "; ")
				t.Logf("%s with %d historical rows: %s", tc.name, history, plan)
				if !strings.Contains(plan, tc.wantIndex) {
					t.Errorf("%s does not use %s: %s", tc.name, tc.wantIndex, plan)
				}
				for _, detail := range details {
					if detail == "SCAN Execution" {
						t.Errorf("%s scans history: %s", tc.name, plan)
					}
				}
			}
		})
	}
}
