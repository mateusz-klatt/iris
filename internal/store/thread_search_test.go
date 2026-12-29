package store

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestConsoleThreadSearchReturnsBestVisibleMatchPerThreadAndRelevanceOrder(t *testing.T) {
	s, a, ao, b, bo := crossRepo(t)
	_, co := thirdReadRepository(t, s, "third")
	repo := ao["repository_id"].(string)
	member := createTestConsoleAccount(t, s, "Thread search reader", "member")
	giveReadGrant(t, s, member, repo, "ro")
	principal := readConsolePrincipal(t, s, member)
	operator := readConsolePrincipal(t, s, createTestConsoleAccount(t, s, "Thread search operator", "operator"))
	giveReadGrant(t, s, createTestConsoleAccount(t, s, "Thread search sender", "operator"), repo, "rw")
	clock := s.clock.(*fakeClock)

	// Thread 1: older, strong match in visible subject + body, plus an even stronger HIDDEN message in repo C.
	t1Msg1 := sendTo(a, "t1-1", "release decision release plan", agentName(bo), "human")
	t1Msg1.Subject = "release decision"
	m1 := call(t, s, "messages", t1Msg1)
	clock.advance(time.Millisecond)
	t1Msg2 := sendTo(b, "t1-2", "release decision secret hidden release decision", agentName(co))
	t1Msg2.Subject = "release decision hidden"
	t1Msg2.ReplyTo = m1["message_id"].(string)
	mHidden := call(t, s, "messages", t1Msg2)
	clock.advance(time.Millisecond)
	t1Msg3 := sendTo(a, "t1-3", "release mentioned once in reply", agentName(bo))
	t1Msg3.Subject = "Follow-up"
	t1Msg3.ReplyTo = m1["message_id"].(string)
	call(t, s, "messages", t1Msg3)

	// Thread 2: newer, weak passing mention only (two messages in same thread).
	clock.advance(time.Millisecond)
	t2Msg1 := sendTo(a, "t2-1", "long unrelated status update about builds and tests and release notes before the next decision", agentName(bo), "human")
	t2Msg1.Subject = "Weekly status"
	m2 := call(t, s, "messages", t2Msg1)
	clock.advance(time.Millisecond)
	t2Msg2 := sendTo(a, "t2-2", "another mention of decision in passing", agentName(bo))
	t2Msg2.Subject = "Weekly status"
	t2Msg2.ReplyTo = m2["message_id"].(string)
	call(t, s, "messages", t2Msg2)

	// Thread 3: visible root has no match, hidden reply matches (must NOT match for member).
	clock.advance(time.Millisecond)
	t3Msg1 := sendTo(a, "t3-1", "unrelated visible message", agentName(bo))
	t3Msg1.Subject = "Visible root"
	m3 := call(t, s, "messages", t3Msg1)
	clock.advance(time.Millisecond)
	t3Msg2 := sendTo(b, "t3-2", "release decision hiddenonly", agentName(co))
	t3Msg2.ReplyTo = m3["message_id"].(string)
	call(t, s, "messages", t3Msg2)
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}

	before := databaseState(t, s)

	// Default order (newest first) returns ONE row per matching visible thread: T2 before T1, T3 excluded.
	newest := accountRead(t, s, principal, "ui_threads", Request{Q: "release decision"})
	newestThreads := newest["threads"].([]map[string]any)
	if len(newestThreads) != 2 || newestThreads[0]["id"] != m2["thread_id"] || newestThreads[1]["id"] != m1["thread_id"] {
		t.Fatalf("expected newest-first [T2, T1], got %+v", newestThreads)
	}
	// Each matching thread includes a match object from its best visible message.
	t1Match := newestThreads[1]["match"].(map[string]any)
	if t1Match["message_id"] != m1["message_id"] || t1Match["sender"] != agentName(ao) ||
		!strings.Contains(t1Match["snippet"].(string), "release decision") ||
		t1Match["created_at"] == "" {
		t.Fatalf("unexpected best visible match for T1: %+v", t1Match)
	}

	// Explicit sort=newest behaves identically to default; empty/whitespace q with sort=relevance omits match.
	explicitNewest := accountRead(t, s, principal, "ui_threads", Request{Q: "release decision", Sort: "newest"})
	if got := explicitNewest["threads"].([]map[string]any); len(got) != 2 || got[0]["id"] != m2["thread_id"] {
		t.Fatalf("explicit sort=newest failed: %+v", got)
	}
	noQuery := accountRead(t, s, principal, "ui_threads", Request{Q: "  ", Sort: "relevance"})
	if got := noQuery["threads"].([]map[string]any); len(got) != 3 || got[0]["match"] != nil {
		t.Fatalf("whitespace query with sort=relevance should list threads without match: %+v", got)
	}

	// sort=relevance orders T1 (subject + dense match) ahead of T2 (passing mention), even though T2 is newer.
	relPage1 := accountRead(t, s, operator, "ui_threads", Request{Q: "release decision", Sort: "relevance", RepositoryID: repo, Limit: 1})
	rel1 := relPage1["threads"].([]map[string]any)
	next, ok := relPage1["next"].(string)
	if len(rel1) != 1 || rel1[0]["id"] != m1["thread_id"] || !ok || next == "" {
		t.Fatalf("expected T1 first in relevance page 1 with cursor, got %+v", relPage1)
	}
	relPage2 := accountRead(t, s, operator, "ui_threads", Request{Q: "release decision", Sort: "relevance", RepositoryID: repo, Limit: 1, Before: next})
	rel2 := relPage2["threads"].([]map[string]any)
	if len(rel2) != 1 || rel2[0]["id"] != m2["thread_id"] || relPage2["next"] != nil {
		t.Fatalf("expected T2 second in relevance page 2 with no next, got %+v", relPage2)
	}

	// Operator CAN match the hidden message in T1 and T3.
	opHidden := accountRead(t, s, operator, "ui_threads", Request{Q: "hiddenonly"})["threads"].([]map[string]any)
	if len(opHidden) != 1 || opHidden[0]["id"] != m3["thread_id"] {
		t.Fatalf("operator missed hiddenonly thread: %+v", opHidden)
	}
	opT1 := accountRead(t, s, operator, "ui_threads", Request{Q: "secret hidden"})["threads"].([]map[string]any)
	if len(opT1) != 1 || opT1[0]["match"].(map[string]any)["message_id"] != mHidden["message_id"] {
		t.Fatalf("operator match did not select best message in T1: %+v", opT1)
	}

	if after := databaseState(t, s); after != before {
		t.Fatal("thread search changed hub state or acknowledgements")
	}
}

