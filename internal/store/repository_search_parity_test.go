package store

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

type repositorySearchHit struct {
	message, thread, snippet string
}

// Each thread has one hit. Its snippet fits in full and the term occurs only
// in the body, so the expected result needs no tokenizer or ranking logic.
func sendSearchHit(t *testing.T, s *Store, from Request, to, label string) repositorySearchHit {
	t.Helper()
	body := "quartz " + label
	out := historySend(t, s, from, to, label, "", "Release", body)
	return repositorySearchHit{out["message_id"].(string), out["thread_id"].(string), body}
}

func checkSearchPage(t *testing.T, s *Store, p Principal, op string, r Request, want ...repositorySearchHit) string {
	t.Helper()
	page := accountRead(t, s, p, op, r)
	var got []repositorySearchHit
	if op == "ui_threads" {
		for _, row := range page["threads"].([]map[string]any) {
			m := row["match"].(map[string]any)
			got = append(got, repositorySearchHit{m["message_id"].(string), row["id"].(string), m["snippet"].(string)})
		}
	} else {
		for _, m := range page["results"].([]map[string]any) {
			got = append(got, repositorySearchHit{m["message_id"].(string), m["thread_id"].(string), m["snippet"].(string)})
		}
	}
	n := min(len(want), r.Limit)
	if !slices.Equal(got, want[:n]) {
		t.Fatalf("%s (limit %d) = %+v, want %+v", op, r.Limit, got, want[:n])
	}
	next, _ := page["next"].(string)
	if (next != "") != (n < len(want)) {
		t.Fatalf("%s cursor after %d of %d results = %v", op, n, len(want), page["next"])
	}
	return next
}

func checkSearchOrder(t *testing.T, s *Store, p Principal, op, order string, want []repositorySearchHit) {
	t.Helper()
	for _, limit := range []int{1, 2, len(want)} {
		r := Request{Q: "quartz", Limit: limit, Sort: order}
		for offset := 0; offset < len(want); offset += limit {
			r.Before = checkSearchPage(t, s, p, op, r, want[offset:]...)
		}
	}
}

func TestRepositorySearchPages(t *testing.T) {
	s, a, ao, b, bo := crossRepo(t)
	s.setRepositorySearchReads(true)
	c, co := thirdReadRepository(t, s, "third")
	_, other := thirdReadRepository(t, s, "fourth")
	clock := s.clock.(*fakeClock)
	left, right := ao["repository_id"].(string), bo["repository_id"].(string)
	one := createTestConsoleAccount(t, s, "One grant", "member")
	both := createTestConsoleAccount(t, s, "Two grants", "member")
	giveReadGrant(t, s, one, left, "ro")
	giveReadGrant(t, s, both, left, "ro")
	giveReadGrant(t, s, both, right, "rw")
	operator := createTestConsoleAccount(t, s, "All mail", "operator")

	// The first and last hits belong to both grants. The middle three share
	// a millisecond, with one belonging to neither grant.
	root := sendSearchHit(t, s, a, agentName(bo), "quartz quartz earliest")
	clock.advance(time.Millisecond)
	x := sendSearchHit(t, s, a, agentName(co), "left")
	y := sendSearchHit(t, s, b, agentName(co), "right")
	z := sendSearchHit(t, s, c, agentName(other), "outside")
	clock.advance(time.Millisecond)
	historySend(t, s, b, agentName(ao), "reply", root.message, "Re: Release", "Ready for review")
	clock.advance(time.Millisecond)
	newest := sendSearchHit(t, s, a, agentName(bo), "latest")
	for _, info := range []map[string]any{ao, bo, co, other} {
		buildReadyRepositorySearch(t, s, info["repository_id"].(string))
	}

	for _, tc := range []struct {
		reader ConsoleAccount
		ties   []repositorySearchHit
		sort   string
	}{
		{operator, []repositorySearchHit{x, y, z}, "newest"},
		{one, []repositorySearchHit{x}, "newest"},
		{both, []repositorySearchHit{x, y}, "relevance"}, // Members always get newest first.
	} {
		t.Run(tc.reader.Username, func(t *testing.T) {
			p := readConsolePrincipal(t, s, tc.reader)
			slices.SortFunc(tc.ties, func(a, b repositorySearchHit) int { return strings.Compare(b.message, a.message) })
			messages := append([]repositorySearchHit{newest}, tc.ties...)
			checkSearchOrder(t, s, p, "ui_message_search", "", append(messages, root))

			// A later reply with no match lifts the thread but leaves the
			// excerpt and the position in message search alone.
			slices.SortFunc(tc.ties, func(a, b repositorySearchHit) int { return strings.Compare(b.thread, a.thread) })
			threads := append([]repositorySearchHit{newest, root}, tc.ties...)
			checkSearchOrder(t, s, p, "ui_threads", tc.sort, threads)
		})
	}

	// The root is a stronger match than the latest thread. Only the operator
	// can rank across the whole corpus.
	ranked := accountRead(t, s, readConsolePrincipal(t, s, operator), "ui_threads", Request{Q: "quartz", Sort: "relevance", Limit: 1})
	top := ranked["threads"].([]map[string]any)
	if len(top) != 1 || top[0]["id"] != root.thread {
		t.Fatalf("first thread by relevance = %v, want %s", top, root.thread)
	}

	// Keep the anchor visible while replacing one grant between pages.
	p := readConsolePrincipal(t, s, one)
	r := Request{Q: "quartz", Limit: 1}
	messages := checkSearchPage(t, s, p, "ui_message_search", r, newest, x, root)
	threads := checkSearchPage(t, s, p, "ui_threads", r, newest, root, x)
	if _, err := s.db.Exec("UPDATE ConsoleRepositoryAccess SET repository_id=? WHERE account_id=?", right, one.ID); err != nil {
		t.Fatal(err)
	}
	r.Limit, r.Before = 2, messages
	checkSearchPage(t, s, p, "ui_message_search", r, y, root)
	r.Before = threads
	checkSearchPage(t, s, p, "ui_threads", r, root, y)
}

