package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRepositorySearchReadsRouteOnlyGrantedIndexes(t *testing.T) {
	f := newConnectorFixture(t)
	tokens := f.tokens(t, ConnectorScopeRead, 0)
	connectorPrincipal := ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource)

	sender, originInfo := session(t, f.s, 1)
	if originInfo["repository_id"].(string) != f.repo {
		t.Fatalf("fixture repository = %v, want %s", originInfo["repository_id"], f.repo)
	}
	_, emptyInfo := thirdReadRepository(t, f.s, "empty-granted")
	emptyRepo := emptyInfo["repository_id"].(string)
	grantNamed(t, f.s, f.account, emptyRepo, "ro")

	hiddenSender, hiddenInfo := thirdReadRepository(t, f.s, "hidden-indexed")
	hiddenRepo := hiddenInfo["repository_id"].(string)

	emptyOnlyAccount := newSessionAccount(t, f.s, "empty reader", "member")
	grantNamed(t, f.s, emptyOnlyAccount, emptyRepo, "ro")
	emptyOnlyPrincipal := issueTestSession(t, f.s, emptyOnlyAccount, 2)

	operatorAccount := newSessionAccount(t, f.s, "search operator", "operator")
	operatorPrincipal := issueTestSession(t, f.s, operatorAccount, 3)

	visibleMsg := call(t, f.s, "messages", sendTo(sender, "visible-cobalt", "cobalt visible note", agentName(originInfo), "human"))["message_id"].(string)
	call(t, f.s, "messages", sendTo(hiddenSender, "hidden-cobalt", "cobalt secret note", agentName(hiddenInfo)))
	hiddenIdx := buildReadyRepositorySearch(t, f.s, hiddenRepo)

	f.s.setRepositorySearchReads(true)

	// An empty granted repository needs no catalog entry or FTS table.
	for _, op := range []string{"ui_message_search", "ui_threads"} {
		out := accountRead(t, f.s, emptyOnlyPrincipal, op, Request{Q: "cobalt"})
		key := "results"
		if op == "ui_threads" {
			key = "threads"
		}
		if got := out[key].([]map[string]any); len(got) != 0 {
			t.Fatalf("%s on empty granted repo = %v, want empty", op, got)
		}
	}

	// A non-empty granted repository without a ready catalog fails with unavailable
	// for both browser and connector member reads, without falling back to MessageSearch.
	for _, p := range []Principal{f.person, connectorPrincipal} {
		for _, op := range []string{"ui_message_search", "ui_threads"} {
			_, err := f.s.CallAuthorized(t.Context(), p, op, Request{Q: "cobalt"})
			consoleError(t, err, "unavailable")
		}
	}

	// Operators continue to use the shared index even when repository reads are enabled.
	opRes := accountRead(t, f.s, operatorPrincipal, "ui_message_search", Request{Q: "cobalt"})["results"].([]map[string]any)
	if len(opRes) != 2 {
		t.Fatalf("operator results = %v, want both visible and hidden hits", opRes)
	}

	visibleIdx := buildReadyRepositorySearch(t, f.s, f.repo)
	visibleTable, _ := repositorySearchNames(visibleIdx)
	hiddenTable, _ := repositorySearchNames(hiddenIdx)

	tracer := traceConnectorReads(t, f)
	assertScopedTrace := func(p Principal, op string, req Request) map[string]any {
		t.Helper()
		tracer.reset(true)
		out, err := f.s.CallAuthorized(t.Context(), p, op, req)
		if err != nil {
			t.Fatalf("%s failed: %v", op, err)
		}
		stmts := tracer.snapshot()
		tracer.reset(false)
		var sawVisible bool
		for _, st := range stmts {
			if strings.Contains(st.SQL, "MessageSearch") {
				t.Fatalf("%s touched shared MessageSearch:\n%s", op, st.SQL)
			}
			if strings.Contains(st.SQL, hiddenTable) {
				t.Fatalf("%s opened ungranted index %s:\n%s", op, hiddenTable, st.SQL)
			}
			if strings.Contains(st.SQL, visibleTable) {
				sawVisible = true
			}
		}
		if !sawVisible {
			t.Fatalf("%s did not query %s", op, visibleTable)
		}
		return out
	}

	for _, actor := range []struct {
		browser bool
		p       Principal
	}{{true, f.person}, {false, connectorPrincipal}} {
		msgPage := assertScopedTrace(actor.p, "ui_message_search", Request{
			Q: "cobalt", RepositoryID: f.repo, Agent: agentName(originInfo),
		})
		gotMsgs := msgPage["results"].([]map[string]any)
		if len(gotMsgs) != 1 || gotMsgs[0]["message_id"] != visibleMsg {
			t.Fatalf("scoped message search = %v, want %s", gotMsgs, visibleMsg)
		}

		thReq := Request{Q: "cobalt", RepositoryID: f.repo, Agent: agentName(originInfo)}
		if actor.browser {
			thReq.Unread = true
		}
		thPage := assertScopedTrace(actor.p, "ui_threads", thReq)
		gotThreads := thPage["threads"].([]map[string]any)
		if len(gotThreads) != 1 || gotThreads[0]["id"] != visibleMsg {
			t.Fatalf("scoped thread search = %v, want %s", gotThreads, visibleMsg)
		}
	}

	// Zero-hit term still routes exclusively through the granted index.
	emptyHit := assertScopedTrace(f.person, "ui_message_search", Request{Q: "absenttermxyz"})
	if len(emptyHit["results"].([]map[string]any)) != 0 {
		t.Fatalf("absent term returned %v", emptyHit)
	}

	// A forged continuation cursor for an empty query still rejects as invalid message search.
	rawScope, _ := json.Marshal([]string{"console-message-search", emptyOnlyAccount.ID, "", "", ""})
	forgedRaw, _ := json.Marshal(historyCursor{Version: 1, Scope: sha256.Sum256(rawScope), At: 1, ID: "ms_1"})
	forged := base64.RawURLEncoding.EncodeToString(forgedRaw)
	_, err := f.s.CallConsole(t.Context(), emptyOnlyPrincipal, "ui_message_search", Request{Before: forged})
	consoleError(t, err, "bad_request")

	// A leftover FTS posting whose MessageScope row is no longer marked indexed never leaks.
	if _, err := f.s.db.Exec("UPDATE MessageScope SET search_indexed=0 WHERE repository_id=? AND message_id=?", f.repo, visibleMsg); err != nil {
		t.Fatal(err)
	}
	suppressed := assertScopedTrace(f.person, "ui_message_search", Request{Q: "cobalt"})
	if len(suppressed["results"].([]map[string]any)) != 0 {
		t.Fatalf("unindexed scope row leaked through FTS: %v", suppressed)
	}
	if _, err := f.s.db.Exec("UPDATE MessageScope SET search_indexed=1 WHERE repository_id=? AND message_id=?", f.repo, visibleMsg); err != nil {
		t.Fatal(err)
	}

	// After a restart before startup reconciliation, stale epoch marks the catalog unavailable.
	reopened := restart(t, f.s, f.file, f.clock)
	f.s = reopened
	reopened.setRepositorySearchReads(true)
	_, err = reopened.CallConsole(t.Context(), f.person, "ui_message_search", Request{Q: "cobalt"})
	consoleError(t, err, "unavailable")
}

