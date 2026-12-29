package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

	// Clean restart keeps the ready catalog searchable; a stale or missing epoch marks it unavailable.
	reopened := restart(t, f.s, f.file, f.clock)
	f.s = reopened
	afterRestart := accountRead(t, reopened, f.person, "ui_message_search", Request{Q: "cobalt"})["results"].([]map[string]any)
	if len(afterRestart) != 1 || afterRestart[0]["message_id"] != visibleMsg {
		t.Fatalf("clean restart lost ready search hit: %v", afterRestart)
	}
	if _, err := reopened.db.Exec("UPDATE FeatureEpoch SET boot_epoch=boot_epoch-1 WHERE feature='repository_search'"); err != nil {
		t.Fatal(err)
	}
	_, err = reopened.CallConsole(t.Context(), f.person, "ui_message_search", Request{Q: "cobalt"})
	consoleError(t, err, "unavailable")
	if _, err := reopened.db.Exec("DELETE FROM FeatureEpoch WHERE feature='repository_search'"); err != nil {
		t.Fatal(err)
	}
	_, err = reopened.CallConsole(t.Context(), f.person, "ui_message_search", Request{Q: "cobalt"})
	consoleError(t, err, "unavailable")
}

func TestRepositorySearchReadsMergeChunksAndTrimLongSnippets(t *testing.T) {
	s, clock, _ := testStore(t)
	member := createTestConsoleAccount(t, s, "Many grants", "member")

	type fixture struct {
		sender    Request
		id, agent string
	}
	const totalRepos = repositorySearchQueryChunk + 2
	repos := make([]fixture, totalRepos)
	for i := range repos {
		sender, info := thirdReadRepository(t, s, fmt.Sprintf("chunk-repo-%02d", i))
		repos[i] = fixture{sender, info["repository_id"].(string), agentName(info)}
		giveReadGrant(t, s, member, repos[i].id, "ro")
	}
	// The reader pages grants by generated repository ID, independently of registration order.
	slices.SortFunc(repos, func(a, b fixture) int { return strings.Compare(a.id, b.id) })
	first, last := repos[0], repos[totalRepos-1]

	longPrefix := strings.Repeat("word ", 120)
	for i, repo := range repos {
		to := []string{repo.agent}
		if i == 0 || i == 1 || i == 2 || i == 4 {
			// The first two pairs cross the chunk boundary. The others share a chunk.
			to = append(to, repos[totalRepos-1-i].agent)
		}
		sent := call(t, s, "messages", sendTo(repo.sender, fmt.Sprintf("root-%02d", i), longPrefix+" sapphire "+fmt.Sprintf("item-%02d ", i)+longPrefix, to...))
		clock.advance(time.Millisecond)
		if i == 1 {
			// Second matching message in the same thread so threadMatches compares multiple hits,
			// followed by an even newer non-matching reply from the cross-repository recipient.
			reply := sendTo(repo.sender, "second-hit", "sapphire newer thread hit", last.agent)
			reply.ReplyTo = sent["message_id"].(string)
			replyOut := call(t, s, "messages", reply)
			clock.advance(time.Millisecond)
			lift := sendTo(last.sender, "non-matching-lift", "plain follow-up", repo.agent)
			lift.ReplyTo = replyOut["message_id"].(string)
			call(t, s, "messages", lift)
			clock.advance(time.Millisecond)
		}
	}
	// Two threads in different chunks share a timestamp.
	call(t, s, "messages", sendTo(first.sender, "tie-first", "sapphire same millisecond first", first.agent))
	call(t, s, "messages", sendTo(last.sender, "tie-last", "sapphire same millisecond last", last.agent))
	clock.advance(time.Millisecond)
	// An ungranted relay gives each chunk just one of two simultaneous hits in the same thread.
	relay, bridge := thirdReadRepository(t, s, "tie-relay")
	tieThreadRoot := call(t, s, "messages", sendTo(first.sender, "tie-thread-a", "sapphire tie thread first", agentName(bridge)))
	tieThreadReply := sendTo(relay, "tie-thread-b", "sapphire tie thread second", last.agent)
	tieThreadReply.ReplyTo = tieThreadRoot["message_id"].(string)
	call(t, s, "messages", tieThreadReply)
	// Give the first chunk the smaller catalog ID for one shared pair and the larger for the other.
	repos[1], repos[totalRepos-2] = repos[totalRepos-2], repos[1]
	for _, repo := range repos {
		buildReadyRepositorySearch(t, s, repo.id)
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
//   - opening a visible thread with 1,800 hidden replies, or filtering by its
//     visible participant, reads the exact same database pages as a matching
//     visible thread in the same repository with zero hidden replies;
//   - adding +3,000 hidden messages and hidden replies inside an opened visible
//     thread adds only O(log N) index-depth pages (never linear hidden scans)
//     across the overview (full and compact), thread list page 1, its real
//     Before next page, message search page 1 and its real Before next page,
//     the participant filter, and opening that thread.
func TestMemberReadsAndSearchesDoNotDependOnHiddenMail(t *testing.T) {
	f := newConnectorFixture(t)
	s, clock, path := f.s, f.clock, f.file
	tr := traceConnectorReads(t, f)

	visShared1, visShared1Info := session(t, s, 1)
	visShared2, visShared2Info := session(t, s, 2)
	repoShared := visShared1Info["repository_id"].(string)
	if repoShared != f.repo {
		t.Fatalf("fixture repo = %s, want %s", f.repo, repoShared)
	}

	visB, visBInfo := thirdReadRepository(t, s, "vis-b")
	repoB := visBInfo["repository_id"].(string)

	hidBusy, hidBusyInfo := thirdReadRepository(t, s, "hid-busy")
	hidRepo := hidBusyInfo["repository_id"].(string)
	hidQuietOut := call(t, s, "sessions", Request{
		Client: "claude", Host: "home", SessionID: "hid-quiet-sess",
		Cwd: "/work/hid-busy-2", Worktree: "/work/hid-busy-2",
		RemoteURL: "https://example.invalid/hid-busy.git", RootCommit: "hid-busy", Source: "hook",
	})

	grantNamed(t, s, f.account, repoB, "ro")
	sharedBrowser := f.person
	sharedConnector := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)

	// Seed repoB with 1 single-delivery visible thread so searches fan out
	// across two non-empty granted repository indexes while skipping hidRepo.
	call(t, s, "messages", sendTo(visB, "vis-b-seed", "visibleterm repobseed", agentName(visBInfo)))
	clock.advance(time.Millisecond)

	// Two single-delivery visible threads in repoShared; sharedNewest receives
	// thousands of hidden replies in hidRepo.
	sharedOlderOut := call(t, s, "messages", sendTo(visShared2, "vis-shared-older", "visibleterm older", agentName(hidQuietOut)))
	sharedOlder := sharedOlderOut["thread_id"].(string)
	clock.advance(time.Millisecond)

	sharedNewestOut := call(t, s, "messages", sendTo(visShared1, "vis-shared-newest", "visibleterm newest", agentName(hidBusyInfo)))
	sharedNewest := sharedNewestOut["thread_id"].(string)
	sharedRootID := sharedNewestOut["message_id"].(string)
	clock.advance(time.Millisecond)
	if sharedOlder == sharedNewest {
		t.Fatal("expected distinct visible threads")
	}

	hiddenSeq := 0
	addHiddenPairs := func(n int) {
		t.Helper()
		for range n {
			hiddenSeq++
			call(t, s, "messages", sendTo(hidBusy, fmt.Sprintf("hid-mail-%d", hiddenSeq), fmt.Sprintf("hiddenrepoword payload %d", hiddenSeq), agentName(hidBusyInfo)))
			clock.advance(time.Millisecond)
			rep := sendTo(hidBusy, fmt.Sprintf("hid-reply-%d", hiddenSeq), fmt.Sprintf("hiddenreplyword reply %d", hiddenSeq), agentName(hidBusyInfo))
			rep.ReplyTo = sharedRootID
			call(t, s, "messages", rep)
			clock.advance(time.Millisecond)
		}
		for _, r := range []string{repoShared, repoB, hidRepo} {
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
	}

	// Populate B-trees with 300 hidden threads + 300 hidden replies (600 hidden rows),
	// then grow by +3,000 hidden rows (to 3,600 hidden rows, adding hundreds of
	// hidden B-tree pages across Message, Delivery, MessageScope, and MessageSearch).
	addHiddenPairs(300)
	s.setRepositorySearchReads(true)

	measure := func(p Principal, op string, req Request) (map[string]any, int) {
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

	snapshotPages := func() map[string]int {
		pages := map[string]int{}
		for _, actor := range []struct {
			name    string
			browser bool
			p       Principal
		}{
			{"member", true, sharedBrowser},
			{"connector", false, sharedConnector},
		} {
			_, pages[actor.name+"/overview"] = measure(actor.p, "ui_overview", Request{})
			if actor.browser {
				_, pages[actor.name+"/overview_compact"] = measure(actor.p, "ui_overview", Request{Compact: true})
			}

			th1, th1Pages := measure(actor.p, "ui_threads", Request{Limit: 1})
			thNext := th1["next"].(string)
			if thNext != sharedNewest {
				t.Fatalf("%s page 1 cursor = %q, want %q", actor.name, thNext, sharedNewest)
			}
			pages[actor.name+"/threads_page1"] = th1Pages
			th2, th2Pages := measure(actor.p, "ui_threads", Request{Limit: 1, Before: thNext})
			if th2["threads"].([]map[string]any)[0]["id"] != sharedOlder {
				t.Fatalf("%s unexpected page 2 thread", actor.name)
			}
			pages[actor.name+"/threads_page2_before"] = th2Pages

			msg1, msg1Pages := measure(actor.p, "ui_message_search", Request{Q: "visibleterm", Limit: 1})
			pages[actor.name+"/msg_search_page1"] = msg1Pages
			_, pages[actor.name+"/msg_search_page2_before"] = measure(actor.p, "ui_message_search", Request{Q: "visibleterm", Limit: 1, Before: msg1["next"].(string)})

			openedShared, openSharedPages := measure(actor.p, "ui_thread", Request{Key: sharedNewest})
			openedClean, openCleanPages := measure(actor.p, "ui_thread", Request{Key: sharedOlder})
			if len(openedShared["messages"].([]map[string]any)) != 1 || len(openedClean["messages"].([]map[string]any)) != 1 {
				t.Fatalf("%s unexpected visible message count in opened threads", actor.name)
			}
			if openSharedPages != openCleanPages {
				t.Fatalf("%s ui_thread pages: with_hidden_replies=%d without_hidden_replies=%d", actor.name, openSharedPages, openCleanPages)
			}
			pages[actor.name+"/open_thread"] = openSharedPages

			partShared, partSharedPages := measure(actor.p, "ui_threads", Request{Agent: agentName(visShared1Info)})
			partClean, partCleanPages := measure(actor.p, "ui_threads", Request{Agent: agentName(visShared2Info)})
			if len(partShared["threads"].([]map[string]any)) != 1 || len(partClean["threads"].([]map[string]any)) != 1 {
				t.Fatalf("%s unexpected participant thread count", actor.name)
			}
			if partSharedPages != partCleanPages {
				t.Fatalf("%s ui_threads(Agent) pages: with_hidden_replies=%d without_hidden_replies=%d", actor.name, partSharedPages, partCleanPages)
			}
			pages[actor.name+"/threads_participant"] = partSharedPages

			for _, searchOp := range []string{"ui_message_search", "ui_threads"} {
				for _, agentFilter := range []string{"", agentName(visBInfo)} {
					_, nowhere := measure(actor.p, searchOp, Request{Q: "nowherewordxyz", Agent: agentFilter})
					outRepo, hidRepoPages := measure(actor.p, searchOp, Request{Q: "hiddenrepoword", Agent: agentFilter})
					outReply, hidReplyPages := measure(actor.p, searchOp, Request{Q: "hiddenreplyword", Agent: agentFilter})
					key := "results"
					if searchOp == "ui_threads" {
						key = "threads"
					}
					if len(outRepo[key].([]map[string]any)) != 0 || len(outReply[key].([]map[string]any)) != 0 {
						t.Fatalf("%s %s(agent=%q) leaked hidden search hits", actor.name, searchOp, agentFilter)
					}
					if hidRepoPages != nowhere || hidReplyPages != nowhere {
						t.Fatalf("%s %s(agent=%q) page touches: nowhere=%d hidden_repo=%d hidden_reply=%d",
							actor.name, searchOp, agentFilter, nowhere, hidRepoPages, hidReplyPages)
					}
					pages[fmt.Sprintf("%s/%s_absent_%s", actor.name, searchOp, agentFilter)] = nowhere
				}
			}
		}
		return pages
	}

	baseline := snapshotPages()
	// Add +1,500 hidden threads and +1,500 hidden replies inside sharedNewest (+3,000 hidden rows).
	addHiddenPairs(1500)
	afterGrowth := snapshotPages()

	for k, want := range baseline {
		// Deeper B-tree indexes across +3,000 rows add at most O(log N) interior
		// seek pages (a handful across all queries of a call); scanning hidden
		// rows would read hundreds of additional pages.
		if got := afterGrowth[k]; got > want+30 {
			t.Errorf("%s read %d DB pages after +3,000 hidden messages/replies, baseline was %d", k, got, want)
		}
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
