package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// preparedStatements lies between the keeper and SQLite. It counts the statements that SQLite
// prepares and finalizes.
type preparedStatements struct {
	mu               sync.Mutex
	opened, finished []string
}

func (p *preparedStatements) add(list *[]string, query string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	*list = append(*list, query)
}

// take returns the texts prepared since the last call.
func (p *preparedStatements) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	opened := p.opened
	p.opened = nil
	return opened
}

func (p *preparedStatements) Open(name string) (driver.Conn, error) {
	c, err := (&sqlite.Driver{}).Open(name)
	if err != nil {
		return nil, err
	}
	return preparingConn{c.(sqliteConn), p}, nil
}

type preparingConn struct {
	sqliteConn
	log *preparedStatements
}

func (c preparingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	s, err := c.sqliteConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	c.log.add(&c.log.opened, query)
	return finishingStatement{s.(sqliteStatement), query, c.log}, nil
}

type finishingStatement struct {
	sqliteStatement
	query string
	log   *preparedStatements
}

func (s finishingStatement) Close() error {
	s.log.add(&s.log.finished, s.query)
	return s.sqliteStatement.Close()
}

var preparedDrivers atomic.Int64

// countPrepared registers the store's driver with a count of what SQLite has to prepare.
func countPrepared(t *testing.T) (string, *preparedStatements) {
	t.Helper()
	log := &preparedStatements{}
	name := fmt.Sprint("iris-prepared-", preparedDrivers.Add(1))
	sql.Register(name, statementKeeper{log})
	return name, log
}

const (
	createT = "CREATE TABLE T(n INTEGER PRIMARY KEY,name TEXT NOT NULL)"
	insertT = "INSERT INTO T VALUES(?,?)"
)

// keepingConnection is one connection to a new database with the table T.
func keepingConnection(t *testing.T) (*sql.Conn, *preparedStatements, string) {
	t.Helper()
	name, log := countPrepared(t)
	file := filepath.Join(t.TempDir(), "kept.db")
	db, err := openSQLite(name, file, 1, "PRAGMA journal_mode=WAL", createT)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	run(t, c, insertT, 1, "one")
	run(t, c, insertT, 2, "two")
	run(t, c, insertT, 3, "three")
	if got := log.take(); !slices.Equal(got, []string{"PRAGMA journal_mode=WAL", createT, insertT}) {
		t.Fatalf("three inserts prepared %q, want one statement for them", got)
	}
	return c, log, file
}

func run(t *testing.T, c *sql.Conn, query string, args ...any) {
	t.Helper()
	if _, err := c.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// answer is the first column of the only row.
func answer(t *testing.T, c *sql.Conn, query string, args ...any) string {
	t.Helper()
	var got string
	if err := c.QueryRowContext(t.Context(), query, args...).Scan(&got); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return got
}

const nameOf = "SELECT name FROM T WHERE n=?"

func TestStatementIsPreparedOnce(t *testing.T) {
	c, log, _ := keepingConnection(t)
	for n, want := range map[int]string{1: "one", 2: "two", 3: "three"} {
		if got := answer(t, c, nameOf, n); got != want {
			t.Errorf("name of %d is %q, want %q", n, got, want)
		}
	}
	if got := log.take(); !slices.Equal(got, []string{nameOf}) {
		t.Errorf("three calls prepared %q, want one statement", got)
	}
}

// A query inside the loop over another one with the same text must not get the statement in use.
func TestStatementInUseIsNotShared(t *testing.T) {
	c, log, _ := keepingConnection(t)
	const from = "SELECT n FROM T WHERE n>=? ORDER BY n"
	numbers := func(first int, each func()) (out []int) {
		t.Helper()
		rows, err := c.QueryContext(t.Context(), from, first)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var n int
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			out = append(out, n)
			each()
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for round, prepared := range []int{2, 0} {
		outer := numbers(1, func() {
			if inner := numbers(2, func() {}); !slices.Equal(inner, []int{2, 3}) {
				t.Errorf("round %d: the inner query gave %v, want 2 and 3", round, inner)
			}
		})
		if !slices.Equal(outer, []int{1, 2, 3}) {
			t.Errorf("round %d: the outer query gave %v, want 1 to 3", round, outer)
		}
		if got := log.take(); len(got) != prepared {
			t.Errorf("round %d prepared %q, want %d statements", round, got, prepared)
		}
	}
}

// However a call ends, the next one with the same text starts anew: with its own values, from the first
// row, and without a lock that the earlier call left behind.
func TestKeptStatementStartsAnew(t *testing.T) {
	const count = "WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n<?) SELECT max(n) FROM c"
	const all = "SELECT name FROM T WHERE n>=? ORDER BY n"
	for _, tc := range []struct {
		name, query string
		broken      func(*testing.T, *sql.Conn)
		values      []any
		want        string
	}{
		{"refused by a constraint", "INSERT INTO T VALUES(?,?) RETURNING name", func(t *testing.T, c *sql.Conn) {
			var name string
			err := c.QueryRowContext(t.Context(), "INSERT INTO T VALUES(?,?) RETURNING name", 1, "again").Scan(&name)
			if err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed") {
				t.Fatalf("a second row 1 gave %q, %v", name, err)
			}
		}, []any{4, "four"}, "four"},
		{"without a value", "SELECT coalesce(?,'none')||?", func(t *testing.T, c *sql.Conn) {
			if got := answer(t, c, "SELECT coalesce(?,'none')||?", "earlier", "value"); got != "earliervalue" {
				t.Fatalf("got %q", got)
			}
			var got string
			if err := c.QueryRowContext(t.Context(), "SELECT coalesce(?,'none')||?", "only one").Scan(&got); err == nil {
				t.Fatalf("a missing value was taken from the earlier call: %q", got)
			}
		}, []any{nil, "!"}, "none!"},
		{"left in the middle of its rows", all, func(t *testing.T, c *sql.Conn) {
			rows, err := c.QueryContext(t.Context(), all, 2)
			if err != nil {
				t.Fatal(err)
			}
			if !rows.Next() {
				t.Fatal("no row")
			}
			if err = rows.Close(); err != nil {
				t.Fatal(err)
			}
		}, []any{1}, "one"},
		{"canceled", count, func(t *testing.T, c *sql.Conn) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			var n int
			if err := c.QueryRowContext(ctx, count, 1<<40).Scan(&n); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("counted to %d in 20 ms, %v", n, err)
			}
		}, []any{7}, "7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, log, file := keepingConnection(t)
			tc.broken(t, c)
			other, err := sql.Open("sqlite", file)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = other.Close() }()
			var busy, frames, moved int
			if err = other.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &moved); err != nil || busy != 0 {
				t.Errorf("the kept statement still reads: busy %d, %v", busy, err)
			}
			if got := answer(t, c, tc.query, tc.values...); got != tc.want {
				t.Errorf("the next call gave %q, want %q", got, tc.want)
			}
			if got := log.take(); !slices.Equal(got, []string{tc.query}) {
				t.Errorf("prepared %q, want the statement once", got)
			}
		})
	}
}