// The excerpt of a row comes from the message that ranks best for an operator. A member gets the
// newest one, because a rank depends on how often the word occurs in mail that a member can't read.
// Equal messages are decided by their time and then by their ID.
func TestThreadSearchChoosesOneMessageOfAThread(t *testing.T) {
	s, _, _ := testStore(t)
	sender, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	for _, m := range []struct {
		id, thread, body string
		at               int
	}{
		{"ms_9_dense", "th_ranked", "needle needle needle", 1},
		{"ms_8_once", "th_ranked", "a needle once among many other words that say nothing about it at all", 2},
		{"ms_1_passing", "th_ranked", "one more needle in passing, the same twice", 3},
		{"ms_2_passing", "th_ranked", "one more needle in passing, the same twice", 3},
		{"ms_7_other", "th_ranked", "the newest message has no match", 4},
		{"ms_9_old", "th_equal", "needle here", 1},
		{"ms_1_new", "th_equal", "needle here", 2},
		{"ms_3_new", "th_equal", "needle here", 2},
		{"ms_2_new", "th_equal", "needle here", 2},
	} {
		if _, err := s.db.Exec("INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id) VALUES(?,?,'',?,?,?,?)", m.id, sender.ExecutionID, m.body, m.at, repo, m.thread); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	member := createTestConsoleAccount(t, s, "Excerpt member", "member")
	giveReadGrant(t, s, member, repo, "ro")
	for want, account := range map[string]ConsoleAccount{
		"ms_9_dense":   createTestConsoleAccount(t, s, "Excerpt operator", "operator"),
		"ms_2_passing": member,
	} {
		for _, sort := range []string{"newest", "relevance"} {
			page := accountRead(t, s, readConsolePrincipal(t, s, account), "ui_threads", Request{Q: "needle", Sort: sort})
			got := map[any]any{}
			for _, thread := range page["threads"].([]map[string]any) {
				got[thread["id"]] = thread["match"].(map[string]any)["message_id"]
			}
			if !reflect.DeepEqual(got, map[any]any{"th_ranked": want, "th_equal": "ms_3_new"}) {
				t.Errorf("%s, %s: %v, want %s and ms_3_new", account.Role, sort, got, want)
			}
		}
	}
}

// A page goes over the hits twice, however many rows it has: once to choose a message for each row, and
// once for the excerpts. One search for each row took seconds for a common word. One that began at a
// thread's messages would rank the word again for each of them, over a second for a long thread. And an
// excerpt looked up by its message would search the index from the beginning if the words of the query
// are rarely in one message (#989).
func TestThreadSearchGoesOverTheHitsTwiceForAPage(t *testing.T) {
	s, _, file := testStore(t)
	sender, info := session(t, s, 1)
	for i := range 3 {
		call(t, s, "messages", sendTo(sender, fmt.Sprint("hit-", i), "needle", agentName(info)))
	}
	account := createTestConsoleAccount(t, s, "Plan reader", "operator")
	principal := readConsolePrincipal(t, s, account)
	visible, args := (&transaction{console: &account}).consoleMatchIn("ms", "")
	for name, plan := range map[string][]string{
		"hits":     queryPlan(t, s, threadHitsSQL("bm25(MessageSearch,2.0,1.0)", visible), append([]any{"needle", `["a","b"]`}, args...)...),
		"excerpts": queryPlan(t, s, threadExcerptsSQL, "needle", "[1,2]"),
	} {
		if plan[0] != "SCAN MessageSearch VIRTUAL TABLE INDEX 0:M2" || !slices.Contains(plan, "SEARCH ms USING INTEGER PRIMARY KEY (rowid=?)") {
			t.Errorf("the plan for the %s does not begin with one scan of the hits: %s", name, strings.Join(plan, "; "))
		}
	}

	trace := installFaultDriver(t, s, file)
	if rows := accountRead(t, s, principal, "ui_threads", Request{Q: "needle"})["threads"].([]map[string]any); len(rows) != 3 || rows[0]["match"] == nil {
		t.Fatalf("threads: %v", rows)
	}
	hits, excerpts := 0, 0
	for _, statement := range trace.trace {
		if strings.Contains(statement, threadHitsSQL("bm25(MessageSearch,2.0,1.0)", visible)) {
			hits++
		}
		if strings.Contains(statement, threadExcerptsSQL) {
			excerpts++
		}
	}
	if hits != 1 || excerpts != 1 {
		t.Errorf("a page of three rows read the hits %d times and made the excerpts %d times, want once each", hits, excerpts)
	}
}

func TestConsoleThreadRelevancePaginationTiesAttributionBoundsAndValidation(t *testing.T) {
	s, _, _ := testStore(t)
	sender, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	authorAccount := createTestConsoleAccount(t, s, "Search Author", "operator")
	authorPrincipal := readConsolePrincipal(t, s, authorAccount)
	reader := createTestConsoleAccount(t, s, "Relevance Reader", "operator")
	p := readConsolePrincipal(t, s, reader)

	// Two threads at the same millisecond with identical score (tied score & tied timestamp -> thread id tiebreak),
	// plus an operator-attributed message with a long multibyte snippet.
	sent1, err := s.CallConsole(t.Context(), authorPrincipal, "ui_messages", Request{
		RepositoryID: repo, Key: "rel-1", To: []string{agentName(info)},
		Subject: "Tie", Body: "needle " + strings.Repeat("界", 300),
	})
	if err != nil {
		t.Fatal(err)
	}
	rel2 := sendTo(sender, "rel-2", "needle "+strings.Repeat("界", 300), agentName(info))
	rel2.Subject = "Tie"
	sent2 := call(t, s, "messages", rel2)
	sent2ID := sent2["thread_id"].(string)
	ids := []string{sent1["thread_id"].(string), sent2ID}
	slices.Sort(ids)
	slices.Reverse(ids)

	page1 := accountRead(t, s, p, "ui_threads", Request{Q: "needle", Sort: "relevance", Agent: agentName(info), Limit: 1})
	t1 := page1["threads"].([]map[string]any)
	before, _ := page1["next"].(string)
	if len(t1) != 1 || t1[0]["id"] != ids[0] || before == "" {
		t.Fatalf("unexpected page 1: %+v", page1)
	}
	page2 := accountRead(t, s, p, "ui_threads", Request{Q: "needle", Sort: "relevance", Agent: agentName(info), Before: before, Limit: 1})
	t2 := page2["threads"].([]map[string]any)
	if len(t2) != 1 || t2[0]["id"] != ids[1] || page2["next"] != nil {
		t.Fatalf("unexpected page 2: %+v", page2)
	}

	// Check snippet byte bound and author attribution on the operator-authored match.
	var authoredMatch map[string]any
	for _, th := range append(t1, t2...) {
		if th["id"] == sent1["thread_id"] {
			authoredMatch = th["match"].(map[string]any)
		}
	}
	snippet := authoredMatch["snippet"].(string)
	if len(snippet) > consoleMessageSnippetLimit || !utf8.ValidString(snippet) || !strings.HasSuffix(snippet, "…") {
		t.Fatalf("invalid bounded snippet (%d bytes): %q", len(snippet), snippet)
	}
	if authoredMatch["sender_account_id"] != authorAccount.ID || authoredMatch["sender_username"] != authorAccount.Username {
		t.Fatalf("missing author attribution on thread match: %+v", authoredMatch)
	}

	// Bad sort, bad/mismatched relevance cursors, and FTS parse errors fail with bad_request.
	for _, tc := range []Request{
		{Q: "needle", Sort: "oldest"},
		{Q: "needle", Sort: "relevance", Before: "bad-cursor"},
		{Q: "other", Sort: "relevance", Before: before},
		{Q: "needle", Sort: "relevance", Agent: "human", Before: before},
		{Q: "needle", Sort: "relevance", RepositoryID: repo, Before: before},
		{Q: "\x00", Sort: "relevance"},
	} {
		_, err := s.CallConsole(t.Context(), p, "ui_threads", tc)
		consoleError(t, err, "bad_request")
	}

	// Revoking grants hides remaining matches on subsequent cursor pages.
	member := createTestConsoleAccount(t, s, "Restricted relevance reader", "member")
	giveReadGrant(t, s, member, repo, "ro")
	restricted := readConsolePrincipal(t, s, member)
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	pageAll := accountRead(t, s, restricted, "ui_threads", Request{Q: "needle", Sort: "relevance", Limit: 1})
	beforeAll := pageAll["next"].(string)
	if _, err := s.db.Exec("DELETE FROM ConsoleRepositoryAccess WHERE account_id=?", member.ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.CallConsole(t.Context(), restricted, "ui_threads", Request{Q: "needle", Sort: "relevance", Before: beforeAll, Limit: 1})
	consoleError(t, err, "not_found")
}

func TestAgentHistoryOutputUnchangedByConsoleThreadSearch(t *testing.T) {
	s, _, _ := testStore(t)
	a, ar := session(t, s, 1)
	_, br := session(t, s, 2)
	to := br["agent"].(map[string]any)["name"].(string)
	clock := s.clock.(*fakeClock)

	m1 := historySend(t, s, a, to, "k1", "", "release decision", "release decision release decision")
	clock.advance(time.Second)
	m2 := historySend(t, s, a, to, "k2", m1["message_id"].(string), "status", "brief release decision")

	out := call(t, s, "history", Request{ExecutionID: a.ExecutionID, Q: "release decision", Sort: "relevance"})
	msgs := out["messages"].([]map[string]any)
	if len(msgs) != 2 || msgs[0]["message_id"] != m2["message_id"] || msgs[1]["message_id"] != m1["message_id"] {
		t.Fatalf("agent history ordering changed: %+v", out)
	}
	wantKeys := []string{"body", "created_at", "cross_repository", "from_repository", "from_repository_id", "message_id", "sender", "sent", "subject", "thread_id"}
	for _, msg := range msgs {
		if _, hasMatch := msg["match"]; hasMatch {
			t.Fatalf("agent history unexpectedly included match: %+v", msg)
		}
		if _, hasSnippet := msg["snippet"]; hasSnippet {
			t.Fatalf("agent history unexpectedly included snippet: %+v", msg)
		}
		keys := make([]string, 0, len(msg))
		for k := range msg {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, wantKeys) {
			t.Fatalf("agent history keys changed: got %v want %v", keys, wantKeys)
		}
	}
	_ = ar
}

func TestConsoleThreadSearchMatchCarriesCorrespondenceLocale(t *testing.T) {
	s, _, _ := testStore(t)
	sender, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	targetID := info["agent"].(map[string]any)["id"].(string)
	targetName := agentName(info)

	author := operationAccount(t, s, "LocaleAuthor")
	grantNamed(t, s, author, repo, "rw")
	labeled, err := s.UpdateConsoleProfile(t.Context(), author.ID, author.EditRevision, "Author PL", "en", "pl")
	if err != nil {
		t.Fatal(err)
	}
	reader := createTestConsoleAccount(t, s, "Locale search reader", "member")
	giveReadGrant(t, s, reader, repo, "ro")
	principal := readConsolePrincipal(t, s, reader)

	sentLabeled := mustNamedSend(t, s, labeled, Request{
		RepositoryID: repo, Key: "search-locale-pl", To: []string{targetID},
		Subject: "Labeled search hit", Body: "searchneedle polish correspondence",
	})
	// Updating or clearing the sender's profile afterwards must not alter the
	// frozen locale on existing search matches, while new unlabeled mail omits it.
	cleared, err := s.UpdateConsoleProfile(t.Context(), labeled.ID, labeled.EditRevision, "Author Renamed", "de", "")
	if err != nil {
		t.Fatal(err)
	}
	sentUnlabeled := mustNamedSend(t, s, cleared, Request{
		RepositoryID: repo, Key: "search-locale-empty", To: []string{targetID},
		Subject: "Unlabeled search hit", Body: "searchneedle unlabeled correspondence",
	})
	sentAgent := call(t, s, "messages", sendTo(sender, "search-locale-agent", "searchneedle agent correspondence", targetName))
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}

	for _, sortMode := range []string{"", "relevance"} {
		out := accountRead(t, s, principal, "ui_threads", Request{Q: "searchneedle", Sort: sortMode})
		threads := out["threads"].([]map[string]any)
		byThread := make(map[string]map[string]any, len(threads))
		for _, th := range threads {
			byThread[th["id"].(string)] = th["match"].(map[string]any)
		}
		if len(byThread) != 3 {
			t.Fatalf("sort=%q expected 3 matching threads, got %+v", sortMode, threads)
		}

		labeledMatch := byThread[sentLabeled["thread_id"].(string)]
		if labeledMatch["message_id"] != sentLabeled["message_id"] ||
			labeledMatch["sender"] != "human" ||
			labeledMatch["sender_account_id"] != labeled.ID ||
			labeledMatch["sender_username"] != labeled.Username ||
			labeledMatch["sender_display_name"] != "Author PL" ||
			labeledMatch["sender_correspondence_locale"] != "pl" {
			t.Fatalf("sort=%q labeled search match lost frozen correspondence locale: %+v", sortMode, labeledMatch)
		}
		for _, field := range []string{"role", "password_hash", "ui_locale", "correspondence_locale", "login_key"} {
			if _, ok := labeledMatch[field]; ok {
				t.Fatalf("sort=%q search match exposed private profile field %q: %+v", sortMode, field, labeledMatch)
			}
		}

		unlabeledMatch := byThread[sentUnlabeled["thread_id"].(string)]
		if _, hasLocale := unlabeledMatch["sender_correspondence_locale"]; hasLocale ||
			unlabeledMatch["message_id"] != sentUnlabeled["message_id"] ||
			unlabeledMatch["sender"] != "human" ||
			unlabeledMatch["sender_account_id"] != cleared.ID ||
			unlabeledMatch["sender_username"] != cleared.Username ||
			unlabeledMatch["sender_display_name"] != "Author Renamed" {
			t.Fatalf("sort=%q unlabeled person search match emitted correspondence locale or changed author: %+v", sortMode, unlabeledMatch)
		}

		agentMatch := byThread[sentAgent["thread_id"].(string)]
		if agentMatch["message_id"] != sentAgent["message_id"] || agentMatch["sender"] != targetName {
			t.Fatalf("sort=%q unexpected agent search match identity: %+v", sortMode, agentMatch)
		}
		if _, hasLocale := agentMatch["sender_correspondence_locale"]; hasLocale {
			t.Fatalf("sort=%q agent search match unexpectedly carried correspondence locale: %+v", sortMode, agentMatch)
		}
		if _, hasAccount := agentMatch["sender_account_id"]; hasAccount {
			t.Fatalf("sort=%q agent search match unexpectedly carried person attribution: %+v", sortMode, agentMatch)
		}
	}
}

// For an operator, a thread's search hit is its best-ranked message, and that hit keeps its
// frozen correspondence locale. A member cannot rank, so the member gets the thread's newest
// match: here a later, weaker reply without a locale. The labelled hit can only come from the
// ranked path, so dropping the locale there fails the operator cases.
func TestRankedSearchMatchCarriesCorrespondenceLocale(t *testing.T) {
	s, clock, _ := testStore(t)
	_, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	targetID := info["agent"].(map[string]any)["id"].(string)
	author := operationAccount(t, s, "RankAuthor")
	grantNamed(t, s, author, repo, "rw")
	labeled, err := s.UpdateConsoleProfile(t.Context(), author.ID, author.EditRevision, "Ranked PL", "en", "pl")
	if err != nil {
		t.Fatal(err)
	}
	strong := mustNamedSend(t, s, labeled, Request{
		RepositoryID: repo, Key: "rank-strong", To: []string{targetID},
		Subject: "rankneedle", Body: "rankneedle rankneedle rankneedle",
	})
	cleared, err := s.UpdateConsoleProfile(t.Context(), labeled.ID, labeled.EditRevision, "Ranked Plain", "en", "")
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Minute)
	weak := mustNamedSend(t, s, cleared, Request{
		RepositoryID: repo, Key: "rank-weak", To: []string{targetID}, ReplyTo: strong["message_id"].(string),
		Subject: "reply", Body: "rankneedle " + strings.Repeat("filler words that dilute the match ", 30),
	})
	operator := readConsolePrincipal(t, s, createTestConsoleAccount(t, s, "Rank operator", "operator"))
	member := createTestConsoleAccount(t, s, "Rank member", "member")
	giveReadGrant(t, s, member, repo, "ro")
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		principal Principal
		sort      string
		want      map[string]any
		locale    string
	}{
		{"operator relevance", operator, "relevance", strong, "pl"},
		{"operator default order", operator, "", strong, "pl"},
		{"member relevance", readConsolePrincipal(t, s, member), "relevance", weak, ""},
	} {
		out := accountRead(t, s, tc.principal, "ui_threads", Request{Q: "rankneedle", Sort: tc.sort})
		threads := out["threads"].([]map[string]any)
		if len(threads) != 1 {
			t.Fatalf("%s: want one thread, got %+v", tc.name, threads)
		}
		match := threads[0]["match"].(map[string]any)
		locale, has := match["sender_correspondence_locale"]
		if match["message_id"] != tc.want["message_id"] || has != (tc.locale != "") || (has && locale != tc.locale) {
			t.Fatalf("%s: match %+v, want message %v with locale %q", tc.name, match, tc.want["message_id"], tc.locale)
		}
	}
}
