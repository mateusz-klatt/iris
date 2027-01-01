package store

import (
	"crypto/sha256"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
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

// requireShellReads drains the counters and checks that these outcomes, one
// for each call, are all that was counted.
func requireShellReads(t *testing.T, s *Store, want ...string) {
	t.Helper()
	counts := map[string]int64{}
	for _, c := range s.DrainShellReads() {
		if c.Count != 0 {
			counts[c.Outcome] = c.Count
		}
	}
	expected := map[string]int64{}
	for _, outcome := range want {
		expected[outcome]++
	}
	if !maps.Equal(counts, expected) {
		t.Fatalf("counted read outcomes %v, want %v", counts, expected)
	}
}

// requireShellRead asks the read path once and checks its answer and its reason.
func requireShellRead(t *testing.T, s *Store, p Principal, r Request, want string) map[string]any {
	t.Helper()
	s.DrainShellReads()
	out, ok := s.readUnchangedShell(WithAuthorization(t.Context(), p), r)
	if ok != (want == "hit") {
		t.Fatalf("read path answered %v, want outcome %q", ok, want)
	}
	requireShellReads(t, s, want)
	return out
}

func shellExec(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestUnchangedShellNamesTheReasonForTheWriter(t *testing.T) {
	const own = "(SELECT id FROM Execution WHERE session_id='shell')"
	for _, tc := range []struct {
		name, want string
		change     func(*testing.T, *Store, *Principal, *Request)
	}{
		{"nothing changed", "hit", func(*testing.T, *Store, *Principal, *Request) {}},
		{"owner credential", "credential", func(_ *testing.T, _ *Store, p *Principal, _ *Request) {
			*p = Principal{Kind: OwnerPrincipal}
		}},
		{"credential without a host", "credential", func(t *testing.T, s *Store, _ *Principal, _ *Request) {
			shellExec(t, s, "UPDATE HostToken SET host_id=NULL")
		}},
		{"credential of another host", "credential", func(_ *testing.T, _ *Store, _ *Principal, r *Request) {
			r.Host = "laptop"
		}},
		{"first registration", "request", func(_ *testing.T, _ *Store, _ *Principal, r *Request) { r.Generation = 0 }},
		{"credential in the remote", "request", func(_ *testing.T, _ *Store, _ *Principal, r *Request) {
			r.RemoteURL = "https://synthetic-user:synthetic-secret@example.com/team/project.git"
		}},
		{"unknown session", "no_session", func(_ *testing.T, _ *Store, _ *Principal, r *Request) { r.SessionID = "unknown" }},
		{"session outside git", "no_session", func(t *testing.T, s *Store, p *Principal, r *Request) {
			out := machineTestCall(t, s, *p, "sessions_outside", Request{Host: r.Host, Client: r.Client, SessionID: "outside",
				Cwd: "/outside", Source: "hook"})
			r.SessionID, r.Generation = "outside", number(out["generation"])
		}},
		{"another generation", "identity", func(_ *testing.T, _ *Store, _ *Principal, r *Request) { r.Generation++ }},
		{"another process", "identity", func(_ *testing.T, _ *Store, _ *Principal, r *Request) { r.ClientPID++ }},
		{"reused process number", "identity", func(_ *testing.T, _ *Store, _ *Principal, r *Request) { r.ClientPIDStartMS++ }},
		{"another single-session flag", "identity", func(_ *testing.T, _ *Store, _ *Principal, r *Request) { r.SingleSession = true }},
		{"session to recover", "lease", func(t *testing.T, s *Store, _ *Principal, _ *Request) {
			shellExec(t, s, "UPDATE Execution SET boot_epoch=boot_epoch-1")
		}},
		{"checkout not seen before", "checkout", func(_ *testing.T, _ *Store, _ *Principal, r *Request) { r.WorktreeID = "dev:2" }},
		{"another root", "checkout", func(_ *testing.T, _ *Store, _ *Principal, r *Request) {
			r.WorktreeID, r.RootCommit = "", "another-root"
		}},
		{"checkout without a key", "checkout", func(t *testing.T, s *Store, _ *Principal, _ *Request) {
			shellExec(t, s, "DELETE FROM WorktreeIdentity")
		}},
		{"replaced checkout", "checkout", func(t *testing.T, s *Store, _ *Principal, _ *Request) {
			shellExec(t, s, "UPDATE Execution SET worktree_key='earlier'")
		}},
		{"known checkout of another session", "other_checkout", func(t *testing.T, s *Store, p *Principal, r *Request) {
			r.Cwd, r.Worktree, r.WorktreeID = "/linked", "/linked", "dev:2"
			peer := *r
			peer.SessionID, peer.Generation, peer.ClientPID = "peer", 0, 21
			machineTestCall(t, s, *p, "sessions", peer)
		}},
		{"shared checkout", "shared", func(t *testing.T, s *Store, p *Principal, r *Request) {
			peer := *r
			peer.SessionID, peer.Generation, peer.ClientPID = "peer", 0, 21
			machineTestCall(t, s, *p, "sessions", peer)
		}},
		{"no baseline", "baseline", func(t *testing.T, s *Store, _ *Principal, _ *Request) {
			shellExec(t, s, "DELETE FROM ShellSnapshot WHERE execution_id="+own)
		}},
		{"reduced baseline", "baseline", func(t *testing.T, s *Store, p *Principal, r *Request) {
			reduced := *r
			reduced.Scope = &ShellScope{Mode: "dirty"}
			machineTestCall(t, s, *p, "reconcile_scoped", reduced)
		}},
		{"changed status", "status", func(_ *testing.T, _ *Store, _ *Principal, r *Request) {
			r.Status = map[string]string{"a.go": " M"}
		}},
		{"unusable path", "path", func(t *testing.T, s *Store, _ *Principal, r *Request) {
			r.Status = map[string]string{"../old-path": " M"}
			shellExec(t, s, `UPDATE ShellSnapshot SET status_json='{"../old-path":" M"}' WHERE execution_id=`+own)
		}},
		{"unreadable baseline", "read_error", func(t *testing.T, s *Store, _ *Principal, _ *Request) {
			shellExec(t, s, "UPDATE ShellSnapshot SET status_json='{' WHERE execution_id="+own)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, p, req := shellReadFixture(t)
			tc.change(t, s, &p, &req)
			requireShellRead(t, s, p, req, tc.want)
		})
	}
}

func TestShellReadsCountEachReconcileOnceInAFixedOrder(t *testing.T) {
	s, _, p, req := shellReadFixture(t)
	requireShellReads(t, s, "request") // The fixture's first registration.
	if got := s.DrainShellReads(); got != nil {
		t.Fatalf("an interval without a reconcile returned %v", got)
	}
	for range 2 {
		machineTestCall(t, s, p, "reconcile", req)
	}
	req.Status = map[string]string{"private.go": " M"}
	machineTestCall(t, s, p, "reconcile", req)
	want := []ShellReadCount{{"hit", 2}, {"request", 0}, {"credential", 0}, {"no_session", 0}, {"identity", 0},
		{"lease", 0}, {"stale", 0}, {"checkout", 0}, {"other_checkout", 0}, {"shared", 0}, {"claim", 0},
		{"baseline", 0}, {"status", 1}, {"path", 0}, {"expiry", 0}, {"read_error", 0}}
	if got := s.DrainShellReads(); !slices.Equal(got, want) {
		t.Fatalf("drained %v, want %v", got, want)
	}
	if got := s.DrainShellReads(); got != nil {
		t.Fatalf("a drained interval was returned again: %v", got)
	}
}

// shellClaims are the branches of the live claims, by path. An unknown one is NULL.
func shellClaims(t *testing.T, s *Store) map[string]string {
	t.Helper()
	rows, err := s.db.Query("SELECT path,COALESCE(branch,'NULL') FROM Claim WHERE revoked_ms IS NULL")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	claims := map[string]string{}
	for rows.Next() {
		var path, branch string
		if err := rows.Scan(&path, &branch); err != nil {
			t.Fatal(err)
		}
		claims[path] = branch
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return claims
}

// A session registered in another checkout can hold an automatic claim in this
// one. The checkout is not shared, so only the claim sends the call to the writer.
func TestUnchangedShellLeavesAnotherSessionsClaimBranchToTheWriter(t *testing.T) {
	for _, tc := range []struct {
		name, claimed, worktreeID, want string
	}{
		{"same checkout key", "dev:1", "dev:1", "main"},
		// Without an ID the path alone matches, also a claim that an earlier
		// checkout left there, and the writer makes its branch unknown.
		{"path of a request without an ID", "dev:9", "", "NULL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, p, req := shellReadFixture(t)
			peer := req
			peer.SessionID, peer.Generation, peer.ClientPID = "peer", 0, 21
			peer.Cwd, peer.Worktree, peer.WorktreeID = "/linked", "/linked", "dev:2"
			registered := machineTestCall(t, s, p, "sessions", peer)
			held := Request{ExecutionID: registered["execution_id"].(string), Generation: number(registered["generation"])}
			req.WorktreeID = tc.worktreeID
			requireShellRead(t, s, p, req, "hit")

			group := wtGroup("/repo", tc.claimed, "topic", "a.go")
			group.RemoteURL = req.RemoteURL
			machineTestCall(t, s, p, "touch_files", filesTouch(held, "edit", group))
			if got := shellClaims(t, s); !maps.Equal(got, map[string]string{"a.go": "topic"}) {
				t.Fatalf("the peer's claim is %v", got)
			}
			requireShellRead(t, s, p, req, "claim")
			machineTestCall(t, s, p, "reconcile", req)
			if got := shellClaims(t, s); !maps.Equal(got, map[string]string{"a.go": tc.want}) {
				t.Fatalf("the writer left the claim as %v, want branch %q", got, tc.want)
			}
			requireShellRead(t, s, p, req, "hit")
		})
	}
}

func TestUnchangedShellLeavesAClaimOfAnEarlierEpochToTheWriter(t *testing.T) {
	s, _, p, req := shellReadFixture(t)
	req.Kind, req.Status = "after", map[string]string{"a.go": " M"}
	machineTestCall(t, s, p, "reconcile", req)
	requireShellRead(t, s, p, req, "hit")
	shellExec(t, s, "UPDATE Claim SET boot_epoch=boot_epoch-1 WHERE path='a.go'")
	requireShellRead(t, s, p, req, "claim")
	machineTestCall(t, s, p, "reconcile", req)
	var current, earlier int
	if err := s.db.QueryRow("SELECT SUM(boot_epoch=?1),SUM(boot_epoch<>?1) FROM Claim WHERE path='a.go' AND revoked_ms IS NULL",
		s.epoch).Scan(&current, &earlier); err != nil || current != 1 || earlier != 0 {
		t.Fatalf("the writer left %d claims of this epoch and %d earlier ones: %v", current, earlier, err)
	}
	requireShellRead(t, s, p, req, "hit")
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
	for _, tc := range []struct{ name, update, want string }{
		{"hook sighting exactly five seconds old", "hook_seen_ms=hook_seen_ms-5000", "stale"},
		{"session sighting exactly five seconds old", "last_seen_ms=last_seen_ms-5000", "stale"},
		{"future hook sighting", "hook_seen_ms=hook_seen_ms+1", "stale"},
		{"future session sighting", "last_seen_ms=last_seen_ms+1", "stale"},
		{"future monotonic renewal", "lease_renewed_tick_ms=lease_renewed_tick_ms+1", "stale"},
		{"zero renewal", "lease_renewed_tick_ms=0", "stale"},
		{"only half of the ordinary lease left", "deadline_tick_ms=lease_renewed_tick_ms+450000", "lease"},
		{"only half of the heartbeat lease left", "heartbeat_mode=1,deadline_tick_ms=lease_renewed_tick_ms+30000", "lease"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, p, req := shellReadFixture(t)
			shellExec(t, s, "UPDATE Execution SET "+tc.update+" WHERE session_id='shell'")
			requireShellRead(t, s, p, req, tc.want)
		})
	}
}

func TestUnchangedShellReadsNewAttentionAndLeavesExpiryToTheWriter(t *testing.T) {
	s, clock, p, req := shellReadFixture(t)
	actor, _ := session(t, s, 2)
	var name string
	if err := s.db.QueryRow(`SELECT a.name FROM Agent a JOIN Execution e ON a.id=e.agent_id
 WHERE e.session_id='shell'`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	call(t, s, "messages", Request{ExecutionID: actor.ExecutionID, Generation: actor.Generation,
		Key: "new-mail", To: []string{name}, Body: "current mail"})
	read := requireShellRead(t, s, p, req, "hit")
	if read["attention"].(map[string]any)["unread"] != 1 {
		t.Fatalf("read missed pending mail: %#v", read)
	}
	claim := call(t, s, "claim", claimRequest(actor, "expiring", "file.go", "exact"))
	fence := number(claim["fence"])
	if _, err := s.db.Exec("UPDATE Claim SET expires_ms=? WHERE fence=?", clock.Now().UnixMilli(), fence); err != nil {
		t.Fatal(err)
	}
	requireShellRead(t, s, p, req, "expiry")
	machineTestCall(t, s, p, "reconcile", req)
	var revoked bool
	if err := s.db.QueryRow("SELECT revoked_ms IS NOT NULL FROM Claim WHERE fence=?", fence).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("writer did not revoke the expired claim: %v, %v", revoked, err)
	}
}

// The Execution keeps the branch of its registration. A session that switched
// must still be read, and the writer must have nothing to add.
func TestUnchangedShellIsReadOnABranchOtherThanTheRegisteredOne(t *testing.T) {
	s, _, p, req := shellReadFixture(t)
	req.Kind, req.Branch = "after", "topic"
	read := requireShellRead(t, s, p, req, "hit")
	before := durableShellState(t, s)
	writer := call(t, s, "reconcile", req)
	if !reflect.DeepEqual(read, writer) {
		t.Fatalf("read reply differs from writer:\nread: %#v\nwrite: %#v", read, writer)
	}
	if after := durableShellState(t, s); !reflect.DeepEqual(after, before) {
		t.Fatalf("the writer changed more than timings:\nbefore: %v\nafter: %v", before, after)
	}
	var registered string
	if err := s.db.QueryRow("SELECT branch FROM Execution WHERE session_id='shell'").Scan(&registered); err != nil || registered != "main" {
		t.Fatalf("registered branch %q, %v", registered, err)
	}
	requireShellRead(t, s, p, req, "hit")
}

func TestUnchangedShellFallsBackWhenBranchOrCredentialChanges(t *testing.T) {
	s, _, p, req := shellReadFixture(t)
	ctx := WithAuthorization(t.Context(), p)
	req.Kind = "after"
	req.Status = map[string]string{"a.go": " M"}
	machineTestCall(t, s, p, "reconcile", req)
	req.Branch = "changed"
	requireShellRead(t, s, p, req, "claim")
	machineTestCall(t, s, p, "reconcile", req)
	var branch string
	if err := s.db.QueryRow("SELECT branch FROM Claim WHERE origin='auto' AND path='a.go'").Scan(&branch); err != nil || branch != req.Branch {
		t.Fatalf("writer did not update the automatic claim branch: %q, %v", branch, err)
	}
	requireShellRead(t, s, p, req, "hit")
	if _, err := s.RevokeToken(t.Context(), "shell-desk"); err != nil {
		t.Fatal(err)
	}
	requireShellRead(t, s, p, req, "credential")
	_, err := s.Call(ctx, "reconcile", req)
	machineTestError(t, err, "unauthorized", "")
}

func TestUnchangedShellReadStorageFailuresFallBackToTheWriter(t *testing.T) {
	s, clock, p, req := shellReadFixture(t)
	req.Kind = "after"
	ctx := WithAuthorization(t.Context(), p)
	var file string
	if err := s.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&file); err != nil {
		t.Fatal(err)
	}
	fault := &storageFault{}
	reader, err := openSQLite(registerFaultDriver(fault), readOnlyDSN(file), 4, "PRAGMA query_only=ON")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.readDB.Close(); err != nil {
		t.Fatal(err)
	}
	s.readDB = reader
	fault.count, fault.trace = 0, nil
	if _, ok := s.readUnchangedShell(ctx, req); !ok {
		t.Fatal("expected the healthy reader to answer before injecting faults")
	}
	trace := fault.trace
	s.DrainShellReads()
	for i, operation := range trace {
		clock.advance(time.Millisecond)
		fault.at, fault.count, fault.trace = i+1, 0, nil
		out, err := s.Call(ctx, "reconcile", req)
		if err != nil {
			t.Fatalf("read step %d (%s) prevented the writer from replying: %v", i+1, operation, err)
		}
		requireShellReads(t, s, "read_error")
		var renewed int64
		if err := s.db.QueryRow("SELECT lease_renewed_tick_ms FROM Execution WHERE session_id='shell'").Scan(&renewed); err != nil || renewed != clock.Tick() {
			t.Fatalf("read step %d (%s) did not renew through the writer: %d, %v", i+1, operation, renewed, err)
		}
		policy, _ := out["case_policy"].(string)
		if number(out["session"].(map[string]any)["lease_ms"]) != 900000 || policy == "" || out["claim_auto_scope"] != "repository" {
			t.Fatalf("read step %d (%s) lost fields in the writer reply: %#v", i+1, operation, out)
		}
	}
}

