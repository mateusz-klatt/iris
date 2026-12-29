package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestRepositorySearchIndexSkipsEmptyRepository(t *testing.T) {
	s, _, _ := testStore(t)
	_, agent := session(t, s, 1)
	repo := agent["repository_id"].(string)
	if _, err := s.buildRepositorySearchBatch(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM RepositorySearchIndex WHERE repository_id=?", repo); n != 0 {
		t.Fatalf("empty repository has %d index catalog entries, want 0", n)
	}
}

func TestRepositorySearchIndexBuildsExistingMailInBatches(t *testing.T) {
	s, clock, _ := testStore(t)
	sender, agent := session(t, s, 1)
	repo := agent["repository_id"].(string)
	// Seed existing mail through the schema so the first build must read the stored scope.
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<251)
 INSERT INTO Message(id,sender_execution_id,repository_id,thread_id,subject,body,created_ms)
 SELECT printf('garden-%03d',i),?,?,printf('garden-%03d',i),'Garden note','Tomatoes and thyme',? FROM n`,
		sender.ExecutionID, repo, clock.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	build := func(rows int, wantReady bool) int64 {
		t.Helper()
		changes := s.Changes()
		ready, err := s.buildRepositorySearchBatch(t.Context(), repo)
		if err != nil || ready != wantReady {
			t.Fatalf("build with %d indexed rows = %t, %v, want %t", rows, ready, err, wantReady)
		}
		select {
		case <-changes:
			t.Fatal("repository index build woke mail streams")
		default:
		}
		id, storedReady := testRepositorySearchCatalog(t, s, repo)
		if storedReady != wantReady {
			t.Fatalf("catalog ready after %d rows = %t, want %t", rows, storedReady, wantReady)
		}
		if n := count(t, s, "SELECT COUNT(*) FROM MessageScope WHERE repository_id=? AND search_indexed=1", repo); n != rows {
			t.Errorf("indexed scope = %d, want %d", n, rows)
		}
		table, _ := repositorySearchNames(id)
		if n := count(t, s, "SELECT COUNT(*) FROM "+table+" WHERE "+table+" MATCH ?", "thyme"); n != rows {
			t.Errorf("garden messages found = %d, want %d", n, rows)
		}
		return id
	}
	id := build(250, false)
	newMail := call(t, s, "messages", sendTo(sender, "garden-update", "New thyme cuttings", agentName(agent)))["message_id"].(string)
	assertRepositorySearchHits(t, s, id, "cuttings", newMail)
	build(252, true)
	if again := build(252, true); again != id {
		t.Fatalf("rebuilding a ready repository changed its catalog ID from %d to %d", id, again)
	}
	assertRepositorySearchIntegrity(t, s, id)
}

func TestRepositorySearchIndexFollowsCommittedDeliveryAndForget(t *testing.T) {
	s, _, _ := testStore(t)
	sender, origin := seedMessageScopeRepositories(t, s)
	anchor := call(t, s, "messages", sendTo(sender, "calendar", "Calendar planning notes", "recipient-one", "recipient-three"))["message_id"].(string)
	from := buildReadyRepositorySearch(t, s, origin)
	readers := buildReadyRepositorySearch(t, s, "receivers")
	other := buildReadyRepositorySearch(t, s, "other")

	newSender, newSenderInfo := session(t, s, 2)
	message := call(t, s, "messages", sendTo(newSender, "agenda", "Agenda for Tuesday", "recipient-one"))
	id := message["message_id"].(string)
	delivery := firstDelivery(message)["id"].(string)
	assertRepositorySearchHits(t, s, from, "agenda", id)
	assertRepositorySearchHits(t, s, readers, "agenda", id)

	const move = "UPDATE Delivery SET recipient_agent_id=? WHERE id=?"
	func() {
		ctx := t.Context()
		conn, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, move, "recipient-three", delivery); err != nil {
			t.Fatal(err)
		}
		var pending int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM RepositorySearchChange").Scan(&pending); err != nil || pending != 2 {
			t.Fatalf("pending scope changes = %d, %v, want both sides of the move", pending, err)
		}
		if _, err := conn.ExecContext(ctx, "COMMIT"); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
			t.Fatalf("commit without applying index changes = %v, want a foreign-key constraint failure", err)
		}
		if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
	}()
	assertRepositorySearchHits(t, s, readers, "agenda", id)
	assertRepositorySearchIntegrity(t, s, readers)
	assertRepositorySearchIntegrity(t, s, other)

	if err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
		_, err := tx.exec(move, "recipient-three", delivery)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertRepositorySearchHits(t, s, readers, "agenda")
	assertRepositorySearchHits(t, s, other, "agenda", id)
	assertRepositorySearchHits(t, s, from, "agenda", id)

	// Losing and regaining membership in the same commit replaces the
	// original posting once, even when the message text changes in between.
	if err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
		if _, err := tx.exec(move, "recipient-one", delivery); err != nil {
			return err
		}
		if _, err := tx.exec("UPDATE Message SET body='Agenda for Wednesday' WHERE id=?", id); err != nil {
			return err
		}
		_, err := tx.exec(move, "recipient-three", delivery)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertRepositorySearchHits(t, s, readers, "wednesday")
	for _, index := range []int64{from, other} {
		assertRepositorySearchHits(t, s, index, "tuesday")
		assertRepositorySearchHits(t, s, index, "wednesday", id)
		assertRepositorySearchIntegrity(t, s, index)
	}

	call(t, s, "end", newSender)
	call(t, s, "forget", Request{Agent: agentName(newSenderInfo)})
	for _, index := range []int64{from, readers, other} {
		assertRepositorySearchHits(t, s, index, "agenda")
		assertRepositorySearchHits(t, s, index, "calendar", anchor)
		assertRepositorySearchIntegrity(t, s, index)
	}
}

func TestRepositorySearchIndexRebuildsDestinationAfterMerge(t *testing.T) {
	s, _, _ := testStore(t)
	a, ar, b, br := mergeSplit(t, s)
	into, from := ar["repository_id"].(string), br["repository_id"].(string)
	first := call(t, s, "messages", sendTo(a, "dest-orchard", "Orchard visit", agentName(ar)))["message_id"].(string)
	second := call(t, s, "messages", sendTo(b, "source-orchard", "Orchard volunteer sign-up", agentName(br)))["message_id"].(string)
	shared := call(t, s, "messages", sendTo(b, "shared-orchard", "Orchard meeting notes", agentName(ar)))["message_id"].(string)
	destIndex := buildReadyRepositorySearch(t, s, into)
	sourceIndex := buildReadyRepositorySearch(t, s, from)
	assertRepositorySearchHits(t, s, destIndex, "orchard", first, shared)
	assertRepositorySearchHits(t, s, sourceIndex, "orchard", second, shared)

	call(t, s, "merge", mergeRequest(from, into, false))
	if n := count(t, s, "SELECT COUNT(*) FROM RepositorySearchIndex WHERE repository_id IN (?,?)", from, into); n != 0 {
		t.Fatalf("merged repositories still have %d catalog entries", n)
	}
	for _, index := range []int64{destIndex, sourceIndex} {
		table, view := repositorySearchNames(index)
		if n := count(t, s, "SELECT COUNT(*) FROM sqlite_schema WHERE name IN (?,?)", table, view); n != 0 {
			t.Fatalf("merged index %d still has %d search schema objects", index, n)
		}
	}
	merged := buildReadyRepositorySearch(t, s, into)
	assertRepositorySearchHits(t, s, merged, "orchard", first, second, shared)
	assertRepositorySearchIntegrity(t, s, merged)
}

func TestRepositorySearchIndexDropsForgottenRepository(t *testing.T) {
	s, discarded, discardInfo, retained, retainInfo := crossRepo(t)
	discardRepo, retainRepo := discardInfo["repository_id"].(string), retainInfo["repository_id"].(string)
	removed := call(t, s, "messages", sendTo(discarded, "old-recipe", "Bread recipe from the old kitchen", agentName(retainInfo)))["message_id"].(string)
	shared := call(t, s, "messages", sendTo(retained, "shared-recipe", "Bread recipe shared with the old kitchen", agentName(discardInfo)))["message_id"].(string)
	own := call(t, s, "messages", sendTo(retained, "own-recipe", "Bread recipe for tomorrow", agentName(retainInfo)))["message_id"].(string)
	discardIndex := buildReadyRepositorySearch(t, s, discardRepo)
	retainIndex := buildReadyRepositorySearch(t, s, retainRepo)
	assertRepositorySearchHits(t, s, discardIndex, "bread", removed, shared)
	assertRepositorySearchHits(t, s, retainIndex, "bread", removed, shared, own)

	table, view := repositorySearchNames(discardIndex)
	const objects = "SELECT COUNT(*) FROM sqlite_schema WHERE name IN (?,?) OR name GLOB ?"
	if n := count(t, s, objects, table, view, table+"_*"); n < 3 {
		t.Fatalf("index has %d schema objects, want its table, view and shadow tables", n)
	}

	call(t, s, "end", discarded)
	call(t, s, "forget", Request{RepositoryID: discardRepo})
	if n := count(t, s, "SELECT COUNT(*) FROM RepositorySearchIndex WHERE repository_id=?", discardRepo); n != 0 {
		t.Fatalf("forgotten repository still has %d search catalog entries", n)
	}
	if n := count(t, s, objects, table, view, table+"_*"); n != 0 {
		t.Fatalf("forgotten repository still has %d search schema objects", n)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM Message WHERE id=?", removed); n != 0 {
		t.Fatalf("forgotten repository's message still has %d durable rows", n)
	}
	if id, ready := testRepositorySearchCatalog(t, s, retainRepo); id != retainIndex || !ready {
		t.Fatalf("retained repository index = %d, ready %t, want %d and ready", id, ready, retainIndex)
	}
	assertMessageScope(t, s.db, shared, retainRepo)
	assertRepositorySearchHits(t, s, retainIndex, "bread", shared, own)
	assertRepositorySearchIntegrity(t, s, retainIndex)
}

func buildReadyRepositorySearch(t *testing.T, s *Store, repo string) int64 {
	t.Helper()
	if ready, err := s.buildRepositorySearchBatch(t.Context(), repo); err != nil || !ready {
		t.Fatalf("build %s = %t, %v, want ready", repo, ready, err)
	}
	id, ready := testRepositorySearchCatalog(t, s, repo)
	if !ready {
		t.Fatalf("catalog for %s is still building", repo)
	}
	return id
}

func testRepositorySearchCatalog(t *testing.T, s *Store, repo string) (int64, bool) {
	t.Helper()
	var id int64
	var ready bool
	if err := s.db.QueryRow("SELECT id,ready FROM RepositorySearchIndex WHERE repository_id=?", repo).Scan(&id, &ready); err != nil {
		t.Fatal(err)
	}
	return id, ready
}

func assertRepositorySearchHits(t *testing.T, s *Store, index int64, term string, want ...string) {
	t.Helper()
	table, _ := repositorySearchNames(index)
	q := fmt.Sprintf(`SELECT COALESCE(a.message_id,'') FROM %[1]s
 LEFT JOIN MessageArrival a ON a.seq=%[1]s.rowid WHERE %[1]s MATCH ? ORDER BY a.message_id`, table)
	rows, err := s.db.Query(q, term)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var message string
		if err := rows.Scan(&message); err != nil {
			t.Fatal(err)
		}
		got = append(got, message)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("index %d matches for %q = %v, want %v", index, term, got, want)
	}
}

func assertRepositorySearchIntegrity(t *testing.T, s *Store, index int64) {
	t.Helper()
	if n := count(t, s, `SELECT (SELECT COUNT(*) FROM RepositorySearchChange)+(SELECT COUNT(*) FROM RepositorySearchDrop)`); n != 0 {
		t.Fatalf("index %d: %d pending changes after transaction", index, n)
	}
	table, _ := repositorySearchNames(index)
	if _, err := s.db.Exec("INSERT INTO " + table + "(" + table + ",rank) VALUES('integrity-check',1)"); err != nil {
		t.Fatalf("index %d integrity: %v", index, err)
	}
}
