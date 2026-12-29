package store

import (
	"context"
	"database/sql"
	"slices"
	"testing"
)

const removeMessageScopeSchema = removeRepositorySearchCapture + `
DROP TABLE IF EXISTS RepositorySearchIndex;
DROP TABLE IF EXISTS RepositorySearchChange;
DROP TABLE IF EXISTS RepositorySearchDrop;
DELETE FROM FeatureEpoch WHERE feature='repository_search';
DROP TRIGGER IF EXISTS message_scope_message_insert;
DROP TRIGGER IF EXISTS message_scope_message_update;
DROP TRIGGER IF EXISTS message_scope_delivery_insert;
DROP TRIGGER IF EXISTS message_scope_delivery_update;
DROP TRIGGER IF EXISTS message_scope_delivery_delete;
DROP TRIGGER IF EXISTS message_scope_agent_move;
DROP TABLE IF EXISTS MessageScope;
DROP TABLE IF EXISTS MessageArrival;
`

func TestMessageScopeBackfillsSchema51(t *testing.T) {
	s, clock, file := testStore(t)
	sender, origin := seedMessageScopeRepositories(t, s)
	execAll(t, s, removeMessageScopeSchema, "PRAGMA user_version=51")

	// A clock correction between writes leaves the insertion order intact.
	now := clock.Now().UnixMilli()
	insertMessageScopeFixture(t, s, sender, "broadcast", origin, "original-thread", now)
	insertMessageScopeFixture(t, s, sender, "origin-only", origin, nil, now+1)
	insertMessageScopeFixture(t, s, sender, "recipient-only", nil, nil, now-1)
	insertMessageScopeFixture(t, s, sender, "unscoped", nil, nil, now)
	execAll(t, s, `INSERT INTO Delivery(id,message_id,recipient_agent_id) VALUES
 ('broadcast-one','broadcast','recipient-one'),('broadcast-two','broadcast','recipient-two'),
 ('broadcast-three','broadcast','recipient-three'),('only-delivery','recipient-only','recipient-three')`)
	execMessageScopeFixture(t, s, "INSERT INTO Delivery(id,message_id,recipient_agent_id) VALUES('broadcast-origin','broadcast',?)",
		agentOf(t, s, sender))

	s = restart(t, s, file, clock)
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version < 52 {
		t.Fatalf("opened schema %d, want at least 52: %v", version, err)
	}
	assertMessageScope(t, s.db, "broadcast", origin, "receivers", "other")
	assertMessageScope(t, s.db, "origin-only", origin)
	assertMessageScope(t, s.db, "recipient-only", "other")
	assertMessageScope(t, s.db, "unscoped")
	var arrivals string
	if err := s.db.QueryRow(`SELECT group_concat(message_id, ',') FROM
 (SELECT message_id FROM MessageArrival ORDER BY seq)`).Scan(&arrivals); err != nil {
		t.Fatal(err)
	}
	if want := "broadcast,origin-only,recipient-only,unscoped"; arrivals != want {
		t.Errorf("backfilled arrival order = %q, want %q", arrivals, want)
	}

	for _, columns := range []string{"repository_id,created_ms,message_id", "repository_id,thread_id,created_ms"} {
		if n := count(t, s, `SELECT COUNT(*) FROM pragma_index_list('MessageScope') AS indexes
 WHERE (SELECT group_concat(name, ',') FROM
  (SELECT name FROM pragma_index_info(indexes.name) ORDER BY seqno))=?`, columns); n != 1 {
			t.Errorf("MessageScope has %d indexes with ordered columns (%s), want 1", n, columns)
		}
	}
}