func TestRepositorySearchReadsMergeChunksAndTrimLongSnippets(t *testing.T) {
	s, clock, _ := testStore(t)
	member := createTestConsoleAccount(t, s, "Many grants", "member")

	const totalRepos = repositorySearchQueryChunk + 2 // 18 repos -> 2 compound SQL chunks (16 + 2)
	senders := make([]Request, totalRepos)
	infos := make([]map[string]any, totalRepos)
	for i := range totalRepos {
		senders[i], infos[i] = thirdReadRepository(t, s, fmt.Sprintf("chunk-repo-%02d", i))
		giveReadGrant(t, s, member, infos[i]["repository_id"].(string), "ro")
	}

	longPrefix := strings.Repeat("word ", 120)
	for i := range totalRepos {
		to := []string{agentName(infos[i])}
		if i == 0 {
			// Cross-chunk shared message visible in repo 0 (chunk 1) and repo 17 (chunk 2).
			to = append(to, agentName(infos[totalRepos-1]))
		}
		sent := call(t, s, "messages", sendTo(senders[i], fmt.Sprintf("root-%02d", i), longPrefix+" sapphire "+fmt.Sprintf("item-%02d ", i)+longPrefix, to...))
		clock.advance(time.Millisecond)
		if i == 1 {
			// Second matching message in the same thread so threadMatches compares multiple hits,
			// followed by an even newer non-matching reply from the cross-repository recipient.
			reply := sendTo(senders[i], "second-hit", "sapphire newer thread hit", agentName(infos[totalRepos-1]))
			reply.ReplyTo = sent["message_id"].(string)
			replyOut := call(t, s, "messages", reply)
			clock.advance(time.Millisecond)
			lift := sendTo(senders[totalRepos-1], "non-matching-lift", "plain follow-up", agentName(infos[i]))
			lift.ReplyTo = replyOut["message_id"].(string)
			call(t, s, "messages", lift)
			clock.advance(time.Millisecond)
		}
	}
	for i := range totalRepos {
		buildReadyRepositorySearch(t, s, infos[i]["repository_id"].(string))
	}

	principal := readConsolePrincipal(t, s, member)
	collectAll := func(op string, limit int) []map[string]any {
		t.Helper()
		var all []map[string]any
		req := Request{Q: "sapphire", Limit: limit}
		key := "results"
		if op == "ui_threads" {
			key = "threads"
		}
		for {
			page := accountRead(t, s, principal, op, req)
			rows := page[key].([]map[string]any)
			all = append(all, rows...)
			next, _ := page["next"].(string)
			if next == "" {
				break
			}
			req.Before = next
		}
		return all
	}

	for _, op := range []string{"ui_message_search", "ui_threads"} {
		for _, limit := range []int{1, 3, 25} {
			s.setRepositorySearchReads(false)
			want := collectAll(op, limit)
			s.setRepositorySearchReads(true)
			got := collectAll(op, limit)
			wantRaw, _ := json.Marshal(want)
			gotRaw, _ := json.Marshal(got)
			if string(gotRaw) != string(wantRaw) {
				t.Fatalf("%s (limit=%d) mismatch:\ngot  %s\nwant %s", op, limit, gotRaw, wantRaw)
			}
		}
	}
}

