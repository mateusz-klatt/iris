package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"regexp"
	"slices"

	"modernc.org/sqlite"
)

// statementDriver is SQLite with connections that keep their prepared statements for the next call
// with the same text. SQLite parses and plans a text each time it is prepared, which took half of the
// hub's processor time, much of it while a request held the writer (#974).
const statementDriver = "iris-sqlite"

// keptStatements is how many statements a connection keeps. The requests of agents need about 125
// on the writer, which take 0.7 MB.
const keptStatements = 256

// pragma matches what is never kept. SQLite can carry out a PRAGMA while it prepares it, so one that was
// prepared and then didn't run would do nothing in the next call.
var pragma = regexp.MustCompile(`(?i)^\s*PRAGMA\b`)

func init() { sql.Register(statementDriver, statementKeeper{&sqlite.Driver{}}) }

type statementKeeper struct{ driver.Driver }

func (d statementKeeper) Open(name string) (driver.Conn, error) {
	c, err := d.Driver.Open(name)
	if err != nil {
		return nil, err
	}
	return &keepingConn{sqliteConn: c.(sqliteConn)}, nil
}

// sqliteConn is what database/sql uses of SQLite's connection, but for QueryContext and ExecContext.
// Because these are missing, it prepares a statement for each call and closes it afterwards.
type sqliteConn interface {
	driver.Conn
	driver.ConnPrepareContext
	driver.ConnBeginTx
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

type sqliteStatement interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
}

// keepingConn needs no lock: database/sql uses a connection and its statements one call at a time.
type keepingConn struct {
	sqliteConn
	idle []*keptStatement // the one that was used last is at the end
}

func (c *keepingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if i := slices.IndexFunc(c.idle, func(s *keptStatement) bool { return s.query == query }); i >= 0 {
		s := c.idle[i]
		c.idle = slices.Delete(c.idle, i, i+1)
		return s, nil
	}
	s, err := c.sqliteConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	if pragma.MatchString(query) {
		return s, nil
	}
	return &keptStatement{s.(sqliteStatement), c, query}, nil
}

func (c *keepingConn) Close() error {
	for _, s := range c.idle {
		_ = s.sqliteStatement.Close()
	}
	return c.sqliteConn.Close()
}

// keptStatement is idle or in use by one call. A second call with the same text at the same time
// gets a statement of its own. That holds as long as database/sql prepares the statement for the call,
// because then it closes the rows first. So the store must not call Prepare or PrepareContext itself: the
// next call would get a statement that was closed while its rows are still read.
type keptStatement struct {
	sqliteStatement
	conn  *keepingConn
	query string
}

// Close keeps the statement, which the driver has already reset: at the end of ExecContext, or when
// its rows were closed. SQLite prepares it again by itself when the schema has changed.
func (s *keptStatement) Close() error {
	c := s.conn
	c.idle = append(c.idle, s)
	if len(c.idle) <= keptStatements {
		return nil
	}
	oldest := c.idle[0]
	c.idle = slices.Delete(c.idle, 0, 1)
	return oldest.sqliteStatement.Close()
}
