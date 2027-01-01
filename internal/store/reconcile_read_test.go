package store

import (
	"context"
	"crypto/sha256"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"
)

func shellReadFixture(t *testing.T) (*Store, *fakeClock, Principal, Request) {
	t.Helper()
	s, clock, _ := testStore(t)
	clock.advance(time.Second)
	token, err := s.AddHostToken(t.Context(), "shell-desk", "desk")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(token))
	principal := Principal{Kind: HostPrincipal, CredentialDigest: digest[:]}
	r := Request{Host: "desk", Client: "codex", SessionID: "shell", Source: "hook", Kind: "before",
		Cwd: "/repo", Worktree: "/repo", WorktreeID: "dev:1", CommonDir: "/repo/.git",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Branch: "main",
		ClientPID: 20, ClientPIDStartMS: 30, SuccessionProof: true, OmitSessionLists: true}
	registered := machineTestCall(t, s, principal, "reconcile", r)["session"].(map[string]any)
	r.Generation = number(registered["generation"])
	return s, clock, principal, r
}

func TestUnchangedShellReconcilesWhileTheWriterIsHeld(t *testing.T) {
	s, clock, p, req := shellReadFixture(t)
	clock.advance(time.Millisecond)
	req.Kind = "after"
	ctx := WithAuthorization(t.Context(), p)
	type result struct {
		out map[string]any
		err error
	}
	results := make(chan result, 1)
	s.mu.Lock()
	go func() {
		out, err := s.Call(ctx, "reconcile", req)
		results <- result{out, err}
	}()
	var read result
	select {
	case read = <-results:
		s.mu.Unlock()
	case <-time.After(time.Second):
		s.mu.Unlock()
		<-results
		t.Fatal("an unchanged shell reconcile waited for the writer")
	}
	if read.err != nil {
		t.Fatal(read.err)
	}
	var renewed int64
	if err := s.db.QueryRow("SELECT lease_renewed_tick_ms FROM Execution WHERE session_id='shell'").Scan(&renewed); err != nil || renewed != 1000 {
		t.Fatalf("read changed the last renewal: %d, %v", renewed, err)
	}
	writer := call(t, s, "reconcile", req)
	readSession := read.out["session"].(map[string]any)
	if got := number(readSession["lease_ms"]); got != 899999 {
		t.Fatalf("reported remaining lease %d, want 899999", got)
	}
	readSession["lease_ms"] = writer["session"].(map[string]any)["lease_ms"]
	if !reflect.DeepEqual(read.out, writer) {
		t.Fatalf("read reply differs from writer:\nread: %#v\nwrite: %#v", read.out, writer)
	}
}

func TestUnchangedShellFallsBackAtTimingBoundaries(t *testing.T) {
	for _, tc := range []struct{ name, update string }{
		{"hook sighting exactly five seconds old", "hook_seen_ms=hook_seen_ms-5000"},
		{"session sighting exactly five seconds old", "last_seen_ms=last_seen_ms-5000"},
		{"future hook sighting", "hook_seen_ms=hook_seen_ms+1"},
		{"future session sighting", "last_seen_ms=last_seen_ms+1"},
		{"future monotonic renewal", "lease_renewed_tick_ms=lease_renewed_tick_ms+1"},
		{"zero renewal", "lease_renewed_tick_ms=0"},
		{"only half of the ordinary lease left", "deadline_tick_ms=lease_renewed_tick_ms+450000"},
		{"only half of the heartbeat lease left", "heartbeat_mode=1,deadline_tick_ms=lease_renewed_tick_ms+30000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, p, req := shellReadFixture(t)
			if _, err := s.db.Exec("UPDATE Execution SET " + tc.update + " WHERE session_id='shell'"); err != nil {
				t.Fatal(err)
			}
			if _, ok := s.readUnchangedShell(WithAuthorization(t.Context(), p), req); ok {
				t.Fatal("a timing boundary was answered from the read snapshot")
			}
		})
	}
}

