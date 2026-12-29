package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	randv2 "math/rand/v2"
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

type hiddenMailTestBench struct {
	s               *Store
	clock           *fakeClock
	path            string
	tr              *sqlTracer
	repoShared      string
	repoB           string
	hidRepo         string
	hidBusyExecID   string
	hidAgentID      string
	visShared1Agent string
	visBAgent       string
	sharedOlder     string
	sharedNewest    string
	sharedRootID    string
	unopenedThread  string
	unopenedRootID  string
	sharedBrowser   Principal
	sharedConnector Principal
	hiddenSeq       int
}

func newHiddenMailTestBench(t *testing.T) *hiddenMailTestBench {
	t.Helper()
	f := newConnectorFixture(t)
	s, clock, path := f.s, f.clock, f.file
	tr := traceConnectorReads(t, f)

	visShared1, visShared1Info := session(t, s, 1)
	visShared2, _ := session(t, s, 2)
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

	// Seed repoB so searches fan out across two non-empty granted repository
	// indexes while skipping hidRepo.
	call(t, s, "messages", sendTo(visB, "vis-b-seed", "visibleterm repobseed", agentName(visBInfo)))
	clock.advance(time.Millisecond)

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

	unopenedOut := call(t, s, "messages", sendTo(hidBusy, "hid-unopened-root", "hiddenunopenedroot seed", agentName(hidBusyInfo)))
	unopenedThread := unopenedOut["thread_id"].(string)
	unopenedRootID := unopenedOut["message_id"].(string)
	clock.advance(time.Millisecond)

	return &hiddenMailTestBench{
		s:               s,
		clock:           clock,
		path:            path,
		tr:              tr,
		repoShared:      repoShared,
		repoB:           repoB,
		hidRepo:         hidRepo,
		hidBusyExecID:   hidBusy.ExecutionID,
		hidAgentID:      hidBusyInfo["agent"].(map[string]any)["id"].(string),
		visShared1Agent: agentName(visShared1Info),
		visBAgent:       agentName(visBInfo),
		sharedOlder:     sharedOlder,
		sharedNewest:    sharedNewest,
		sharedRootID:    sharedRootID,
		unopenedThread:  unopenedThread,
		unopenedRootID:  unopenedRootID,
		sharedBrowser:   sharedBrowser,
		sharedConnector: sharedConnector,
	}
}