func TestRepositorySearchToYou(t *testing.T) {
	f := newPersonFixture(t)
	f.s.setRepositorySearchReads(true)
	send := func(key, recipient string) map[string]any {
		t.Helper()
		f.s.clock.(*fakeClock).advance(time.Millisecond)
		return f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: key, People: []string{recipient}, Body: "quartz"})
	}
	first := send("first", f.reader.ID)
	second := send("second", f.reader.ID)
	other := send("other", f.operator.ID)
	buildReadyRepositorySearch(t, f.s, f.repoA)
	hit := func(m map[string]any) repositorySearchHit {
		return repositorySearchHit{m["message_id"].(string), m["thread_id"].(string), "quartz"}
	}
	p := readConsolePrincipal(t, f.s, f.reader)
	r := Request{Q: "quartz", Limit: 3}
	checkSearchPage(t, f.s, p, "ui_threads", r, hit(other), hit(second), hit(first))
	r.ToYou, r.Unread, r.Limit = true, true, 1
	r.Before = checkSearchPage(t, f.s, p, "ui_threads", r, hit(second), hit(first))
	// Reading the anchor between requests must not skip the next unread thread.
	f.read(t, f.reader, second, f.repoA)
	checkSearchPage(t, f.s, p, "ui_threads", r, hit(first))
	r.Before, r.RepositoryID = "", f.repoA
	checkSearchPage(t, f.s, p, "ui_threads", r, hit(first))
	r.Unread = false
	checkSearchPage(t, f.s, p, "ui_threads", r, hit(second), hit(first))
}