func TestKeptStatementFollowsTheSchema(t *testing.T) {
	c, _, file := keepingConnection(t)
	const row = "SELECT * FROM T WHERE n=?"
	columns := func() []string {
		t.Helper()
		rows, err := c.QueryContext(t.Context(), row, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		names, err := rows.Columns()
		if err != nil || !rows.Next() {
			t.Fatalf("no row: %v, %v", err, rows.Err())
		}
		return names
	}
	if got := columns(); !slices.Equal(got, []string{"n", "name"}) {
		t.Fatalf("columns %q", got)
	}
	other, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	if _, err = other.Exec("ALTER TABLE T ADD COLUMN added TEXT"); err != nil {
		t.Fatal(err)
	}
	if got := columns(); !slices.Equal(got, []string{"n", "name", "added"}) {
		t.Errorf("after another connection added a column: %q", got)
	}
}

// SQLite carries these out while it prepares them. The first call here prepares its PRAGMA but doesn't run
// it, because of a value that can't be converted. Kept like that, it would do nothing in the third call.
func TestPragmaActsEachTime(t *testing.T) {
	c, _, _ := keepingConnection(t)
	for setting, values := range map[string][2]string{"foreign_keys": {"1", "0"}, "synchronous": {"2", "1"}, "busy_timeout": {"5000", "1000"}} {
		if _, err := c.ExecContext(t.Context(), "PRAGMA "+setting+"="+values[0], struct{}{}); err == nil {
			t.Fatal("database/sql converted a value that has no meaning for SQLite")
		}
		for _, want := range []string{values[1], values[0], values[1]} {
			run(t, c, "PRAGMA "+setting+"="+want)
			if got := answer(t, c, "PRAGMA "+setting); got != want {
				t.Errorf("%s is %s after it was set to %s", setting, got, want)
			}
		}
	}
}

// Lists of different lengths make any number of texts, so a connection finalizes the statement that
// was not used for the longest time.
func TestConnectionKeepsTheStatementsUsedLast(t *testing.T) {
	c, log, _ := keepingConnection(t)
	list := func(length int) string {
		return "SELECT count(*) FROM T WHERE n IN (?" + strings.Repeat(",?", length-1) + ")"
	}
	values := make([]any, keptStatements)
	for i := range values {
		values[i] = i + 1
	}
	for length := 1; length <= keptStatements; length++ {
		if got, want := answer(t, c, list(length), values[:length]...), fmt.Sprint(min(length, 3)); got != want {
			t.Fatalf("a list of %d found %s rows, want %s", length, got, want)
		}
		answer(t, c, nameOf, 1)
	}
	log.take()
	answer(t, c, nameOf, 2)
	answer(t, c, list(keptStatements), values...)
	answer(t, c, list(2), 1, 2)
	if got := log.take(); len(got) != 0 {
		t.Errorf("prepared %q again, which were used last", got)
	}
	answer(t, c, list(1), 1)
	if got := log.take(); !slices.Equal(got, []string{list(1)}) {
		t.Errorf("prepared %q, want only the statement that was used first", got)
	}
	if want := []string{"PRAGMA journal_mode=WAL", createT, insertT, list(1), list(3)}; !slices.Equal(log.finished, want) {
		t.Errorf("finalized %q, want %q", log.finished, want)
	}
}

func TestClosingAConnectionFinalizesItsStatements(t *testing.T) {
	name, log := countPrepared(t)
	db, err := openSQLite(name, ":memory:", 1, "CREATE TABLE T(n INTEGER)")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err = db.Exec("INSERT INTO T VALUES(?)", 1); err != nil {
			t.Fatal(err)
		}
	}
	if len(log.finished) != 0 {
		t.Errorf("finalized %q while the connection was open", log.finished)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"CREATE TABLE T(n INTEGER)", "INSERT INTO T VALUES(?)"}; !slices.Equal(log.finished, want) {
		t.Errorf("finalized %q, want %q", log.finished, want)
	}
}