func TestUnchangedShellUsesCurrentMemberRightsAndDoesNotLearnAnUnwritableCheckout(t *testing.T) {
	s, clock, p, req := shellReadFixture(t)
	ctx := WithAuthorization(t.Context(), p)
	member := newSessionAccount(t, s, "shell-reader", "member")
	if _, err := s.db.Exec("UPDATE HostToken SET owner_account_id=? WHERE name='shell-desk'", member.ID); err != nil {
		t.Fatal(err)
	}
	s.DrainShellReads()
	_, err := s.Call(ctx, "reconcile", req)
	machineTestError(t, err, "forbidden", "")
	requireShellReads(t, s, "credential")
	if _, err := s.db.Exec(`INSERT INTO ConsoleRepositoryAccess(account_id,repository_id,mode)
 SELECT ?,repository_id,'rw' FROM Execution WHERE session_id='shell'`, member.ID); err != nil {
		t.Fatal(err)
	}
	req.Cwd, req.Worktree, req.CommonDir = "/foreign", "/foreign", "/foreign/.git"
	req.WorktreeID, req.RemoteURL, req.RootCommit = "dev:2", "https://example.com/team/foreign.git", "foreign-root"
	clock.advance(time.Millisecond)
	machineTestCall(t, s, p, "reconcile", req)
	requireShellReads(t, s, "checkout")
	var learned bool
	var renewed int64
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM WorktreeAlias WHERE host_id='desk' AND worktree_id='dev:2'),
 lease_renewed_tick_ms FROM Execution WHERE session_id='shell'`).Scan(&learned, &renewed); err != nil || learned || renewed != clock.Tick() {
		t.Fatalf("foreign checkout was learned or the writer did not renew: learned=%v, renewal=%d, error=%v", learned, renewed, err)
	}
}

func TestUnchangedShellLeavesCheckoutLearningAndRootConflictsToTheWriter(t *testing.T) {
	s, clock, p, req := shellReadFixture(t)
	ctx := WithAuthorization(t.Context(), p)
	wrongRoot := req
	wrongRoot.WorktreeID = ""
	wrongRoot.RootCommit = "another-root"
	_, err := s.Call(ctx, "reconcile", wrongRoot)
	machineTestError(t, err, "conflict", "")

	req.WorktreeID = "dev:2"
	clock.advance(time.Millisecond)
	machineTestCall(t, s, p, "reconcile", req)
	var learned bool
	var renewed int64
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM WorktreeAlias WHERE host_id='desk' AND worktree_id='dev:2'),
 lease_renewed_tick_ms FROM Execution WHERE session_id='shell'`).Scan(&learned, &renewed); err != nil || !learned || renewed != clock.Tick() {
		t.Fatalf("new checkout was not learned by the writer: learned=%v, renewal=%d, error=%v", learned, renewed, err)
	}
}