// addHiddenPairs inserts n standalone hidden threads and n hidden replies in a
// single two-statement SQLite transaction (firing MessageArrival, MessageScope,
// and MessageSearch triggers identically to individual sends without 2*n commits)
// and builds all repository search indexes to ready.
func (b *hiddenMailTestBench) addHiddenPairs(t *testing.T, n int, repliesInVisibleThread bool) {
	t.Helper()
	replyThread, replyParent := b.unopenedThread, b.unopenedRootID
	if repliesInVisibleThread {
		replyThread, replyParent = b.sharedNewest, b.sharedRootID
	}
	type msgSeed struct {
		ID      string `json:"id"`
		DelivID string `json:"d"`
		Body    string `json:"b"`
		At      int64  `json:"at"`
		Thread  string `json:"th"`
		ReplyTo string `json:"rt"`
	}
	rows := make([]msgSeed, 0, 2*n)
	for range n {
		b.hiddenSeq++
		rows = append(rows, msgSeed{
			ID:      id("ms_"),
			DelivID: id("dl_"),
			Body:    fmt.Sprintf("hiddenrepoword payload %d", b.hiddenSeq),
			At:      b.clock.Now().UnixMilli(),
			Thread:  "",
			ReplyTo: "",
		})
		rows[len(rows)-1].Thread = rows[len(rows)-1].ID
		b.clock.advance(time.Millisecond)

		rows = append(rows, msgSeed{
			ID:      id("ms_"),
			DelivID: id("dl_"),
			Body:    fmt.Sprintf("hiddenreplyword reply %d", b.hiddenSeq),
			At:      b.clock.Now().UnixMilli(),
			Thread:  replyThread,
			ReplyTo: replyParent,
		})
		b.clock.advance(time.Millisecond)
	}
	rawJSON, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.s.transact(t.Context(), "test_write", func(tx *transaction) error {
		if _, err := tx.exec(`INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id,reply_to)
 SELECT json_extract(value,'$.id'),?,'subject',json_extract(value,'$.b'),json_extract(value,'$.at'),?,json_extract(value,'$.th'),NULLIF(json_extract(value,'$.rt'),'')
 FROM json_each(?)`, b.hidBusyExecID, b.hidRepo, string(rawJSON)); err != nil {
			return err
		}
		_, err := tx.exec(`INSERT INTO Delivery(id,message_id,recipient_agent_id,attention)
 SELECT json_extract(value,'$.d'),json_extract(value,'$.id'),?,1
 FROM json_each(?)`, b.hidAgentID, string(rawJSON))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{b.repoShared, b.repoB, b.hidRepo} {
		for {
			ready, err := b.s.buildRepositorySearchBatch(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			if ready {
				break
			}
		}
	}
	b.s.setRepositorySearchReads(true)
}

func (b *hiddenMailTestBench) measureAll(t *testing.T) map[string]int {
	t.Helper()
	measure := func(p Principal, op string, req Request) (map[string]any, int) {
		replay, err := sql.Open("sqlite", b.path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = replay.Close() }()
		replay.SetMaxOpenConns(1)
		if _, err = replay.Exec("SELECT COUNT(*) FROM sqlite_schema"); err != nil {
			t.Fatal(err)
		}
		b.tr.reset(true)
		out, err := b.s.CallAuthorized(t.Context(), p, op, req)
		if err != nil {
			t.Fatalf("%s(%+v): %v", op, req, err)
		}
		stmts := b.tr.snapshot()
		b.tr.reset(false)
		return out, statementPages(t, replay, stmts)
	}

	pages := map[string]int{}
	for _, actor := range []struct {
		name    string
		browser bool
		p       Principal
	}{
		{"member", true, b.sharedBrowser},
		{"connector", false, b.sharedConnector},
	} {
		_, pages[actor.name+"/overview"] = measure(actor.p, "ui_overview", Request{})
		if actor.browser {
			_, pages[actor.name+"/overview_compact"] = measure(actor.p, "ui_overview", Request{Compact: true})
		}

		th1, th1Pages := measure(actor.p, "ui_threads", Request{Limit: 1})
		thNext := th1["next"].(string)
		if thNext != b.sharedNewest {
			t.Fatalf("%s page 1 cursor = %q, want %q", actor.name, thNext, b.sharedNewest)
		}
		pages[actor.name+"/threads_page1"] = th1Pages
		th2, th2Pages := measure(actor.p, "ui_threads", Request{Limit: 1, Before: thNext})
		if th2["threads"].([]map[string]any)[0]["id"] != b.sharedOlder {
			t.Fatalf("%s unexpected page 2 thread", actor.name)
		}
		pages[actor.name+"/threads_page2_before"] = th2Pages

		msg1, msg1Pages := measure(actor.p, "ui_message_search", Request{Q: "visibleterm", Limit: 1})
		pages[actor.name+"/msg_search_page1"] = msg1Pages
		_, pages[actor.name+"/msg_search_page2_before"] = measure(actor.p, "ui_message_search", Request{Q: "visibleterm", Limit: 1, Before: msg1["next"].(string)})

		opened, openPages := measure(actor.p, "ui_thread", Request{Key: b.sharedNewest})
		if len(opened["messages"].([]map[string]any)) != 1 {
			t.Fatalf("%s unexpected visible message count in opened thread", actor.name)
		}
		pages[actor.name+"/open_thread"] = openPages

		partList, partPages := measure(actor.p, "ui_threads", Request{Agent: b.visShared1Agent})
		if len(partList["threads"].([]map[string]any)) != 1 {
			t.Fatalf("%s unexpected participant thread count", actor.name)
		}
		pages[actor.name+"/threads_participant"] = partPages

		for _, searchOp := range []string{"ui_message_search", "ui_threads"} {
			for _, agentFilter := range []string{"", b.visBAgent} {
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

// TestMemberReadsAndSearchesDoNotDependOnHiddenMail verifies ADR 048 Test 1 for
// a member browser session and a member connector across two deterministic
// databases of identical size, IDs, and B-tree depth:
//   - in the first database, 1,800 hidden replies sit directly inside the
//     opened visible thread (alongside 1,800 standalone hidden threads);
//   - in the second database, built from the exact same deterministic ID
//     stream, those 1,800 hidden replies sit inside an unopened hidden thread;
//   - every measured read (overview full and compact, thread list page 1 and
//     its real Before next page, message search page 1 and its real Before next
//     page, participant filter, opening the visible thread, and hidden-only vs
//     absent-word searches with and without participant filter) reads the exact
//     same number of database pages in both databases (strict equality).
func TestMemberReadsAndSearchesDoNotDependOnHiddenMail(t *testing.T) {
	origRand := rand.Reader
	t.Cleanup(func() { rand.Reader = origRand })

	buildAndMeasure := func(repliesInVisibleThread bool) map[string]int {
		t.Helper()
		rand.Reader = randv2.NewChaCha8([32]byte{0x67, 0x60, 0x48, 0x01})
		bench := newHiddenMailTestBench(t)
		defer func() { _ = bench.s.Close() }()
		bench.addHiddenPairs(t, 1800, repliesInVisibleThread)
		return bench.measureAll(t)
	}

	inOpenedThread := buildAndMeasure(true)
	inUnopenedHiddenThread := buildAndMeasure(false)

	for k, want := range inUnopenedHiddenThread {
		if got := inOpenedThread[k]; got != want {
			t.Errorf("%s read %d DB pages with 1,800 hidden replies in opened thread, want %d (equal-size DB with replies in unopened hidden thread)", k, got, want)
		}
	}
}

// TestMemberReadsAndSearchesStayBoundedAsHiddenMailGrows complements the
// equal-size strict comparison by growing hidden mail and hidden replies inside
// the opened visible thread by +3,000 messages (+1,500 standalone hidden
// threads and +1,500 hidden replies) and checking that every measured read and
// search adds at most O(log N) shared B-tree depth pages (<= 30 pages), never
// scanning all mail on the hub.
func TestMemberReadsAndSearchesStayBoundedAsHiddenMailGrows(t *testing.T) {
	origRand := rand.Reader
	t.Cleanup(func() { rand.Reader = origRand })
	rand.Reader = randv2.NewChaCha8([32]byte{0x67, 0x60, 0x48, 0x02})

	bench := newHiddenMailTestBench(t)
	defer func() { _ = bench.s.Close() }()

	bench.addHiddenPairs(t, 300, true)
	baseline := bench.measureAll(t)

	bench.addHiddenPairs(t, 1500, true)
	afterGrowth := bench.measureAll(t)

	for k, want := range baseline {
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