func TestRepositorySearchFollowsMailboxHandover(t *testing.T) {
	s, _, _ := testStore(t)
	s.setRepositorySearchReads(true)
	sender, origin := thirdReadRepository(t, s, "sender")
	_, first := session(t, s, 9)
	fallback, stray := mcpFallback(t, s, 4242)
	last := call(t, s, "sessions", Request{
		Client: "claude", Host: "host", SessionID: "hook", Source: "hook", ClientPID: 4242, ClientPIDStartMS: 77,
		Cwd: "/repo/other", Worktree: "/repo/other", RemoteURL: "https://example.com/team/other.git", RootCommit: "other",
	})
	hook := Request{ExecutionID: last["execution_id"].(string), Generation: last["generation"].(int64)}

	// Give the destination an existing index. Only the delivery that moves
	// links the searched message to this repository.
	historySend(t, s, hook, agentName(first), "seed", "", "Schedule", "Next week")
	hit := sendSearchHit(t, s, sender, stray, "transferred")
	oldRepo, newRepo := first["repository_id"].(string), last["repository_id"].(string)
	before := buildReadyRepositorySearch(t, s, oldRepo)
	after := buildReadyRepositorySearch(t, s, newRepo)
	source := buildReadyRepositorySearch(t, s, origin["repository_id"].(string))
	member := func(repo string) Principal {
		t.Helper()
		reader := createTestConsoleAccount(t, s, "Reader "+repo, "member")
		giveReadGrant(t, s, reader, repo, "ro")
		return readConsolePrincipal(t, s, reader)
	}
	oldReader, newReader := member(oldRepo), member(newRepo)
	check := func(p Principal, index int64, want ...repositorySearchHit) {
		t.Helper()
		var ids []string
		for _, h := range want {
			ids = append(ids, h.message)
		}
		assertRepositorySearchHits(t, s, index, "quartz", ids...)
		assertRepositorySearchIntegrity(t, s, index)
		for _, op := range []string{"ui_message_search", "ui_threads"} {
			checkSearchPage(t, s, p, op, Request{Q: "quartz", Limit: 1}, want...)
		}
	}
	check(oldReader, before, hit)
	check(newReader, after)
	handOverTo(t, s, fallback, hook)
	check(oldReader, before)
	check(newReader, after, hit)
	assertRepositorySearchHits(t, s, source, "quartz", hit.message)

	oldRow := rowCount(t, s, "SELECT rowid FROM Message WHERE id=?", hit.message)
	call(t, s, "end", sender)
	call(t, s, "forget", Request{Agent: agentName(origin)})
	// Check before any later writer could have drained a leftover change.
	for _, index := range []int64{before, after, source} {
		assertRepositorySearchIntegrity(t, s, index)
		assertRepositorySearchHits(t, s, index, "quartz")
	}

	replacement := historySend(t, s, hook, agentName(first), "replacement", "", "Schedule", "Friday")
	if row := rowCount(t, s, "SELECT rowid FROM Message WHERE id=?", replacement["message_id"]); row != oldRow {
		t.Fatalf("fixture did not reuse forgotten row %d, got %d", oldRow, row)
	}
	for _, index := range []int64{before, after} {
		assertRepositorySearchHits(t, s, index, "friday", replacement["message_id"].(string))
	}
	check(oldReader, before)
	check(newReader, after)
	assertRepositorySearchHits(t, s, source, "quartz")
	assertRepositorySearchIntegrity(t, s, source)
	if n := count(t, s, "SELECT COUNT(*) FROM MessageSearch WHERE MessageSearch MATCH 'quartz'"); n != 0 {
		t.Fatalf("shared search still has %d forgotten hits", n)
	}
}

func TestRepositorySearchPagesAfterMerge(t *testing.T) {
	s, clock, _ := testStore(t)
	s.setRepositorySearchReads(true)
	a, ao, b, bo := mergeSplit(t, s)
	left, right := ao["repository_id"].(string), bo["repository_id"].(string)
	x := sendSearchHit(t, s, a, agentName(ao), "original")
	clock.advance(time.Millisecond)
	y := sendSearchHit(t, s, b, agentName(bo), "imported")
	clock.advance(time.Millisecond)
	z := sendSearchHit(t, s, b, agentName(ao), "shared")
	buildReadyRepositorySearch(t, s, left)
	buildReadyRepositorySearch(t, s, right)
	call(t, s, "merge", mergeRequest(right, left, false))
	// Merging requires grants to be absent on both repositories.
	reader := createTestConsoleAccount(t, s, "Merged reader", "member")
	giveReadGrant(t, s, reader, left, "ro")
	p := readConsolePrincipal(t, s, reader)
	// A merged catalog must be rebuilt before the member can search it.
	for _, op := range []string{"ui_message_search", "ui_threads"} {
		_, err := s.CallConsole(t.Context(), p, op, Request{Q: "quartz"})
		consoleError(t, err, "unavailable")
	}
	buildReadyRepositorySearch(t, s, left)
	for _, op := range []string{"ui_message_search", "ui_threads"} {
		checkSearchOrder(t, s, p, op, "", []repositorySearchHit{z, y, x})
	}
}

