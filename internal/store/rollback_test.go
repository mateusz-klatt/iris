package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// These faults use SQLite's actual ABORT semantics. Every failed public operation
// must leave the entire durable state, including retry keys and events, unchanged.
func TestWriteFailuresAreAtomic(t *testing.T) {
	for _, tc := range []struct{ table, verb, op string }{
		{"Repository", "INSERT", "sessions"}, {"RepositoryAlias", "INSERT", "sessions"}, {"Agent", "INSERT", "sessions"}, {"Execution", "INSERT", "sessions"},
		{"Execution", "UPDATE", "heartbeat"}, {"Execution", "UPDATE", "end"}, {"Claim", "INSERT", "claim"}, {"Claim", "UPDATE", "claim-reuse"},
		{"Claim", "UPDATE", "touch"}, {"Claim", "UPDATE", "release"}, {"Message", "INSERT", "messages"}, {"Delivery", "INSERT", "messages"},
		{"Event", "INSERT", "messages"}, {"Agent", "UPDATE", "messages"}, {"Delivery", "UPDATE", "messages"}, {"Operation", "INSERT", "messages"}, {"Cursor", "INSERT", "events"}, {"Delivery", "UPDATE", "inbox"},
		{"Ack", "INSERT", "ack"}, {"HostReport", "INSERT", "ui_doctor_put"}, {"ShellSnapshot", "INSERT", "reconcile"},
		{"Claim", "UPDATE", "ui_revoke"}, {"Agent", "INSERT", "ui_messages"}, {"Execution", "INSERT", "ui_messages"}, {"Agent", "UPDATE", "release"},
		{"Execution", "UPDATE", "sessions-supersede"}, {"Delivery", "UPDATE", "sessions-supersede"}, {"Claim", "UPDATE", "sessions-supersede"},
		{"Event", "INSERT", "sessions-supersede"}, {"Execution", "INSERT", "sessions-supersede"},
		{"Execution", "UPDATE", "sessions_end"}, {"Claim", "UPDATE", "sessions_end"},
	} {
		t.Run(tc.table+"/"+tc.verb+"/"+tc.op, func(t *testing.T) {
			s, _, _ := testStore(t)
			a, ar := session(t, s, 1)
			b, br := session(t, s, 2)
			claim := call(t, s, "touch", touchRequest(a, "initial", "held"))
			if claim["action"] != "allow" {
				t.Fatal(claim)
			}
			fences := call(t, s, "claims", Request{RepositoryID: ar["repository_id"].(string)})["claims"].([]map[string]any)
			message := a
			message.Key = "initial-mail"
			message.To = []string{br["agent"].(map[string]any)["name"].(string)}
			message.Body = "persisted"
			call(t, s, "messages", message)
			inbox := call(t, s, "inbox", b)["deliveries"].([]map[string]any)
			if len(inbox) != 1 {
				t.Fatal(inbox)
			}
			op := tc.op
			r := a
			switch op {
			case "sessions":
				r = Request{Client: "codex", Host: "new", SessionID: "new", Cwd: "/new", Worktree: "/new", RemoteURL: "https://new.example/new.git"}
			case "heartbeat":
				r.Source = "shim"
			case "claim":
				r = claimRequest(a, "new-claim", "new", "exact")
			case "claim-reuse":
				op = "claim"
				r = claimRequest(a, "upgrade", "held", "exact")
			case "touch":
				r = touchRequest(a, "renew", "held")
			case "release":
				// The other session waits for the path, so the release writes its wake too.
				if out := call(t, s, "touch", touchRequest(b, "refused", "held")); out["action"] != "deny" {
					t.Fatal(out)
				}
				r.All = true
			case "messages":
				r = message
				r.Key = "new-mail"
			case "events":
				r.ConsumerID = "reader"
			case "inbox":
				r = b
			case "ack":
				r = b
				r.Key = inbox[0]["id"].(string)
				r.Attempt = number(inbox[0]["attempt"])
			case "reconcile":
				r.Kind = "before"
				r.Status = map[string]string{"held": " M"}
			case "ui_revoke":
				r.Fence = number(fences[0]["fence"])
			case "ui_messages":
				r = Request{RepositoryID: ar["repository_id"].(string), Key: "operator", To: message.To, Body: "human"}
			case "sessions-supersede":
				op = "sessions"
				oldReq := Request{Client: "kimi", Host: "host", SessionID: "rb-old", Cwd: "/repo/w1", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook", ClientPID: 515, ClientPIDStartMS: 6161, SingleSession: true}
				oldOut := call(t, s, "sessions", oldReq)
				oldActor := Request{ExecutionID: oldOut["execution_id"].(string), Generation: 1}
				call(t, s, "claim", claimRequest(oldActor, "rb-claim", "rb-held", "exact"))
				rbMail := a
				rbMail.Key, rbMail.To, rbMail.Body = "rb-mail", []string{oldOut["agent"].(map[string]any)["name"].(string)}, "inflight"
				call(t, s, "messages", rbMail)
				call(t, s, "inbox", oldActor)
				r = oldReq
				r.SessionID, r.SupersedeProcess = "rb-new", true
			case "sessions_end":
				endReq := Request{Client: "kimi", Host: "host", SessionID: "rb-end", Cwd: "/repo/w1", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook"}
				endOut := call(t, s, "sessions", endReq)
				endActor := Request{ExecutionID: endOut["execution_id"].(string), Generation: 1}
				call(t, s, "claim", claimRequest(endActor, "rb-end-claim", "rb-end-held", "exact"))
				r = Request{Client: "kimi", Host: "host", SessionID: "rb-end"}
			}
			before := databaseState(t, s)
			q := fmt.Sprintf("CREATE TRIGGER write_failure BEFORE %s ON %s BEGIN SELECT RAISE(ABORT,'injected write failure'); END", tc.verb, tc.table)
			if _, err := s.db.Exec(q); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Call(context.Background(), op, r); err == nil {
				t.Fatal("failed write reported success")
			}
			after := databaseState(t, s)
			if before != after {
				t.Fatalf("partial transaction visible\nbefore %s\nafter %s", before, after)
			}
			if _, err := s.db.Exec("DROP TRIGGER write_failure"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Call(context.Background(), op, r); err != nil {
				t.Fatal("retry did not recover", err)
			}
		})
	}
}
func databaseState(t *testing.T, s *Store) string {
	t.Helper()
	return tableState(t, s, "Meta sqlite_sequence Repository RepositoryAlias Agent Execution Claim Message Delivery PersonDelivery Vote VoteBallot Event Operation Cursor Ack HostReport HostToken HostEnrollment ShellSnapshot ReducedShellSnapshot Waiter WorktreeAlias WorktreeIdentity ConsoleAccount ConsoleRepositoryAccess ConsoleSession ConsoleOperation RetryClock ConsoleAction ConsoleRevision ConnectorClient ConnectorGrant ConnectorKey ConnectorRequestExpiry ConnectorRequestUsed ConnectorCode ConnectorRefresh ConnectorAccessHistory NoteStream NotePolicy RepositoryNoteScope AccountNoteScope ScopedNote NoteRevision NoteDeletion")
}

// tableState is everything in the tables that names lists.
func tableState(t *testing.T, s *Store, names string) string {
	t.Helper()
	out := map[string][][]any{}
	for _, table := range strings.Fields(names) {
		rows, err := s.db.Query("SELECT * FROM " + table + " ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			targets := make([]any, len(columns))
			for i := range values {
				targets[i] = &values[i]
			}
			if err = rows.Scan(targets...); err != nil {
				t.Fatal(err)
			}
			out[table] = append(out[table], values)
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