func TestUnchangedShellKeepsLegacyRemoteCleaningAndPathReports(t *testing.T) {
	s, clock, p, req := shellReadFixture(t)
	req.RemoteURL = "https://synthetic-user:synthetic-secret@example.com/team/project.git"
	clock.advance(time.Millisecond)
	reply := machineTestCall(t, s, p, "reconcile", req)
	var rawAlias bool
	var renewed int64
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM WorktreeAlias WHERE remote_url LIKE '%synthetic-secret%'),
 lease_renewed_tick_ms FROM Execution WHERE session_id='shell'`).Scan(&rawAlias, &renewed); err != nil || rawAlias || renewed != clock.Tick() || reply["message"] != "" {
		t.Fatalf("legacy remote did not use the normal writer and cleaning: raw=%v, renewal=%d, error=%v", rawAlias, renewed, err)
	}

	req.RemoteURL = "https://example.com/team/project.git"
	req.Status = map[string]string{"../old-path": " M"}
	if _, err := s.db.Exec(`UPDATE ShellSnapshot SET status_json='{"../old-path":" M"}'
 WHERE execution_id=(SELECT id FROM Execution WHERE session_id='shell')`); err != nil {
		t.Fatal(err)
	}
	reply = machineTestCall(t, s, p, "reconcile", req)
	if paths := reply["unchecked_paths"]; !reflect.DeepEqual(paths, []string{"../old-path"}) {
		t.Fatalf("legacy invalid pathname went unreported: %#v", reply)
	}
}

func TestUnchangedShellLeavesStagedScopeAndSharedCheckoutChangesToTheWriter(t *testing.T) {
	s, clock, p, req := shellReadFixture(t)
	req.Kind, req.StagedVerified = "after", true
	clock.advance(time.Millisecond)
	reply := machineTestCall(t, s, p, "reconcile", req)
	if got := number(reply["session"].(map[string]any)["lease_ms"]); got != 900000 {
		t.Fatalf("staged evidence was not processed by the writer: lease=%d", got)
	}

	req.Kind, req.StagedVerified = "before", false
	req.Scope = &ShellScope{Mode: "dirty", Submodules: []string{"dependency"}}
	machineTestCall(t, s, p, "reconcile_scoped", req)
	req.Scope = nil
	clock.advance(time.Millisecond)
	reply = machineTestCall(t, s, p, "reconcile", req)
	if got := number(reply["session"].(map[string]any)["lease_ms"]); got != 900000 {
		t.Fatalf("switching from a reduced baseline skipped the writer: lease=%d", got)
	}

	peer := req
	peer.SessionID, peer.Generation, peer.ClientPID = "peer", 0, 21
	machineTestCall(t, s, p, "sessions", peer)
	machineTestCall(t, s, p, "reconcile", req)
	var baseline bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ShellSnapshot
 WHERE execution_id=(SELECT id FROM Execution WHERE session_id='shell'))`).Scan(&baseline); err != nil || baseline {
		t.Fatalf("shared checkout retained its previous baseline: %v, %v", baseline, err)
	}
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