func TestMessageScopeFollowsLegacyDeliveryChanges(t *testing.T) {
	s, clock, _ := testStore(t)
	sender, origin := seedMessageScopeRepositories(t, s)
	insertMessageScopeFixture(t, s, sender, "before", origin, "thread", clock.Now().UnixMilli())
	insertMessageScopeFixture(t, s, sender, "after", origin, "thread", clock.Now().UnixMilli()+10)
	assertMessageScope(t, s.db, "before", origin)
	execAll(t, s, `INSERT INTO Delivery(id,message_id,recipient_agent_id) VALUES
 ('first','before','recipient-one'),('second','before','recipient-two')`)
	assertMessageScope(t, s.db, "before", origin, "receivers")

	execAll(t, s, "UPDATE Delivery SET recipient_agent_id='recipient-three' WHERE id='first'")
	assertMessageScope(t, s.db, "before", origin, "receivers", "other")
	execAll(t, s, "DELETE FROM Delivery WHERE id='second'")
	assertMessageScope(t, s.db, "before", origin, "other")
	execAll(t, s, "UPDATE Delivery SET message_id='after' WHERE id='first'")
	assertMessageScope(t, s.db, "before", origin)
	assertMessageScope(t, s.db, "after", origin, "other")

	execMessageScopeFixture(t, s, "UPDATE Delivery SET recipient_agent_id=? WHERE id='first'", agentOf(t, s, sender))
	assertMessageScope(t, s.db, "after", origin)
	execAll(t, s, "DELETE FROM Delivery WHERE id='first'")
	assertMessageScope(t, s.db, "after", origin)
}

func TestMessageScopeFollowsLegacyAgentAndMessageMoves(t *testing.T) {
	s, clock, _ := testStore(t)
	sender, origin := seedMessageScopeRepositories(t, s)
	insertMessageScopeFixture(t, s, sender, "first", origin, "before", clock.Now().UnixMilli())
	insertMessageScopeFixture(t, s, sender, "second", origin, nil, clock.Now().UnixMilli())
	execAll(t, s, `INSERT INTO Delivery(id,message_id,recipient_agent_id) VALUES
 ('first-one','first','recipient-one'),('first-two','first','recipient-two'),('second-one','second','recipient-one')`)

	execAll(t, s, "UPDATE Agent SET repository_id='other' WHERE id='recipient-one'")
	assertMessageScope(t, s.db, "first", origin, "receivers", "other")
	assertMessageScope(t, s.db, "second", origin, "other")
	execMessageScopeFixture(t, s, "UPDATE Agent SET repository_id=? WHERE id='recipient-two'", origin)
	assertMessageScope(t, s.db, "first", origin, "other")

	execAll(t, s, "UPDATE Message SET repository_id='other',thread_id=NULL,created_ms=created_ms+1 WHERE id='first'")
	assertMessageScope(t, s.db, "first", origin, "other")
	execAll(t, s, "UPDATE Message SET repository_id=NULL,thread_id='later',created_ms=created_ms+1 WHERE id='second'")
	assertMessageScope(t, s.db, "second", "other")
	execAll(t, s, "DELETE FROM Delivery WHERE id='first-two'")
	assertMessageScope(t, s.db, "first", "other")
}

func TestMessageScopeWritesAreAtomicAndReferencesCascade(t *testing.T) {
	s, clock, _ := testStore(t)
	sender, origin := seedMessageScopeRepositories(t, s)
	insertMessageScopeFixture(t, s, sender, "message", origin, "thread", clock.Now().UnixMilli())

	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), "INSERT INTO Delivery(id,message_id,recipient_agent_id) VALUES('rolled-back','message','recipient-one')"); err != nil {
		t.Fatal(err)
	}
	assertMessageScope(t, tx, "message", origin, "receivers")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	assertMessageScope(t, s.db, "message", origin)
	if n := count(t, s, "SELECT COUNT(*) FROM Delivery WHERE id='rolled-back'"); n != 0 {
		t.Fatalf("rollback left %d deliveries", n)
	}

	const copyScope = `INSERT INTO MessageScope(message_id,repository_id,thread_id,created_ms,arrival_seq)
 SELECT m.id,?,m.thread_id,m.created_ms,a.seq FROM Message m JOIN MessageArrival a ON a.message_id=m.id WHERE m.id='message'`
	if _, err := s.db.Exec(copyScope, origin); err == nil {
		t.Fatal("MessageScope accepted a duplicate message/repository pair")
	}
	// Give a scope row no other reference to its repository so the FK action is observable.
	execMessageScopeFixture(t, s, copyScope, "spare")
	assertMessageScope(t, s.db, "message", origin, "spare")
	execAll(t, s, "DELETE FROM Repository WHERE id='spare'")
	assertMessageScope(t, s.db, "message", origin)
	execAll(t, s, "DELETE FROM Message WHERE id='message'")
	assertMessageScope(t, s.db, "message")
}