func TestStatementDriverReportsAnUnusableDatabase(t *testing.T) {
	if _, err := (statementKeeper{&sqlite.Driver{}}).Open("file:/x.db?vfs=missing"); err == nil {
		t.Error("opened a database on a file system that is not there")
	}
}

// Preparing holds up everyone who waits for the writer, so the requests that agents make all day must
// find their statements ready: each has a text that doesn't change with its values.
func TestRepeatedRequestsPrepareNothing(t *testing.T) {
	name, log := countPrepared(t)
	clock := &fakeClock{wall: time.Unix(1800000000, 0)}
	s, err := openDatabase(filepath.Join(t.TempDir(), "hub.db"), clock, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	round := func(n int) {
		key := fmt.Sprint("round-", n)
		a, _ := session(t, s, 1)
		b, registered := session(t, s, 2)
		beat := a
		beat.Source = "watch"
		call(t, s, "heartbeat", beat)
		shell := a
		shell.Kind, shell.Status = "before", map[string]string{"changed.go": " M"}
		call(t, s, "reconcile", shell)
		shell.Kind, shell.Status = "after", map[string]string{"changed.go": " M", key: "??"}
		call(t, s, "reconcile", shell)
		call(t, s, "touch", touchRequest(a, key, "edited.go"))
		call(t, s, "claim", claimRequest(a, key+"-dir", "dir", "prefix"))
		expectError(t, s, "claim", claimRequest(b, key, "dir/file.go", "exact"), "conflict")
		call(t, s, "claims", a)
		release := a
		release.All = true
		call(t, s, "release", release)
		mail := a
		mail.Key, mail.Body = key, "text "+key
		mail.To = []string{registered["agent"].(map[string]any)["name"].(string)}
		receipt := a
		receipt.Key = call(t, s, "messages", mail)["message_id"].(string)
		call(t, s, "receipts", receipt)
		for _, delivery := range call(t, s, "inbox", b)["deliveries"].([]map[string]any) {
			ack := b
			ack.Key, ack.Attempt = delivery["id"].(string), number(delivery["attempt"])
			call(t, s, "ack", ack)
		}
		call(t, s, "events", b)
		clock.advance(time.Second)
	}
	round(1)
	round(2)
	log.take()
	round(3)
	if again := log.take(); len(again) != 0 {
		t.Errorf("the third round of the same requests prepared %d statements: %q", len(again), again)
	}
}

// A canceled request interrupts SQLite, and database/sql replaces a connection that is interrupted. The
// rollback ends that state first, so the writer keeps its connection, with its settings and statements.
func TestCanceledRequestKeepsTheWriter(t *testing.T) {
	name, log := countPrepared(t)
	s, err := openDatabase(filepath.Join(t.TempDir(), "hub.db"), nil, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	const settings = "SELECT f.foreign_keys||' '||y.synchronous||' '||b.timeout||' '||m.temp_store FROM pragma_foreign_keys f,pragma_synchronous y,pragma_busy_timeout b,pragma_temp_store m"
	const count = "WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n<?) SELECT max(n) FROM c"
	request := func(ctx context.Context, limit int) (state string, err error) {
		err = s.transact(ctx, "test_write", func(tx *transaction) error {
			if err := tx.row(settings).Scan(&state); err != nil {
				return err
			}
			return tx.row(count, limit).Scan(new(int))
		})
		return state, err
	}
	before, err := request(t.Context(), 1)
	if err != nil || before != "1 2 5000 2" {
		t.Fatalf("the writer starts with %q, %v", before, err)
	}
	log.take()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err = request(ctx, 1<<40); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a request ended with %v after its time", err)
	}
	if after, err := request(t.Context(), 1); err != nil || after != before {
		t.Errorf("after a canceled request the writer has %q, %v, want %q", after, err, before)
	}
	if again := log.take(); len(again) != 0 {
		t.Errorf("a canceled request made SQLite prepare %q again", again)
	}
}