func TestUnchangedShellReadsNewAttentionAndLeavesExpiryToTheWriter(t *testing.T) {
	s, clock, p, req := shellReadFixture(t)
	ctx := WithAuthorization(t.Context(), p)
	actor, _ := session(t, s, 2)
	var name string
	if err := s.db.QueryRow(`SELECT a.name FROM Agent a JOIN Execution e ON a.id=e.agent_id
 WHERE e.session_id='shell'`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	call(t, s, "messages", Request{ExecutionID: actor.ExecutionID, Generation: actor.Generation,
		Key: "new-mail", To: []string{name}, Body: "current mail"})
	read, ok := s.readUnchangedShell(ctx, req)
	if !ok || read["attention"].(map[string]any)["unread"] != 1 {
		t.Fatalf("read missed pending mail: %#v", read)
	}
	claim := call(t, s, "claim", claimRequest(actor, "expiring", "file.go", "exact"))
	fence := number(claim["fence"])
	if _, err := s.db.Exec("UPDATE Claim SET expires_ms=? WHERE fence=?", clock.Now().UnixMilli(), fence); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.readUnchangedShell(ctx, req); ok {
		t.Fatal("an overdue claim did not force the writer")
	}
	machineTestCall(t, s, p, "reconcile", req)
	var revoked bool
	if err := s.db.QueryRow("SELECT revoked_ms IS NOT NULL FROM Claim WHERE fence=?", fence).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("writer did not revoke the expired claim: %v, %v", revoked, err)
	}
}

func TestUnchangedShellFallsBackWhenBranchOrCredentialChanges(t *testing.T) {
	s, _, p, req := shellReadFixture(t)
	ctx := WithAuthorization(t.Context(), p)
	req.Kind = "after"
	req.Status = map[string]string{"a.go": " M"}
	machineTestCall(t, s, p, "reconcile", req)
	req.Branch = "changed"
	if _, ok := s.readUnchangedShell(ctx, req); ok {
		t.Fatal("a branch-only change did not force the writer")
	}
	machineTestCall(t, s, p, "reconcile", req)
	var branch string
	if err := s.db.QueryRow("SELECT branch FROM Claim WHERE origin='auto' AND path='a.go'").Scan(&branch); err != nil || branch != req.Branch {
		t.Fatalf("writer did not update the automatic claim branch: %q, %v", branch, err)
	}
	req.Branch = "main"
	if _, err := s.RevokeToken(t.Context(), "shell-desk"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.readUnchangedShell(ctx, req); ok {
		t.Fatal("a revoked credential answered from the read snapshot")
	}
	_, err := s.Call(ctx, "reconcile", req)
	machineTestError(t, err, "unauthorized", "")
}

func TestUnchangedShellMatchesWriterAcrossStatusSequences(t *testing.T) {
	s, clock, p, req := shellReadFixture(t)
	ctx := WithAuthorization(t.Context(), p)
	random := rand.New(rand.NewPCG(974, 2027))
	statuses := []map[string]string{nil, {"a.go": " M"}, {"a.go": "M ", "b.go": "??"}}
	hits := 0
	for i := range 40 {
		clock.advance(time.Millisecond)
		req.Kind = "before"
		if i%2 == 1 {
			req.Kind = "after"
		}
		req.Status = statuses[random.IntN(len(statuses))]
		read, ok := s.readUnchangedShell(ctx, req)
		if !ok {
			machineTestCall(t, s, p, "reconcile", req)
			continue
		}
		hits++
		before := durableShellState(t, s)
		writer := call(t, s, "reconcile", req)
		read["session"].(map[string]any)["lease_ms"] = writer["session"].(map[string]any)["lease_ms"]
		if !reflect.DeepEqual(read, writer) {
			t.Fatalf("reply at step %d:\nread: %#v\nwrite: %#v", i, read, writer)
		}
		for table, rows := range durableShellState(t, s) {
			if !reflect.DeepEqual(rows, before[table]) {
				t.Fatalf("writer would change %s at step %d", table, i)
			}
		}
	}
	if hits == 0 || hits == 40 {
		t.Fatalf("got %d read hits, want both paths exercised", hits)
	}
}

// Test both paths on the same database to compare stable IDs and counters.
// Only the explicitly coalesced timing columns and global changed events are
// removed from the comparison. Per-agent events and claim deadlines remain.
func durableShellState(t *testing.T, s *Store) map[string][][]any {
	t.Helper()
	var names []string
	rows, err := s.db.Query("SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	state := make(map[string][][]any, len(names))
	for _, name := range names {
		state[name] = nil
		query := `SELECT * FROM "` + strings.ReplaceAll(name, `"`, `""`) + `"`
		if name == "Event" {
			query += " WHERE agent_id IS NOT NULL OR kind <> 'changed'"
		}
		rows, err := s.db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			destinations := make([]any, len(values))
			for i := range values {
				destinations[i] = &values[i]
			}
			if err := rows.Scan(destinations...); err != nil {
				t.Fatal(err)
			}
			if name == "Execution" {
				for i, column := range columns {
					switch column {
					case "hook_seen_ms", "last_seen_ms", "lease_renewed_tick_ms", "deadline_tick_ms":
						values[i] = nil
					}
				}
			}
			state[name] = append(state[name], values)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return state
}