func TestMessageScopeFollowsMergeAndForget(t *testing.T) {
	s, _, _ := testStore(t)
	destination, into, source, from := mergeSplit(t, s)
	intoID, fromID := into["repository_id"].(string), from["repository_id"].(string)
	incoming := call(t, s, "messages", sendTo(source, "incoming", "from the source", agentName(into)))["message_id"].(string)
	outgoing := call(t, s, "messages", sendTo(destination, "outgoing", "to the source", agentName(from)))["message_id"].(string)
	assertMessageScope(t, s.db, incoming, fromID, intoID)
	assertMessageScope(t, s.db, outgoing, fromID, intoID)

	call(t, s, "merge", mergeRequest(fromID, intoID, false))
	assertMessageScope(t, s.db, incoming, intoID)
	assertMessageScope(t, s.db, outgoing, intoID)

	_, external := ended(t, s, "scope-external")
	externalID := external["repository_id"].(string)
	shared := call(t, s, "messages", sendTo(destination, "shared", "across repos", agentName(external)))["message_id"].(string)
	assertMessageScope(t, s.db, shared, intoID, externalID)
	call(t, s, "forget", Request{RepositoryID: externalID})
	assertMessageScope(t, s.db, shared, intoID)

	call(t, s, "end", source)
	call(t, s, "forget", Request{Agent: agentName(from)})
	assertMessageScope(t, s.db, incoming)
	assertMessageScope(t, s.db, outgoing, intoID)
}

func seedMessageScopeRepositories(t *testing.T, s *Store) (Request, string) {
	t.Helper()
	sender, registered := session(t, s, 1)
	execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES ('receivers','r'),('other','o'),('spare','s')`,
		`INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot) VALUES
 ('recipient-one','recipient-one','receivers','demo','codex','/one',1),
 ('recipient-two','recipient-two','receivers','demo','codex','/two',1),
 ('recipient-three','recipient-three','other','demo','codex','/three',1)`)
	return sender, registered["repository_id"].(string)
}

func insertMessageScopeFixture(t *testing.T, s *Store, sender Request, id string, repository, thread any, createdMS int64) {
	t.Helper()
	execMessageScopeFixture(t, s, `INSERT INTO Message(id,sender_execution_id,repository_id,thread_id,subject,body,created_ms)
 VALUES(?,?,?,?,'Subject','Body',?)`, id, sender.ExecutionID, repository, thread, createdMS)
}

func execMessageScopeFixture(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

type messageScopeQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func assertMessageScope(t *testing.T, db messageScopeQueryer, id string, repositories ...string) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `SELECT scope.repository_id,
 scope.thread_id IS message.thread_id AND scope.created_ms=message.created_ms AND scope.arrival_seq IS arrival.seq
 FROM MessageScope scope LEFT JOIN Message message ON message.id=scope.message_id
 LEFT JOIN MessageArrival arrival ON arrival.message_id=scope.message_id
 WHERE scope.message_id=? ORDER BY scope.repository_id`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var repository string
		var metadataMatches bool
		if err := rows.Scan(&repository, &metadataMatches); err != nil {
			t.Fatal(err)
		}
		if !metadataMatches {
			t.Errorf("message %q scope %q did not mirror its thread, creation time, and arrival sequence", id, repository)
		}
		got = append(got, repository)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(repositories)
	if !slices.Equal(got, repositories) {
		t.Fatalf("message %q scoped to %v, want %v", id, got, repositories)
	}
}