// TestMemberReadsAndSearchesDoNotDependOnHiddenMail verifies ADR 048 Test 1 for
// a member browser session and a member connector:
//   - searching for a word that occurs only in hidden mail, or only in hidden
//     replies of a visible thread, reads the exact same database pages as a
//     word that occurs nowhere (with and without a participant filter);
//   - opening a visible thread with hundreds of hidden replies reads the exact
//     same database pages as opening a matching visible thread with none;
//   - filtering threads by an agent with hundreds of hidden messages and hidden
//     replies reads the exact same database pages as filtering by an agent with none.
func TestMemberReadsAndSearchesDoNotDependOnHiddenMail(t *testing.T) {
	f := newConnectorFixture(t)
	s, clock, path := f.s, f.clock, f.file
	tr := traceConnectorReads(t, f)

	visA, visAInfo := session(t, s, 1)
	visPeer1, visPeer1Info := session(t, s, 2)
	visPeer2, visPeer2Info := session(t, s, 3)
	_, visBInfo := thirdReadRepository(t, s, "vis-b")
	hidBusy, hidBusyInfo := thirdReadRepository(t, s, "hid-busy")
	hidQuietOut := call(t, s, "sessions", Request{
		Client: "claude", Host: "home", SessionID: "hid-quiet-sess",
		Cwd: "/work/hid-busy-2", Worktree: "/work/hid-busy-2",
		RemoteURL: "https://example.invalid/hid-busy.git", RootCommit: "hid-busy", Source: "hook",
	})
	repoA := visAInfo["repository_id"].(string)
	repoB := visBInfo["repository_id"].(string)
	hidRepo := hidBusyInfo["repository_id"].(string)
	if repoA != f.repo {
		t.Fatalf("fixture repo = %s, want %s", f.repo, repoA)
	}
	grantNamed(t, s, f.account, repoB, "ro")
	browserPrincipal := f.person
	tokens := f.tokens(t, ConnectorScopeRead, 0)
	connectorPrincipal := ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource)

	// Seed repoB as well so member searches fan out across two non-empty granted
	// repository indexes while skipping hidRepo's index.
	call(t, s, "messages", sendTo(visA, "vis-b-seed", "visibleterm repobseed", agentName(visBInfo)))
	clock.advance(time.Millisecond)

	// Two symmetric visible threads, each with its own single-message sender and a
	// single delivery row so no multi-delivery key can straddle a random leaf split:
	//   - cleanThread:  visPeer2 -> hidQuiet, 0 hidden replies;
	//   - sharedThread: visPeer1 -> hidBusy, receives 500 hidden replies in hidRepo.
	cleanOut := call(t, s, "messages", sendTo(visPeer2, "vis-clean-root", "visibleterm alphanote", agentName(hidQuietOut)))
	cleanThread := cleanOut["thread_id"].(string)
	clock.advance(time.Millisecond)

	sharedOut := call(t, s, "messages", sendTo(visPeer1, "vis-shared-root", "visibleterm alpha", agentName(hidBusyInfo)))
	sharedThread := sharedOut["thread_id"].(string)
	sharedRootID := sharedOut["message_id"].(string)
	clock.advance(time.Millisecond)
	if cleanThread == sharedThread {
		t.Fatal("expected distinct visible threads")
	}

	for i := range 500 {
		// Standalone hidden thread inside hidRepo.
		call(t, s, "messages", sendTo(hidBusy, fmt.Sprintf("hid-mail-%d", i), fmt.Sprintf("hiddenrepoword payload %d", i), agentName(hidBusyInfo)))
		clock.advance(time.Millisecond)
		// Hidden reply inside sharedThread confined to hidRepo (outside member's grants).
		rep := sendTo(hidBusy, fmt.Sprintf("hid-reply-%d", i), fmt.Sprintf("hiddenreplyword reply %d", i), agentName(hidBusyInfo))
		rep.ReplyTo = sharedRootID
		call(t, s, "messages", rep)
		clock.advance(time.Millisecond)
	}

	for _, r := range []string{repoA, repoB, hidRepo} {
		for {
			ready, err := s.buildRepositorySearchBatch(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			if ready {
				break
			}
		}
	}
	s.setRepositorySearchReads(true)

	measure := func(t *testing.T, p Principal, op string, req Request) (map[string]any, int) {
		t.Helper()
		replay, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = replay.Close() }()
		replay.SetMaxOpenConns(1)
		if _, err = replay.Exec("SELECT COUNT(*) FROM sqlite_schema"); err != nil {
			t.Fatal(err)
		}
		tr.reset(true)
		out, err := s.CallAuthorized(t.Context(), p, op, req)
		if err != nil {
			t.Fatalf("%s(%+v): %v", op, req, err)
		}
		stmts := tr.snapshot()
		tr.reset(false)
		return out, statementPages(t, replay, stmts)
	}

	for _, actor := range []struct {
		name string
		p    Principal
	}{
		{"member", browserPrincipal},
		{"connector", connectorPrincipal},
	} {
		t.Run(actor.name, func(t *testing.T) {
			// 1. Opening a visible thread with 500 hidden replies reads the same pages
			// as opening a symmetric visible thread with zero hidden replies.
			cleanOpened, cleanOpenPages := measure(t, actor.p, "ui_thread", Request{Key: cleanThread})
			sharedOpened, sharedOpenPages := measure(t, actor.p, "ui_thread", Request{Key: sharedThread})
			if len(cleanOpened["messages"].([]map[string]any)) != 1 || len(sharedOpened["messages"].([]map[string]any)) != 1 {
				t.Fatalf("unexpected visible message count in opened threads")
			}
			if sharedOpenPages != cleanOpenPages {
				t.Fatalf("ui_thread pages: 500_hidden_replies=%d zero_hidden_replies=%d", sharedOpenPages, cleanOpenPages)
			}

			// 2. Filtering threads by a visible participant whose thread contains 500
			// hidden replies reads the same pages as filtering by a symmetric participant
			// whose thread contains zero hidden replies.
			busyList, busyPages := measure(t, actor.p, "ui_threads", Request{Agent: agentName(visPeer1Info)})
			quietList, quietPages := measure(t, actor.p, "ui_threads", Request{Agent: agentName(visPeer2Info)})
			if len(busyList["threads"].([]map[string]any)) != 1 || len(quietList["threads"].([]map[string]any)) != 1 {
				t.Fatalf("participant threads: busy=%d quiet=%d, want 1 each",
					len(busyList["threads"].([]map[string]any)), len(quietList["threads"].([]map[string]any)))
			}
			if busyPages != quietPages {
				t.Fatalf("ui_threads participant filter pages: 500_hidden_replies=%d zero_hidden_replies=%d", busyPages, quietPages)
			}

			// 3. Hidden-only search terms (both standalone hidden mail and hidden replies
			// inside a visible thread) read the exact same pages as an absent term,
			// with and without a participant filter.
			for _, searchOp := range []string{"ui_message_search", "ui_threads"} {
				for _, agentFilter := range []string{"", agentName(visBInfo)} {
					_, nowhere := measure(t, actor.p, searchOp, Request{Q: "nowherewordxyz", Agent: agentFilter})
					outRepo, hidRepoPages := measure(t, actor.p, searchOp, Request{Q: "hiddenrepoword", Agent: agentFilter})
					outReply, hidReplyPages := measure(t, actor.p, searchOp, Request{Q: "hiddenreplyword", Agent: agentFilter})
					key := "results"
					if searchOp == "ui_threads" {
						key = "threads"
					}
					if len(outRepo[key].([]map[string]any)) != 0 || len(outReply[key].([]map[string]any)) != 0 {
						t.Fatalf("%s(agent=%q) leaked hidden search hits", searchOp, agentFilter)
					}
					if hidRepoPages != nowhere || hidReplyPages != nowhere {
						t.Fatalf("%s(agent=%q) page touches: nowhere=%d hidden_repo=%d hidden_reply=%d",
							searchOp, agentFilter, nowhere, hidRepoPages, hidReplyPages)
					}
				}
			}
		})
	}
}

