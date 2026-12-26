package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// statementPages counts how many main-database B-tree pages (cache hits + misses) the SELECT/WITH
// statements touch when replayed on a single warmed connection.
func statementPages(t *testing.T, db *sql.DB, statements []sqlStatementRecord) int {
	t.Helper()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	pages := func() (n int) {
		if err := conn.Raw(func(driver any) error {
			for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
				count, _, err := driver.(sqlite.DBStatus).Status(op, false)
				if err != nil {
					return err
				}
				n += count
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := pages()
	for _, st := range statements {
		trimmed := strings.TrimSpace(st.SQL)
		if !strings.HasPrefix(trimmed, "SELECT") && !strings.HasPrefix(trimmed, "WITH") {
			continue
		}
		// Only main-database queries count; private :memory: SearchBatch queries do not exist on db.
		if strings.Contains(trimmed, "SearchBatch") {
			continue
		}
		if strings.Contains(trimmed, "MessageSearch") {
			t.Fatalf("agent search touched shared MessageSearch index: %s", trimmed)
		}
		rows, err := conn.QueryContext(t.Context(), st.SQL, st.Args...)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
		}
		if err = rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return pages() - before
}

func TestAgentSearchWorkDoesNotDependOnHiddenMail(t *testing.T) {
	tr := &sqlTracer{}
	path := t.TempDir() + "/hidden-agent-search.db"
	clock := newSyncFakeClock(time.Unix(1800000000, 0))
	s, err := openDatabase(path, clock, registerTraceDriver(tr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	register := func(host, sess, worktree, remote string) (Request, map[string]any) {
		out := call(t, s, "sessions", Request{
			Client: "claude", Host: host, SessionID: sess,
			Cwd: worktree, Worktree: worktree, RemoteURL: remote, RootCommit: remote, Source: "hook",
		})
		return Request{ExecutionID: out["execution_id"].(string), Generation: out["generation"].(int64)}, out
	}

	searcher, searcherOut := register("home", "a", "/src/shared-a", "https://github.com/team/shared.git")
	peerB, peerBOut := register("home", "b", "/src/shared-b", "https://github.com/team/shared.git")
	_, peerCOut := register("home", "c", "/src/shared-c", "https://github.com/team/shared.git")
	secretSender, _ := register("secret", "sec", "/src/secret", "https://github.com/team/secret.git")

	nameOf := func(out map[string]any) string { return out["agent"].(map[string]any)["name"].(string) }

	// Seed 3 visible messages for searcher in a shared thread.
	var sharedThread string
	for i := range 3 {
		sent := historySend(t, s, searcher, nameOf(peerBOut), fmt.Sprint("vis-", i), sharedThread, "visible subject", "visibleword payload")
		if sharedThread == "" {
			sharedThread = sent["thread_id"].(string)
		}
		clock.advance(time.Millisecond)
	}
	// Seed 250 hidden messages between sibling agents in the SAME repository.
	for i := range 250 {
		historySend(t, s, peerB, nameOf(peerCOut), fmt.Sprint("repo-hid-", i), "", "sibling subject", fmt.Sprint("samereposecret ", i))
		clock.advance(time.Millisecond)
	}
	// Seed 250 hidden replies between sibling agents inside the SAME thread.
	for i := range 250 {
		historySend(t, s, peerB, nameOf(peerCOut), fmt.Sprint("thr-hid-", i), sharedThread, "hidden reply", fmt.Sprint("hiddenreplysecret ", i))
		clock.advance(time.Millisecond)
	}
	// Seed 250 cross-repository messages to searcher from a repository ungranted to searcher's member host token (ADR 051).
	for i := range 250 {
		if i > 0 && i%100 == 0 {
			clock.advance(time.Minute)
		}
		historySend(t, s, secretSender, nameOf(searcherOut), fmt.Sprint("xrepo-", i), "", "secret repo mail", fmt.Sprint("ungrantedreposecret ", i))
		clock.advance(time.Millisecond)
	}

	member := newSessionAccount(t, s, "alice", "member")
	grantNamed(t, s, member, searcherOut["repository_id"].(string), "rw")
	memberPrincipal := personalToken(t, s, member, "alice-home", "home")

	replay, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = replay.Close() }()
	replay.SetMaxOpenConns(1)
	if _, err = replay.Exec("SELECT COUNT(*) FROM sqlite_schema"); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []struct {
		name string
		run  func(q string) map[string]any
	}{
		{
			name: "history",
			run: func(q string) map[string]any {
				req := searcher
				req.Q = q
				out, err := s.CallAuthorized(t.Context(), memberPrincipal, "history", req)
				if err != nil {
					t.Fatal(err)
				}
				return out
			},
		},
		{
			name: "thread",
			run: func(q string) map[string]any {
				req := searcher
				req.Key, req.Q = sharedThread, q
				out, err := s.CallAuthorized(t.Context(), memberPrincipal, "thread", req)
				if err != nil {
					t.Fatal(err)
				}
				return out
			},
		},
	} {
		t.Run(mode.name, func(t *testing.T) {
			pagesByQuery := map[string]int{}
			for _, q := range []string{"nowhereword", "samereposecret", "hiddenreplysecret", "ungrantedreposecret", "visibleword"} {
				tr.reset(true)
				out := mode.run(q)
				stmts := tr.snapshot()
				tr.reset(false)
				got := len(out["messages"].([]map[string]any))
				if q == "visibleword" && got != 3 {
					t.Fatalf("visibleword returned %d, want 3", got)
				}
				if q != "visibleword" && got != 0 {
					t.Fatalf("hidden query %q leaked %d results", q, got)
				}
				pagesByQuery[q] = statementPages(t, replay, stmts)
			}
			want := pagesByQuery["nowhereword"]
			for _, hiddenQ := range []string{"samereposecret", "hiddenreplysecret", "ungrantedreposecret"} {
				if pagesByQuery[hiddenQ] != want {
					t.Fatalf("%s: hidden query %q read %d DB pages, want %d (same as absent word)", mode.name, hiddenQ, pagesByQuery[hiddenQ], want)
				}
			}
		})
	}
}

func TestAgentSearchMatchesSharedFTS5IncludingInvalidUTF8AndNUL(t *testing.T) {
	s, clock, _ := testStore(t)
	a, ar := session(t, s, 1)
	b, br := session(t, s, 2)
	_, cr := session(t, s, 3)
	nameB := br["agent"].(map[string]any)["name"].(string)
	nameC := cr["agent"].(map[string]any)["name"].(string)

	// Malformed search (embedded NUL) must return bad_request even when the agent has ZERO messages.
	emptyReq := a
	emptyReq.Q = "\x00"
	expectError(t, s, "history", emptyReq, "bad_request")
	// Empty mailbox with a valid query returns empty messages and empty next.
	emptyReq.Q = "anything"
	if out := call(t, s, "history", emptyReq); len(out["messages"].([]map[string]any)) != 0 || out["next"] != "" {
		t.Fatalf("empty mailbox search: %+v", out)
	}

	samples := []struct {
		subject, body string
	}{
		{"plain title", "alpha beta gamma"},
		{"\xff\xfe invalidlead", "broken\x80 midtoken omega"},
		{"valid \xc3\x28 two-byte", "żółć αβγ 東京 release"},
		{"nulhead\x00afterhead", "beforenul\x00afternul"},
		{"ADR:048-slice3", `quoted "phrase" and *stars*`},
		{"   ", ""},
	}
	for i, sm := range samples {
		historySend(t, s, a, nameB, fmt.Sprint("vis-", i), "", sm.subject, sm.body)
		// Also insert hidden distractions with identical and distinct tokens between B and C.
		historySend(t, s, b, nameC, fmt.Sprint("hid-", i), "", sm.subject+" hiddenonly", sm.body+" hiddenonly")
		clock.advance(time.Millisecond)
	}

	agentID := ar["agent"].(map[string]any)["id"].(string)

	for _, q := range []string{
		"alpha", "alpha gamma", "invalidlead", "broken", "midtoken", "omega",
		"two-byte", "żółć", "東京", "nulhead", "afterhead", "beforenul", "afternul",
		"ADR:048", "phrase", "*", `"`, "hiddenonly", "absent", " \t\n ",
	} {
		req := a
		req.Q = q
		req.Limit = 100
		gotItems := call(t, s, "history", req)["messages"].([]map[string]any)
		got := make([]string, 0, len(gotItems))
		for _, item := range gotItems {
			got = append(got, item["message_id"].(string))
		}

		// Reference: shared MessageSearch filtered to agentID's visible mail.
		var want []string
		match := literalMatch(q)
		var rows *sql.Rows
		var err error
		if match == "" {
			rows, err = s.db.Query(`SELECT m.id FROM Message m JOIN Execution x ON x.id=m.sender_execution_id WHERE x.agent_id=? OR EXISTS (SELECT 1 FROM Delivery d WHERE d.message_id=m.id AND d.recipient_agent_id=?) ORDER BY m.created_ms DESC,m.id DESC`, agentID, agentID)
		} else {
			rows, err = s.db.Query(`SELECT m.id FROM Message m JOIN Execution x ON x.id=m.sender_execution_id WHERE (x.agent_id=? OR EXISTS (SELECT 1 FROM Delivery d WHERE d.message_id=m.id AND d.recipient_agent_id=?)) AND m.rowid IN (SELECT rowid FROM MessageSearch WHERE MessageSearch MATCH ?) ORDER BY m.created_ms DESC,m.id DESC`, agentID, agentID, match)
		}
		if err != nil {
			t.Fatalf("reference query %q: %v", q, err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			want = append(want, id)
		}
		_ = rows.Close()
		if !slices.Equal(got, want) {
			t.Fatalf("query %q: got %v, want %v (reference FTS5)", q, got, want)
		}
	}
}

func TestAgentSearchBoundedBatchesEmptyPagesWriterFreedomAndConcurrency(t *testing.T) {
	t.Run("default_1000_message_bound_returns_empty_first_page_with_next", func(t *testing.T) {
		s, clock, _ := testStore(t)
		a, _ := session(t, s, 1)
		_, br := session(t, s, 2)
		to := br["agent"].(map[string]any)["name"].(string)

		// Oldest 4 messages match "ancient"; newer 1,000 messages do not.
		var want []string
		for i := range 4 {
			sent := historySend(t, s, a, to, fmt.Sprint("old-", i), "", "old", "ancient match")
			want = append(want, sent["message_id"].(string))
			clock.advance(time.Millisecond)
		}
		slices.Reverse(want)
		for i := range defaultAgentSearchMaxMessages {
			historySend(t, s, a, to, fmt.Sprint("new-", i), "", "recent", "noise")
			clock.advance(time.Millisecond)
		}

		req := a
		req.Q = "ancient"
		first := call(t, s, "history", req)
		if msgs := first["messages"].([]map[string]any); len(msgs) != 0 {
			t.Fatalf("expected empty first page across 1,000 newest noise messages, got %d", len(msgs))
		}
		if first["next"] == "" {
			t.Fatal("expected non-empty next cursor when stopping at 1,000-message batch limit")
		}

		req.Before = first["next"].(string)
		second := call(t, s, "history", req)
		if second["next"] != "" {
			t.Fatalf("expected empty next on final batch, got %q", second["next"])
		}
		var got []string
		for _, item := range second["messages"].([]map[string]any) {
			got = append(got, item["message_id"].(string))
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("second batch returned %v, want %v", got, want)
		}
	})

	t.Run("byte_bound_and_page_limit_overflow_lose_and_repeat_nothing", func(t *testing.T) {
		s, clock, _ := testStore(t)
		s.agentSearchBatchMessages = 50
		s.agentSearchBatchBytes = 180 // ~3 messages per byte-bounded batch
		a, _ := session(t, s, 1)
		_, br := session(t, s, 2)
		to := br["agent"].(map[string]any)["name"].(string)

		var want []string
		for i := range 14 {
			body := strings.Repeat("x", 60)
			if i%3 == 0 || i == 1 || i == 2 {
				body += " target"
			}
			sent := historySend(t, s, a, to, fmt.Sprint("m-", i), "", "subj", body)
			if strings.Contains(body, "target") {
				want = append(want, sent["message_id"].(string))
			}
			clock.advance(time.Millisecond)
		}
		slices.Reverse(want)

		// Limit=2 forces pageOverflowed inside batches with 3 matches AND empty/partial batches elsewhere.
		req := a
		req.Q = "target"
		req.Limit = 2
		var got []string
		steps := 0
		for {
			steps++
			if steps > 20 {
				t.Fatal("pagination did not terminate")
			}
			page := call(t, s, "history", req)
			for _, item := range page["messages"].([]map[string]any) {
				got = append(got, item["message_id"].(string))
			}
			req.Before = page["next"].(string)
			if req.Before == "" {
				break
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("byte-bounded pagination got %v, want %v", got, want)
		}
	})

	t.Run("does_not_hold_writer_lock_and_enforces_2_global_1_per_agent_concurrency", func(t *testing.T) {
		tr := &sqlTracer{}
		path := t.TempDir() + "/concurrency.db"
		s, err := openDatabase(path, newSyncFakeClock(time.Unix(1800000000, 0)), registerTraceDriver(tr))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()

		a1, _ := session(t, s, 1)
		a2, a2Out := session(t, s, 2)
		a3, _ := session(t, s, 3)
		a4, _ := session(t, s, 4)
		to2 := a2Out["agent"].(map[string]any)["name"].(string)
		historySend(t, s, a1, to2, "m1", "", "hello", "needle")
		historySend(t, s, a3, to2, "m3", "", "hello", "needle")
		historySend(t, s, a4, to2, "m4", "", "hello", "needle")

		entered := make(chan struct{}, 4)
		releaseRead := make(chan struct{})
		var releaseOnce sync.Once
		var hookMu sync.Mutex
		hookArmed := true
		unblockReaders := func() {
			hookMu.Lock()
			hookArmed = false
			hookMu.Unlock()
			releaseOnce.Do(func() { close(releaseRead) })
		}
		defer unblockReaders()
		tr.setQueryHook(func(q string) {
			if !strings.Contains(q, "SELECT m.id,m.thread_id") {
				return
			}
			hookMu.Lock()
			armed := hookArmed
			hookMu.Unlock()
			if !armed {
				return
			}
			entered <- struct{}{}
			<-releaseRead
		})

		// Launch Agent 1's first search and wait until it is inside readDB (outside Store.mu).
		errCh1 := make(chan error, 1)
		go func() {
			r := a1
			r.Q = "needle"
			_, err := s.Call(t.Context(), "history", r)
			errCh1 <- err
		}()
		<-entered

		// 1. Writer freedom: sending mail and heartbeating must succeed immediately while Agent 1's search is paused.
		writeDone := make(chan error, 1)
		go func() {
			hb := a1
			hb.Source = "shim"
			_, err := s.Call(t.Context(), "heartbeat", hb)
			writeDone <- err
		}()
		select {
		case err := <-writeDone:
			if err != nil {
				t.Fatalf("heartbeat failed while search held read snapshot: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("writer operation blocked on active agent search")
		}

		// 2. Per-agent cap (1 per agent): a second search by Agent 1 waits until its deadline even though only 1 global search is running.
		shortCtx, cancelShort := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancelShort()
		r1Dup := a1
		r1Dup.Q = "needle"
		if _, err := s.Call(shortCtx, "history", r1Dup); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected second search on same agent to time out with DeadlineExceeded, got %v", err)
		}

		// 3. Global cap (2 across the hub): Agent 2 enters the second slot, while Agent 3 and Agent 4 both wait.
		errCh2 := make(chan error, 1)
		go func() {
			r := a2
			r.Q = "needle"
			_, err := s.Call(t.Context(), "history", r)
			errCh2 <- err
		}()
		<-entered

		// Queue Agent 3 (will wait and succeed after release) and Agent 4 (will time out, exercising shared wake channel).
		errCh3 := make(chan error, 1)
		go func() {
			r := a3
			r.Q = "needle"
			_, err := s.Call(t.Context(), "history", r)
			errCh3 <- err
		}()
		time.Sleep(15 * time.Millisecond)

		shortCtx4, cancelShort4 := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancelShort4()
		r4 := a4
		r4.Q = "needle"
		if _, err := s.Call(shortCtx4, "history", r4); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected third concurrent agent search to time out with DeadlineExceeded, got %v", err)
		}

		// Disarm hook and release active readers; Agent 1, Agent 2, and queued Agent 3 must all complete cleanly.
		unblockReaders()

		for i, ch := range []chan error{errCh1, errCh2, errCh3} {
			if err := <-ch; err != nil {
				t.Fatalf("search %d failed: %v", i+1, err)
			}
		}
	})
}

func TestAgentSearchFullFaultInjectionAndSnapshotAuthorization(t *testing.T) {
	t.Run("every_step_across_write_tx_memory_fts_and_read_snapshot_propagates_storage_fault", func(t *testing.T) {
		s, _, file := testStore(t)
		member := newSessionAccount(t, s, "bob", "member")
		p := personalToken(t, s, member, "bob-home", "home")

		regA := call(t, s, "sessions", Request{Client: "claude", Host: "home", SessionID: "fa", Cwd: "/repo/fa", Worktree: "/repo/fa", RemoteURL: "https://example.com/team/fa.git", RootCommit: "root", Source: "hook"})
		regB := call(t, s, "sessions", Request{Client: "claude", Host: "home", SessionID: "fb", Cwd: "/repo/fb", Worktree: "/repo/fb", RemoteURL: "https://example.com/team/fa.git", RootCommit: "root", Source: "hook"})
		grantNamed(t, s, member, regA["repository_id"].(string), "rw")

		a := Request{ExecutionID: regA["execution_id"].(string), Generation: regA["generation"].(int64)}
		nameB := regB["agent"].(map[string]any)["name"].(string)
		voteReq := a
		voteReq.Key, voteReq.To, voteReq.Subject, voteReq.Body, voteReq.Options = "v1", []string{nameB}, " searchable vote ", "needle body", []string{"yes", "no"}
		voted := call(t, s, "vote_open", voteReq)

		f := installFaultDriver(t, s, file)
		before := databaseState(t, s)

		for _, tc := range []struct {
			op  string
			req Request
		}{
			{"history", Request{ExecutionID: a.ExecutionID, Q: "needle"}},
			{"thread", Request{ExecutionID: a.ExecutionID, Key: voted["thread_id"].(string), Q: "needle"}},
		} {
			for step := 1; ; step++ {
				if step > 200 {
					t.Fatalf("%s did not finish within 200 driver steps", tc.op)
				}
				f.mu.Lock()
				f.count = 0
				f.at = step
				f.mu.Unlock()

				var use MachineUse
				ctx := WithMachineUse(t.Context(), &use)
				out, err := s.CallAuthorized(ctx, p, tc.op, tc.req)
				f.mu.Lock()
				f.at = 0
				f.mu.Unlock()

				if err == nil {
					msgs := out["messages"].([]map[string]any)
					if len(msgs) != 1 || msgs[0]["vote_id"] != voted["vote_id"] {
						t.Fatalf("%s succeeded at step %d with unexpected payload: %+v", tc.op, step, out)
					}
					break
				}
				if !errors.Is(err, errStorageFault) {
					t.Fatalf("%s step %d: expected errStorageFault, got %v", tc.op, step, err)
				}
				if after := databaseState(t, s); after != before {
					t.Fatalf("%s step %d mutated database state", tc.op, step)
				}
			}
		}
	})

	t.Run("revoking_token_before_read_snapshot_refuses_in_read_snapshot", func(t *testing.T) {
		tr := &sqlTracer{}
		path := t.TempDir() + "/revoke-mid-search.db"
		s, err := openDatabase(path, newSyncFakeClock(time.Unix(1800000000, 0)), registerTraceDriver(tr))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()

		p := machineTestPrincipal(t, s, "revocable", "host")
		reg := call(t, s, "sessions", Request{Client: "claude", Host: "host", SessionID: "rev-s", Cwd: "/repo/r", Worktree: "/repo/r", Source: "hook"})

		revoked := false
		tr.setQueryHook(func(q string) {
			if !revoked && strings.Contains(q, "SearchBatch") {
				revoked = true
				if _, err := s.RevokeToken(context.Background(), "revocable"); err != nil {
					t.Errorf("RevokeToken: %v", err)
				}
			}
		})
		_, err = s.CallAuthorized(t.Context(), p, "history", Request{ExecutionID: reg["execution_id"].(string), Q: "word"})
		var domainErr *Error
		if !errors.As(err, &domainErr) || domainErr.Code != "unauthorized" {
			t.Fatalf("expected unauthorized when token revoked between write check and read snapshot, got %v", err)
		}
	})
}