// Compare member excerpts and raw postings with the shared index restricted
// to one repository, for both a backfill and later writes.
func TestRepositorySearchExcerpts(t *testing.T) {
	s, a, ao, b, bo := crossRepo(t)
	s.setRepositorySearchReads(true)
	_, co := thirdReadRepository(t, s, "third")
	repo := ao["repository_id"].(string)
	historySend(t, s, a, agentName(bo), "before", "", "Résumé", "amber café")
	historySend(t, s, b, agentName(co), "elsewhere", "", "Amber", "another project")
	index := buildReadyRepositorySearch(t, s, repo)
	historySend(t, s, b, agentName(ao), "nul", "", "Title", "intro\x00 amber tail")
	historySend(t, s, a, agentName(bo), "bytes", "", "Notes", "intro\xff amber tail")
	historySend(t, s, a, agentName(bo), "subject", "", "Amber", "nothing here")
	for _, raw := range []string{"intro\x00 amber tail", "intro\xff amber tail"} {
		if n := count(t, s, "SELECT COUNT(*) FROM Message WHERE body=?", raw); n != 1 {
			t.Fatalf("stored %d copies of %q, want one", n, raw)
		}
	}
	operator := readConsolePrincipal(t, s, createTestConsoleAccount(t, s, "Reference reader", "operator"))
	page := accountRead(t, s, operator, "ui_message_search", Request{Q: "amber", RepositoryID: repo})
	want := page["results"].([]map[string]any)
	if len(want) != 4 {
		t.Fatalf("shared search returned %d results, want 4", len(want))
	}

	reader := createTestConsoleAccount(t, s, "Excerpt reader", "member")
	giveReadGrant(t, s, reader, repo, "ro")
	member := readConsolePrincipal(t, s, reader)
	scoped := accountRead(t, s, member, "ui_message_search", Request{Q: "amber"})
	if !reflect.DeepEqual(scoped, page) {
		t.Fatalf("member excerpts = %#v, operator for the same repository = %#v", scoped, page)
	}

	table, _ := repositorySearchNames(index)
	q := fmt.Sprintf(`SELECT a.message_id,snippet(%[1]s,-1,'','','…',16)
 FROM %[1]s JOIN MessageArrival a ON a.seq=%[1]s.rowid
 JOIN Message m ON m.id=a.message_id WHERE %[1]s MATCH ?
 ORDER BY m.created_ms DESC, m.id DESC`, table)
	rows, err := s.db.Query(q, literalMatch("amber"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for _, hit := range want {
		var id, snippet string
		if !rows.Next() {
			t.Fatalf("missing repository match for %v: %v", hit["message_id"], rows.Err())
		}
		if err := rows.Scan(&id, &snippet); err != nil {
			t.Fatal(err)
		}
		if id != hit["message_id"] || snippet != hit["snippet"] {
			t.Fatalf("repository hit = (%s, %q), shared hit = (%s, %q)", id, snippet, hit["message_id"], hit["snippet"])
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("unexpected result after last hit: %v", rows.Err())
	}
}

// The member sees the question through one grant and the reply through
// another. Only the question matches, and only the reply names the reviewer.
func TestRepositorySearchParticipantInAnotherRepository(t *testing.T) {
	s, writer, writers, _, reviewers := crossRepo(t)
	s.setRepositorySearchReads(true)
	relay, bridge := thirdReadRepository(t, s, "bridge")
	left, right := writers["repository_id"].(string), reviewers["repository_id"].(string)
	clock := s.clock.(*fakeClock)
	question := sendSearchHit(t, s, writer, agentName(bridge), "question")
	clock.advance(time.Millisecond)
	other := sendSearchHit(t, s, writer, agentName(bridge), "unrelated")
	clock.advance(time.Millisecond)
	historySend(t, s, relay, agentName(reviewers), "reply", question.message, "Answer", "I agree")
	buildReadyRepositorySearch(t, s, left)
	buildReadyRepositorySearch(t, s, right)

	member := createTestConsoleAccount(t, s, "Reviewer", "member")
	giveReadGrant(t, s, member, left, "ro")
	giveReadGrant(t, s, member, right, "ro")
	p := readConsolePrincipal(t, s, member)
	// The reply lifts this thread only when the view includes both grants.
	r := Request{Q: "quartz", Limit: 2}
	checkSearchPage(t, s, p, "ui_threads", r, question, other)
	r.RepositoryID = left
	checkSearchPage(t, s, p, "ui_threads", r, other, question)
	for _, op := range []string{"ui_message_search", "ui_threads"} {
		r := Request{Q: "quartz", Agent: agentName(reviewers), Limit: 1}
		checkSearchPage(t, s, p, op, r, question)
		for _, repo := range []string{left, right} {
			r.RepositoryID = repo
			checkSearchPage(t, s, p, op, r)
		}
	}
}