func TestRepositorySearchReadsStorageFailures(t *testing.T) {
	s, clock, file := testStore(t)
	a, ao := thirdReadRepository(t, s, "fault-left")
	b, bo := thirdReadRepository(t, s, "fault-right")
	left, right := ao["repository_id"].(string), bo["repository_id"].(string)
	member := newSessionAccount(t, s, "fault reader", "member")
	grantNamed(t, s, member, left, "ro")
	grantNamed(t, s, member, right, "rw")
	principal := issueTestSession(t, s, member, 1)

	call(t, s, "messages", sendTo(a, "m1", "emerald first", agentName(bo)))
	clock.advance(time.Millisecond)
	m2 := call(t, s, "messages", sendTo(b, "m2", "emerald second", agentName(ao)))["message_id"].(string)
	buildReadyRepositorySearch(t, s, left)
	buildReadyRepositorySearch(t, s, right)
	s.setRepositorySearchReads(true)

	msgPage1 := accountRead(t, s, principal, "ui_message_search", Request{Q: "emerald", Limit: 1, Agent: agentName(ao)})
	msgCursor := msgPage1["next"].(string)

	fault := installFaultDriver(t, s, file)
	for _, tc := range []struct {
		name string
		op   string
		req  Request
	}{
		{"message_search_page", "ui_message_search", Request{Q: "emerald", Limit: 1, Before: msgCursor, Agent: agentName(ao)}},
		{"thread_search_page", "ui_threads", Request{Q: "emerald", Limit: 1, Before: m2, Agent: agentName(ao)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fault.mu.Lock()
			fault.at, fault.count, fault.trace = 0, 0, nil
			fault.mu.Unlock()
			if _, err := s.CallConsole(t.Context(), principal, tc.op, tc.req); err != nil {
				t.Fatalf("baseline %s failed: %v", tc.op, err)
			}
			fault.mu.Lock()
			steps := len(fault.trace)
			fault.mu.Unlock()
			if steps == 0 {
				t.Fatal("recorded zero driver steps")
			}
			for step := 1; step <= steps; step++ {
				fault.mu.Lock()
				fault.at, fault.count = step, 0
				fault.mu.Unlock()
				_, err := s.CallConsole(t.Context(), principal, tc.op, tc.req)
				fault.mu.Lock()
				fault.at = 0
				fault.mu.Unlock()
				if !errors.Is(err, errStorageFault) {
					t.Fatalf("step %d: got %v, want errStorageFault", step, err)
				}
			}
		})
	}
}
