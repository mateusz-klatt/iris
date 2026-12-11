package store

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// statementPages is how many database pages the reads among statements look at when run
// again on db, cached or not.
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
		if !strings.HasPrefix(strings.TrimSpace(st.SQL), "SELECT") && !strings.HasPrefix(strings.TrimSpace(st.SQL), "WITH") {
			continue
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

// A word that only mail hidden from the searcher holds costs its search what a word that
// occurs nowhere costs, so timing a search tells nothing about hidden mail (issue #665).
func TestSearchWorkDoesNotDependOnHiddenMail(t *testing.T) {
	tr := &sqlTracer{}
	path := t.TempDir() + "/hidden.db"
	s, err := openDatabase(path, newSyncFakeClock(time.Unix(1800000000, 0)), registerTraceDriver(tr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	// The statements run again on a connection that can count its pages.
	replay, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = replay.Close() }()
	// One connection, with the schema already read, so that only the statements count.
	replay.SetMaxOpenConns(1)
	if _, err = replay.Exec("SELECT COUNT(*) FROM sqlite_schema"); err != nil {
		t.Fatal(err)
	}
	agentRequest := func(session, worktree, remote string) (Request, map[string]any) {
		out := call(t, s, "sessions", Request{Client: "claude", Host: "home", SessionID: session, Cwd: worktree, Worktree: worktree, RemoteURL: remote, RootCommit: remote, Source: "hook"})
		return Request{ExecutionID: out["execution_id"].(string), Generation: out["generation"].(int64)}, out
	}
	searcher, searcherOut := agentRequest("a", "/src/iris", "https://github.com/team/iris.git")
	other, _ := agentRequest("b", "/src/sample", "https://github.com/team/sample.git")
	_, thirdOut := agentRequest("c", "/src/sample2", "https://github.com/team/sample.git")
	for i := range 3 {
		call(t, s, "messages", sendTo(searcher, fmt.Sprint("seen", i), "visible words", agentName(thirdOut)))
	}
	for i := range 300 {
		call(t, s, "messages", sendTo(other, fmt.Sprint("hidden", i), fmt.Sprint("secret hiddenword ", i), agentName(thirdOut)))
	}
	member := createTestConsoleAccount(t, s, "Member", "member")
	grantNamed(t, s, member, searcherOut["repository_id"].(string), "ro")
	principal := readConsolePrincipal(t, s, member)

	for name, search := range map[string]func(q string) map[string]any{
		"agent history": func(q string) map[string]any {
			r := searcher
			r.Q = q
			return call(t, s, "history", r)
		},
		"member message search": func(q string) map[string]any {
			return accountRead(t, s, principal, "ui_message_search", Request{Q: q})
		},
		"member thread search": func(q string) map[string]any {
			return accountRead(t, s, principal, "ui_threads", Request{Q: q})
		},
	} {
		t.Run(name, func(t *testing.T) {
			work := map[string]int{}
			for _, q := range []string{"hiddenword", "absentword", "visible"} {
				tr.reset(true)
				out := search(q)
				statements := tr.snapshot()
				tr.reset(false)
				found := 0
				for _, field := range []string{"messages", "results", "threads"} {
					if items, ok := out[field].([]map[string]any); ok {
						found += len(items)
					}
				}
				if (q == "visible") != (found > 0) {
					t.Fatalf("%q found %d", q, found)
				}
				work[q] = statementPages(t, replay, statements)
			}
			if work["hiddenword"] != work["absentword"] {
				t.Errorf("a word only in hidden mail reads %d pages, one that occurs nowhere %d", work["hiddenword"], work["absentword"])
			}
		})
	}
	// The operator sees every message, so nothing is hidden from the index it searches.
	operator := createTestConsoleAccount(t, s, "Olga", "operator")
	if hits := accountRead(t, s, readConsolePrincipal(t, s, operator), "ui_message_search", Request{Q: "hiddenword"})["results"].([]map[string]any); len(hits) != 50 {
		t.Fatalf("operator found %d", len(hits))
	}
}

// A member's search, which does not use the index, refuses what MATCH refuses, and finds
// nothing for punctuation alone, as MATCH does.
func TestMemberSearchRefusesWhatMatchRefuses(t *testing.T) {
	s, a, aout, _, _ := crossRepo(t)
	call(t, s, "messages", sendTo(a, "k", "* visible words", agentName(aout)))
	member := createTestConsoleAccount(t, s, "Member", "member")
	grantNamed(t, s, member, aout["repository_id"].(string), "ro")
	principal := readConsolePrincipal(t, s, member)
	for operation, field := range map[string]string{"ui_message_search": "results", "ui_threads": "threads"} {
		_, err := s.CallConsole(t.Context(), principal, operation, Request{Q: "\x00"})
		consoleError(t, err, "bad_request")
		if out := accountRead(t, s, principal, operation, Request{Q: "*"}); len(out[field].([]map[string]any)) != 0 {
			t.Fatal(operation, out)
		}
		if out := accountRead(t, s, principal, operation, Request{Q: "visible"}); len(out[field].([]map[string]any)) != 1 {
			t.Fatal(operation, out)
		}
	}
}
