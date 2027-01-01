package store

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
	"modernc.org/sqlite"
)

// checkpointTimeout is reached only if something never happens. One wait covers several syncs, and
// on a busy hosted Windows runner each of them can take a second.
const checkpointTimeout = 30 * time.Second

type checkpointResult struct {
	busy, logged, checkpointed int
	err                        error
}

type checkpointHook struct {
	before func() error
	after  func(checkpointResult)
}

type checkpointHookDriver struct {
	hook *checkpointHook
}

func (d checkpointHookDriver) Open(name string) (driver.Conn, error) {
	c, err := (&sqlite.Driver{}).Open(name)
	if err != nil {
		return nil, err
	}
	return checkpointHookConn{Conn: c, hook: d.hook}, nil
}

type checkpointHookConn struct {
	driver.Conn
	hook *checkpointHook
}

func (c checkpointHookConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	isPassive := strings.EqualFold(strings.TrimSpace(query), "PRAGMA wal_checkpoint(PASSIVE)")
	if isPassive && c.hook != nil && c.hook.before != nil {
		if err := c.hook.before(); err != nil {
			if c.hook.after != nil {
				c.hook.after(checkpointResult{err: err})
			}
			return nil, err
		}
	}
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
	if !isPassive || c.hook == nil || c.hook.after == nil || err != nil {
		if isPassive && err != nil && c.hook != nil && c.hook.after != nil {
			c.hook.after(checkpointResult{err: err})
		}
		return rows, err
	}
	return &checkpointHookRows{Rows: rows, after: c.hook.after}, nil
}

type checkpointHookRows struct {
	driver.Rows
	after func(checkpointResult)
	once  sync.Once
}

func (r *checkpointHookRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == nil && len(dest) >= 3 {
		b, _ := dest[0].(int64)
		l, _ := dest[1].(int64)
		c, _ := dest[2].(int64)
		r.once.Do(func() {
			r.after(checkpointResult{busy: int(b), logged: int(l), checkpointed: int(c)})
		})
	}
	return err
}

var checkpointDriverSeq atomic.Int64

func installCheckpointHook(t *testing.T, s *Store, file string, walBytes int64, safetyPages int, retry time.Duration, hook *checkpointHook) {
	t.Helper()
	s.stopCheckpointer()
	if s.checkpointDB != nil {
		if err := s.checkpointDB.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(fmt.Sprintf("PRAGMA wal_autocheckpoint=%d", safetyPages)); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("iris-ckpt-hook-%d", checkpointDriverSeq.Add(1))
	sql.Register(name, checkpointHookDriver{hook: hook})
	ckptDB, err := openWALPool(name, file, 0)
	if err != nil {
		t.Fatal(err)
	}
	s.checkpointDB = ckptDB
	s.checkpointWALBytes = walBytes
	s.checkpointRetry = retry
	s.startCheckpointer()
}

type failCheckpointOpenDriver struct {
	err error
}

func (d failCheckpointOpenDriver) Open(name string) (driver.Conn, error) {
	c, err := (&sqlite.Driver{}).Open(name)
	if err != nil {
		return nil, err
	}
	return failCheckpointOpenConn{Conn: c, err: d.err}, nil
}

type failCheckpointOpenConn struct {
	driver.Conn
	err error
}

func (c failCheckpointOpenConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if strings.EqualFold(strings.TrimSpace(query), "PRAGMA wal_autocheckpoint=0") {
		return nil, c.err
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func heartbeatReq(r Request) Request {
	r.Source = "shim"
	return r
}

func sendPaddedMessage(t *testing.T, s *Store, sender Request, recipient string, seq int) string {
	t.Helper()
	msg := sender
	msg.Key = fmt.Sprintf("ckpt-msg-%d", seq)
	msg.To = []string{recipient}
	msg.Subject = fmt.Sprintf("ckpt-%04d", seq)
	msg.Body = fmt.Sprintf("msg-%04d-", seq) + strings.Repeat("x", 3500)
	out := call(t, s, "messages", msg)
	return out["message_id"].(string)
}

// A failed assertion must not leave the worker holding up the store's cleanup.
func pauseCheckpoint(t *testing.T) (before func() error, entered <-chan struct{}, resume func()) {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	resume = sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	pause := sync.OnceFunc(func() {
		close(started)
		<-release
	})
	return func() error { pause(); return nil }, started, resume
}

func waitCheckpoint[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(checkpointTimeout):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func requireWALReset(t *testing.T, s *Store) {
	t.Helper()
	if size := s.walSize(); size < 0 || size >= 24<<10 {
		t.Fatalf("expected WAL below 24 KiB after reset, got %d bytes", size)
	}
}

func TestCheckpointReplacementConnections(t *testing.T) {
	s, _, _ := testStore(t)
	s.stopCheckpointer()
	for _, tc := range []struct {
		name  string
		db    *sql.DB
		pages int
	}{
		{"writer", s.db, writerAutocheckpointPages},
		{"checkpointer", s.checkpointDB, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := tc.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := conn.Raw(func(any) error { return driver.ErrBadConn }); !errors.Is(err, driver.ErrBadConn) {
				t.Fatalf("discard connection: %v", err)
			}
			want := map[string]int{"foreign_keys": 1, "synchronous": 2, "temp_store": 2, "busy_timeout": 5000, "wal_autocheckpoint": tc.pages}
			if tc.db == s.db {
				want["journal_size_limit"] = 0
			}
			for setting, value := range want {
				var got int
				if err := tc.db.QueryRow("PRAGMA " + setting).Scan(&got); err != nil || got != value {
					t.Errorf("replacement %s=%d, err=%v, want %d", setting, got, err, value)
				}
			}
		})
	}
}

func TestCheckpointPragmasAndOpenFailure(t *testing.T) {
	s, _, file := testStore(t)
	var syncMode, autoPages, sizeLimit int
	var journal string
	if err := s.db.QueryRow("PRAGMA synchronous").Scan(&syncMode); err != nil || syncMode != 2 {
		t.Fatalf("writer synchronous=%d, err=%v; want 2 (FULL)", syncMode, err)
	}
	if err := s.db.QueryRow("PRAGMA wal_autocheckpoint").Scan(&autoPages); err != nil || autoPages != writerAutocheckpointPages {
		t.Fatalf("writer wal_autocheckpoint=%d, err=%v; want %d", autoPages, err, writerAutocheckpointPages)
	}
	if err := s.db.QueryRow("PRAGMA journal_size_limit").Scan(&sizeLimit); err != nil || sizeLimit != 0 {
		t.Fatalf("writer journal_size_limit=%d, err=%v; want 0", sizeLimit, err)
	}
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil || journal != "wal" {
		t.Fatalf("writer journal_mode=%q, err=%v; want wal", journal, err)
	}
	var ckptSync, ckptAuto int
	if err := s.checkpointDB.QueryRow("PRAGMA synchronous").Scan(&ckptSync); err != nil || ckptSync != 2 {
		t.Fatalf("checkpointer synchronous=%d, err=%v; want 2 (FULL)", ckptSync, err)
	}
	if err := s.checkpointDB.QueryRow("PRAGMA wal_autocheckpoint").Scan(&ckptAuto); err != nil || ckptAuto != 0 {
		t.Fatalf("checkpointer wal_autocheckpoint=%d, err=%v; want 0", ckptAuto, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	want := errors.New("checkpoint pool open refused")
	driverName := fmt.Sprintf("iris-fail-ckpt-open-%d", checkpointDriverSeq.Add(1))
	sql.Register(driverName, failCheckpointOpenDriver{err: want})
	if _, err := openDatabase(file, nil, driverName); !errors.Is(err, want) {
		t.Fatalf("expected %v when opening checkpointDB fails, got %v", want, err)
	}
	reopened, err := Open(file, nil)
	if err != nil {
		t.Fatalf("expected clean reopen after failed checkpointDB open: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCheckpointRunsByWALSizeAndAllowsWritesDuringCheckpoint(t *testing.T) {
	s, _, file := testStore(t)
	a, _ := session(t, s, 1)
	_, br := session(t, s, 2)
	recipient := br["agent"].(map[string]any)["name"].(string)

	s.stopCheckpointer()
	if _, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	before, entered, resume := pauseCheckpoint(t)
	results := make(chan checkpointResult, 16)
	installCheckpointHook(t, s, file, 24<<10, writerAutocheckpointPages, time.Hour, &checkpointHook{
		before: before,
		after: func(r checkpointResult) {
			select {
			case results <- r:
			default:
			}
		},
	})

	var ids []string
	var idsMu sync.Mutex
	recordID := func(id string) {
		idsMu.Lock()
		ids = append(ids, id)
		idsMu.Unlock()
	}

	recordID(sendPaddedMessage(t, s, a, recipient, 1))
	if size := s.walSize(); size < 24<<10 {
		t.Fatalf("first message did not reach WAL threshold: %d bytes", size)
	}
	waitCheckpoint(t, entered, "WAL size trigger")

	// While the checkpointer is paused inside its call (outside Store.mu), concurrent writers must not block.
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := range 3 {
				n := 1000 + worker*10 + j
				recordID(sendPaddedMessage(t, s, a, recipient, n))
			}
		}(w)
	}
	writersDone := make(chan struct{})
	go func() { wg.Wait(); close(writersDone) }()
	waitCheckpoint(t, writersDone, "writes during PASSIVE")
	resume()

	res := waitCheckpoint(t, results, "first checkpoint result")
	if res.err != nil || res.busy != 0 || res.checkpointed <= 0 {
		t.Fatalf("unexpected first checkpoint result: %+v", res)
	}

	// Online VACUUM INTO backup while WAL frames and background checkpoints coexist must stay consistent.
	backupPath := filepath.Join(t.TempDir(), "online-backup.db")
	ro, err := sql.Open("sqlite", sqlitefile.URI(file)+"?mode=ro&_pragma=busy_timeout(5000)&_pragma=temp_store(2)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.ExecContext(t.Context(), "VACUUM INTO ?", backupPath); err != nil {
		_ = ro.Close()
		t.Fatal(err)
	}
	_ = ro.Close()
	backupRW, err := sql.Open("sqlite", sqlitefile.URI(backupPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := MarkRestore(t.Context(), backupRW, time.Now()); err != nil {
		_ = backupRW.Close()
		t.Fatal(err)
	}
	_ = backupRW.Close()
	restored, err := Open(backupPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	var backupIntegrity string
	if err := restored.db.QueryRow("PRAGMA integrity_check").Scan(&backupIntegrity); err != nil || backupIntegrity != "ok" {
		_ = restored.Close()
		t.Fatalf("backup integrity=%q, err=%v", backupIntegrity, err)
	}
	if got := rowCount(t, restored, "SELECT COUNT(*) FROM Message"); got != len(ids) {
		_ = restored.Close()
		t.Fatalf("backup messages=%d, want %d", got, len(ids))
	}
	if err := restored.Close(); err != nil {
		t.Fatal(err)
	}

	// Allow a quick catch-up for the writes that landed while PASSIVE was in flight, then verify WAL truncation.
	caughtUp := make(chan checkpointResult, 16)
	installCheckpointHook(t, s, file, 24<<10, writerAutocheckpointPages, 5*time.Millisecond, &checkpointHook{
		after: func(r checkpointResult) {
			if r.err == nil && r.logged > 0 && r.checkpointed == r.logged {
				select {
				case caughtUp <- r:
				default:
				}
			}
		},
	})
	select {
	case <-caughtUp:
	case <-time.After(checkpointTimeout):
		t.Fatal("background checkpointer did not catch up frames written during checkpoint")
	}
	call(t, s, "heartbeat", heartbeatReq(a))
	requireWALReset(t, s)
}

func TestCheckpointLongReaderAndPostCheckpointBlockedReset(t *testing.T) {
	s, clock, file := testStore(t)
	a, _ := session(t, s, 1)
	_, br := session(t, s, 2)
	recipient := br["agent"].(map[string]any)["name"].(string)

	// Seed one committed message so the WAL exists and has an initial snapshot.
	sendPaddedMessage(t, s, a, recipient, 1)

	// Hold an explicit read snapshot on s.readDB so PASSIVE cannot overwrite newer frames.
	readerConn, err := s.readDB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readerConn.Close() }()
	if _, err := readerConn.ExecContext(t.Context(), "BEGIN DEFERRED"); err != nil {
		t.Fatal(err)
	}
	var snapshotCount int
	if err := readerConn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM Message").Scan(&snapshotCount); err != nil || snapshotCount != 1 {
		t.Fatalf("reader snapshot count=%d, err=%v; want 1", snapshotCount, err)
	}

	partialCh := make(chan checkpointResult, 8)
	fullCh := make(chan checkpointResult, 8)
	installCheckpointHook(t, s, file, 24<<10, writerAutocheckpointPages, 5*time.Millisecond, &checkpointHook{
		after: func(r checkpointResult) {
			if r.err != nil {
				return
			}
			if r.checkpointed < r.logged {
				select {
				case partialCh <- r:
				default:
				}
			} else if r.logged > 0 && r.checkpointed == r.logged {
				select {
				case fullCh <- r:
				default:
				}
			}
		},
	})

	for seq := 2; seq <= 14; seq++ {
		sendPaddedMessage(t, s, a, recipient, seq)
	}

	var partial checkpointResult
	select {
	case partial = <-partialCh:
		if partial.checkpointed >= partial.logged {
			t.Fatalf("expected partial checkpoint behind long reader, got %+v", partial)
		}
	case <-time.After(checkpointTimeout):
		t.Fatal("timed out waiting for partial checkpoint behind long reader")
	}

	// Reader must still observe its pinned snapshot of 1 message.
	if err := readerConn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM Message").Scan(&snapshotCount); err != nil || snapshotCount != 1 {
		t.Fatalf("pinned reader saw %d messages, err=%v; want 1", snapshotCount, err)
	}
	drainFull := func() {
		for {
			select {
			case <-fullCh:
			default:
				return
			}
		}
	}
	drainFull()
	if _, err := readerConn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}

	// Once the reader ends, the retry timer catches up without needing more writes.
	select {
	case full := <-fullCh:
		if full.checkpointed < partial.logged {
			t.Fatalf("expected catch-up checkpoint >= %d frames, got %+v", partial.logged, full)
		}
	case <-time.After(checkpointTimeout):
		t.Fatal("checkpointer did not catch up after long reader closed")
	}
	clock.advance(time.Millisecond)
	call(t, s, "heartbeat", heartbeatReq(a))
	requireWALReset(t, s)

	// Sub-case B: a reader opens at the tail of an uncheckpointed WAL (taking WAL_READ_LOCK(1..4)),
	// PASSIVE then backfills 100% of those frames (checkpointed == logged, so retryTimer stays off),
	// and the next commit cannot reset -wal while the reader still holds its WAL read lock, arming
	// the catch-up retry timer.
	before, passiveReady, resume := pauseCheckpoint(t)
	installCheckpointHook(t, s, file, 24<<10, writerAutocheckpointPages, 15*time.Millisecond, &checkpointHook{
		before: before,
		after: func(r checkpointResult) {
			if r.err == nil && r.logged > 0 && r.checkpointed == r.logged {
				select {
				case fullCh <- r:
				default:
				}
			}
		},
	})
	drainFull()
	sendPaddedMessage(t, s, a, recipient, 20)
	waitCheckpoint(t, passiveReady, "checkpoint before blocked reset")
	if _, err := readerConn.ExecContext(t.Context(), "BEGIN DEFERRED"); err != nil {
		t.Fatal(err)
	}
	if err := readerConn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM Message").Scan(&snapshotCount); err != nil {
		t.Fatal(err)
	}
	resume()

	var settled checkpointResult
	select {
	case settled = <-fullCh:
	case <-time.After(checkpointTimeout):
		t.Fatal("timed out waiting for full checkpoint before blocked-reset sub-case")
	}
	// This write cannot reset -wal because readerConn holds a WAL read mark on frames 1..settled.logged.
	beforeHeartbeat := s.walSize()
	clock.advance(time.Millisecond)
	call(t, s, "heartbeat", heartbeatReq(a))
	if size := s.walSize(); size < 24<<10 {
		t.Fatalf("expected pinned reader to prevent WAL truncation, got %d bytes", size)
	} else if size <= beforeHeartbeat {
		t.Fatalf("heartbeat did not append to the pinned WAL: before %d bytes, after %d", beforeHeartbeat, size)
	}
	drainFull()
	if _, err := readerConn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case caught := <-fullCh:
			if caught.checkpointed > settled.checkpointed {
				goto resetReady
			}
		case <-time.After(checkpointTimeout):
			t.Fatal("timed out waiting for catch-up checkpoint after blocked-reset reader closed")
		}
	}
resetReady:
	clock.advance(time.Millisecond)
	call(t, s, "heartbeat", heartbeatReq(a))
	requireWALReset(t, s)
}

func TestCheckpointCatchesCommitAfterObservingWALGrowth(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failStat    bool
		coalesced   bool
		wakeAtRetry bool
	}{
		{name: "same size"},
		{name: "failed commit Stat", failStat: true},
		{name: "coalesced commit wake", coalesced: true},
		{name: "wake during retry", wakeAtRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCheckpointCommitAfterGrowth(t, tc.failStat, tc.coalesced, tc.wakeAtRetry)
		})
	}
}

func testCheckpointCommitAfterGrowth(t *testing.T, failStat, coalesced, wakeAtRetry bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		s, _, file := testStore(t)
		s.stopCheckpointer()
		ctx := t.Context()
		for _, sql := range []string{
			"CREATE TABLE checkpoint_test (value INTEGER)",
			"PRAGMA wal_checkpoint(TRUNCATE)",
			"INSERT INTO checkpoint_test VALUES (1)",
		} {
			if _, err := s.db.ExecContext(ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
		reader, err := s.readDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reader.Close() }()
		if _, err := reader.ExecContext(ctx, "BEGIN"); err != nil {
			t.Fatal(err)
		}
		var value int
		if err := reader.QueryRowContext(ctx, "SELECT value FROM checkpoint_test").Scan(&value); err != nil || value != 1 {
			t.Fatalf("reader value = %d, err = %v, want 1", value, err)
		}
		var pageBytes int64
		if err := s.db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageBytes); err != nil {
			t.Fatal(err)
		}
		const retry = time.Second
		realSize := s.walSize
		initialSize := realSize()
		grownSize := initialSize + pageBytes + 24 // one page and its WAL frame header
		var passes []checkpointResult
		var passesMu sync.Mutex
		readPasses := func() []checkpointResult {
			passesMu.Lock()
			defer passesMu.Unlock()
			return slices.Clone(passes)
		}
		holdSample, sampleHeld, releaseSample := pauseCheckpoint(t)
		// Model the writer extending the file before publishing its commit. SQLite still
		// runs both PASSIVE calls against the real, older committed WAL snapshot.
		var observeGrowth atomic.Bool
		var postCommitStats atomic.Int32
		s.walSize = func() int64 {
			if observeGrowth.Load() {
				if coalesced && len(passes) == 2 {
					_ = holdSample()
				}
				return grownSize
			}
			if len(passes) >= 2 {
				stats := postCommitStats.Add(1)
				if failStat && stats == 1 {
					return walFileSize("\x00")
				}
				if wakeAtRetry && stats == 2 {
					_ = holdSample()
				}
			}
			return realSize()
		}
		before, entered, resume := pauseCheckpoint(t)
		installCheckpointHook(t, s, file, initialSize, 0, retry, &checkpointHook{
			before: before,
			after: func(r checkpointResult) {
				passesMu.Lock()
				passes = append(passes, r)
				passesMu.Unlock()
			},
		})
		waitCheckpoint(t, entered, "first checkpoint")

		written, commit := make(chan struct{}), make(chan struct{})
		commitWrite := sync.OnceFunc(func() { close(commit) })
		t.Cleanup(commitWrite)
		writeDone := make(chan error, 1)
		go func() {
			writeDone <- s.transact(ctx, "checkpoint test", func(tx *transaction) error {
				if _, err := tx.conn.ExecContext(ctx, "UPDATE checkpoint_test SET value = 2"); err != nil {
					return err
				}
				close(written)
				<-commit
				return nil
			})
		}()
		waitCheckpoint(t, written, "uncommitted write")
		observeGrowth.Store(true)
		resume()
		synctest.Wait()
		old := checkpointResult{logged: 1, checkpointed: 1}
		if passes := readPasses(); !slices.Equal(passes, []checkpointResult{old, old}) {
			t.Fatalf("initial and immediate catch-up passes = %+v, want two passes over the old frame", passes)
		}

		if coalesced {
			waitCheckpoint(t, sampleHeld, "post-checkpoint size sample")
			s.wakeCheckpointer() // the writer's upcoming wake must coalesce into this one
		}
		observeGrowth.Store(false)
		commitWrite()
		if err := waitCheckpoint(t, writeDone, "commit"); err != nil {
			t.Fatal(err)
		}
		if size := realSize(); size != grownSize {
			t.Fatalf("committed WAL size = %d, want the size already observed (%d)", size, grownSize)
		}
		if _, err := reader.ExecContext(ctx, "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
		if coalesced {
			if got := len(s.checkpointWake); got != 1 {
				t.Fatalf("pending wakes = %d, want one coalesced wake", got)
			}
			releaseSample()
		}
		synctest.Wait()
		if passes, stats := readPasses(), postCommitStats.Load(); len(passes) != 2 || stats != 1 {
			t.Fatalf("before retry: passes = %+v, size checks since commit = %d, want two passes and one size check", passes, stats)
		}
		synctest.Sleep(retry) // advance the fake retry clock
		if wakeAtRetry {
			waitCheckpoint(t, sampleHeld, "retry size sample")
			s.wakeCheckpointer()
			releaseSample()
			synctest.Wait()
		}
		caughtUp := checkpointResult{logged: 2, checkpointed: 2}
		if passes := readPasses(); len(passes) != 3 || passes[2] != caughtUp {
			t.Fatalf("passes after commit wake and retry = %+v, want both frames checkpointed", passes)
		}
		expectedPasses := 3
		if wakeAtRetry {
			synctest.Sleep(retry)
			expectedPasses++ // the queued wake can schedule one extra pass
			if passes := readPasses(); len(passes) != expectedPasses || passes[3] != caughtUp {
				t.Fatalf("passes after queued wake = %+v, want one additional full pass", passes)
			}
		}
		synctest.Sleep(2 * retry)
		if passes := readPasses(); len(passes) != expectedPasses {
			t.Fatalf("idle checkpointer kept retrying: %+v", passes)
		}
	})
}

func TestCheckpointRetriesAfterMissingSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, file := testStore(t)
		a, _ := session(t, s, 1)
		_, br := session(t, s, 2)
		sendPaddedMessage(t, s, a, br["agent"].(map[string]any)["name"].(string), 1)
		s.stopCheckpointer()
		if got := walFileSize(filepath.Join(t.TempDir(), "absent-wal")); got != 0 {
			t.Fatalf("absent WAL size = %d, want 0", got)
		}

		// Fail the size check on the pending retry. With no further commits,
		// only another timer can finish the interrupted checkpoint.
		var failNext atomic.Bool
		size := s.walSize
		s.walSize = func() int64 {
			if failNext.Swap(false) {
				return walFileSize("\x00")
			}
			return size()
		}
		var attempts atomic.Int32
		const retry = time.Second
		installCheckpointHook(t, s, file, 24<<10, writerAutocheckpointPages, retry, &checkpointHook{
			before: func() error {
				if attempts.Add(1) == 1 {
					return errors.New("transient checkpoint failure")
				}
				return nil
			},
		})
		synctest.Wait()
		failNext.Store(true)
		synctest.Sleep(retry)
		if failNext.Load() {
			t.Fatal("retry did not check the WAL size")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts while WAL size unknown = %d, want 1", got)
		}
		synctest.Sleep(retry)
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts after WAL became readable = %d, want 2", got)
		}
		call(t, s, "heartbeat", heartbeatReq(a))
		requireWALReset(t, s)
	})
}

func TestCheckpointResetDiscardsRetryForOldWAL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, clock, file := testStore(t)
		a, _ := session(t, s, 1)
		_, br := session(t, s, 2)
		recipient := br["agent"].(map[string]any)["name"].(string)
		sendPaddedMessage(t, s, a, recipient, 1)
		s.stopCheckpointer()

		size := s.walSize
		var sizeChecks atomic.Int32
		s.walSize = func() int64 {
			sizeChecks.Add(1)
			return size()
		}
		var attempts atomic.Int32
		const retry = time.Second
		installCheckpointHook(t, s, file, 24<<10, 0, retry, &checkpointHook{
			before: func() error {
				if attempts.Add(1) == 1 {
					return errors.New("transient checkpoint failure")
				}
				return nil
			},
		})
		synctest.Wait()
		if got := attempts.Load(); got != 1 {
			t.Fatalf("initial checkpoint attempts = %d, want 1", got)
		}

		var busy, logged, copied int
		if err := s.db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logged, &copied); err != nil || busy != 0 || size() != 0 {
			t.Fatalf("could not reset WAL outside the worker: busy=%d logged=%d copied=%d err=%v", busy, logged, copied, err)
		}
		clock.advance(time.Millisecond)
		call(t, s, "heartbeat", heartbeatReq(a))
		synctest.Wait()
		if got := size(); got <= 0 || got >= 24<<10 {
			t.Fatalf("first write after reset left %d bytes, want a WAL below the checkpoint threshold", got)
		}
		checksAfterReset := sizeChecks.Load()
		synctest.Sleep(2 * retry)
		if got, extraChecks := attempts.Load(), sizeChecks.Load()-checksAfterReset; got != 1 || extraChecks != 0 {
			t.Fatalf("reset kept the old retry: attempts=%d, extra size checks=%d", got, extraChecks)
		}

		sendPaddedMessage(t, s, a, recipient, 2)
		synctest.Wait()
		if got := attempts.Load(); got != 2 {
			t.Fatalf("checkpoint attempts after reaching the threshold again = %d, want 2", got)
		}
	})
}

func TestCheckpointRetriesAfterBusyContention(t *testing.T) {
	s, _, file := testStore(t)
	a, _ := session(t, s, 1)
	_, br := session(t, s, 2)
	recipient := br["agent"].(map[string]any)["name"].(string)

	// Pin an early snapshot so RESTART holds WAL_CKPT_LOCK in its busy handler.
	sendPaddedMessage(t, s, a, recipient, 1)
	readerConn, err := s.readDB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readerConn.Close() }()
	if _, err := readerConn.ExecContext(t.Context(), "BEGIN DEFERRED"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := readerConn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM Message").Scan(&count); err != nil {
		t.Fatal(err)
	}

	s.stopCheckpointer()
	// Ensure any PASSIVE that beats RESTART to the lock is partial and retries.
	sendPaddedMessage(t, s, a, recipient, 2)

	contender, err := openSQLite("sqlite", sqlitefile.URI(file), 1, "PRAGMA busy_timeout=2000", "PRAGMA temp_store=MEMORY")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = contender.Close() }()
	contenderCtx, cancelContender := context.WithTimeout(t.Context(), checkpointTimeout)
	defer cancelContender()
	contenderDone := make(chan string, 1)
	go func() {
		for {
			var b, l, c int
			qErr := contender.QueryRowContext(contenderCtx, "PRAGMA wal_checkpoint(RESTART)").Scan(&b, &l, &c)
			if qErr == nil && b == 1 && l == -1 && c == -1 {
				// PASSIVE got the checkpoint lock first. RESTART does not
				// invoke the busy handler for this particular lock.
				continue
			}
			contenderDone <- fmt.Sprintf("busy=%d log=%d ckpt=%d err=%v", b, l, c, qErr)
			return
		}
	}()

	busyCh := make(chan checkpointResult, 4)
	fullCh := make(chan checkpointResult, 8)
	installCheckpointHook(t, s, file, 24<<10, writerAutocheckpointPages, 10*time.Millisecond, &checkpointHook{
		after: func(r checkpointResult) {
			if r.err == nil && r.busy != 0 {
				select {
				case busyCh <- r:
				default:
				}
			} else if r.err == nil && r.busy == 0 && r.logged > 0 && r.checkpointed == r.logged {
				select {
				case fullCh <- r:
				default:
				}
			}
		},
	})

	select {
	case got := <-busyCh:
		if got.busy != 1 || got.logged != -1 || got.checkpointed != -1 {
			t.Fatalf("expected SQLite PASSIVE busy tuple (1,-1,-1), got %+v", got)
		}
	case outcome := <-contenderDone:
		t.Fatalf("contender exited early without holding WAL_CKPT_LOCK: %s", outcome)
	case <-time.After(checkpointTimeout):
		t.Fatal("timed out waiting for PASSIVE busy tuple while RESTART held WAL_CKPT_LOCK")
	}

	cancelContender()
	if _, err := readerConn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	waitCheckpoint(t, contenderDone, "RESTART to finish")

	// With no new writes, the scheduled retry must recover from (1,-1,-1) and finish the checkpoint.
	select {
	case <-fullCh:
	case <-time.After(checkpointTimeout):
		t.Fatal("checkpointer did not retry after PASSIVE returned busy=1")
	}
	call(t, s, "heartbeat", heartbeatReq(a))
	requireWALReset(t, s)
}

func TestCheckpointSafetyNetBoundsWALWhenWorkerFails(t *testing.T) {
	s, _, file := testStore(t)
	a, _ := session(t, s, 1)
	_, br := session(t, s, 2)
	recipient := br["agent"].(map[string]any)["name"].(string)

	errWorkerBroken := errors.New("injected passive checkpoint failure")
	var failures atomic.Int32
	retried := make(chan struct{})
	// Worker tries at 16 KiB and fails; writer safety net is set to 32 pages (~131 KiB).
	installCheckpointHook(t, s, file, 16<<10, 32, 5*time.Millisecond, &checkpointHook{
		before: func() error {
			if failures.Add(1) == 2 {
				close(retried)
			}
			return errWorkerBroken
		},
	})

	var maxWAL, prevWAL int64
	resets := 0
	const totalMessages = 80 // >1.5 MiB of dirty B-tree + FTS5 page writes across 80 transactions
	for seq := 1; seq <= totalMessages; seq++ {
		sendPaddedMessage(t, s, a, recipient, seq)
		sz := s.walSize()
		if sz < 0 {
			t.Fatal("cannot read WAL size")
		}
		if sz < prevWAL {
			resets++
		}
		prevWAL = sz
		if sz > maxWAL {
			maxWAL = sz
		}
	}
	waitCheckpoint(t, retried, "worker retry after failure")
	if resets < 3 || maxWAL > 400<<10 {
		t.Fatalf("writer safety-net autocheckpoint did not bound WAL growth: resets=%d, maxWAL=%d bytes", resets, maxWAL)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if got := rowCount(t, reopened, "SELECT COUNT(*) FROM Message"); got != totalMessages {
		t.Fatalf("messages=%d after safety-net checkpoints, want %d", got, totalMessages)
	}
}

func TestCheckpointCloseWaitsForInFlightWorker(t *testing.T) {
	s, _, file := testStore(t)
	a, _ := session(t, s, 1)
	_, br := session(t, s, 2)
	recipient := br["agent"].(map[string]any)["name"].(string)

	before, entered, resume := pauseCheckpoint(t)
	var passes atomic.Int32
	var result checkpointResult
	installCheckpointHook(t, s, file, 16<<10, writerAutocheckpointPages, time.Hour, &checkpointHook{
		before: func() error {
			passes.Add(1)
			return before()
		},
		after: func(got checkpointResult) { result = got },
	})

	sendPaddedMessage(t, s, a, recipient, 1)
	waitCheckpoint(t, entered, "first checkpoint")
	// This write queues another wake and grows the WAL during the first pass.
	// Without cancellation a successful first pass would start a catch-up.
	size := s.walSize()
	sendPaddedMessage(t, s, a, recipient, 2)
	if s.walSize() <= size {
		t.Fatal("WAL did not grow during checkpoint")
	}

	held := holdConsoleRead(s)
	defer held.finish()
	held.waitEntered(t)
	stopped := make(chan struct{})
	cancel := s.stopCheckpoint
	s.stopCheckpoint = sync.OnceFunc(func() { cancel(); close(stopped) })
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- s.Close()
		close(closeDone)
	}()
	defer func() {
		resume()
		held.finish()
		if err := waitCheckpoint(t, closeDone, "Close cleanup"); err != nil {
			t.Errorf("Close during cleanup: %v", err)
		}
	}()
	waitCheckpoint(t, stopped, "worker cancellation")
	waitCheckpoint(t, held.sawCancel, "read cancellation during PASSIVE")
	if err := s.readTransact(t.Context(), func(*transaction) error { return nil }); !errors.Is(err, errStoreClosed) {
		t.Fatalf("new read admitted during shutdown: %v", err)
	}
	held.finish()
	if err := waitCheckpoint(t, held.done, "console read"); !errors.Is(err, context.Canceled) {
		t.Fatalf("read returned %v", err)
	}
	assertCloseStillWaiting(t, closeDone)
	resume()
	if err := waitCheckpoint(t, closeDone, "Close after PASSIVE"); err != nil {
		t.Fatal(err)
	}
	if got := passes.Load(); got != 1 {
		t.Fatalf("shutdown ran %d PASSIVE calls, want only the in-flight call", got)
	}
	if result.err != nil || result.busy != 0 || result.logged <= 0 || result.checkpointed != result.logged {
		t.Fatalf("in-flight PASSIVE did not finish during shutdown: %+v", result)
	}

	// Because Close waited for the worker and closed all handles before unlocking, MarkRestored succeeds at once.
	if err := MarkRestored(t.Context(), file, time.Now()); err != nil {
		t.Fatalf("MarkRestored after Close failed: %v", err)
	}
	reopened, err := Open(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if !reopened.Restored() {
		t.Fatal("expected Restored() == true after MarkRestored")
	}
	if got := rowCount(t, reopened, "SELECT COUNT(*) FROM Message"); got != 2 {
		t.Fatalf("messages=%d after shutdown during checkpoint, want 2", got)
	}
}

func TestCheckpointAbruptEndLosesNoCommittedData(t *testing.T) {
	if os.Getenv("IRIS_TEST_CHECKPOINT_ABRUPT_CHILD") == "1" {
		runAbruptCheckpointChild()
		return
	}
	file := filepath.Join(t.TempDir(), "abrupt.db")
	cmd := exec.Command(os.Args[0], "-test.run=^TestCheckpointAbruptEndLosesNoCommittedData$")
	cmd.Env = append(os.Environ(), "IRIS_TEST_CHECKPOINT_ABRUPT_CHILD=1", "IRIS_TEST_CHECKPOINT_DB="+file)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	var committed []string
	checkpoints := 0
	scanner := bufio.NewScanner(stdout)
	killed := false
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "CHECKPOINT "):
			checkpoints++
		case strings.HasPrefix(line, "COMMITTED "):
			id := strings.TrimPrefix(line, "COMMITTED ")
			committed = append(committed, id)
			if len(committed) >= 35 && checkpoints >= 2 && !killed {
				killed = true
				if killErr := cmd.Process.Kill(); killErr != nil {
					t.Fatal(killErr)
				}
			}
		}
	}
	_ = cmd.Wait()
	if !killed {
		t.Fatalf("child exited before abrupt kill (committed=%d, checkpoints=%d)", len(committed), checkpoints)
	}

	reopened, err := Open(file, nil)
	if err != nil {
		t.Fatalf("reopen after abrupt kill failed: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	var integrity string
	if err := reopened.db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity_check after abrupt kill: %q, err=%v", integrity, err)
	}
	for i, id := range committed {
		if got := rowCount(t, reopened, "SELECT COUNT(*) FROM Message WHERE id=?", id); got != 1 {
			t.Fatalf("committed message %d (%s) missing after abrupt kill", i+1, id)
		}
	}
}

func runAbruptCheckpointChild() {
	file := os.Getenv("IRIS_TEST_CHECKPOINT_DB")
	s, err := Open(file, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(2)
	}
	s.stopCheckpointer()
	_ = s.checkpointDB.Close()
	name := fmt.Sprintf("iris-ckpt-child-%d", checkpointDriverSeq.Add(1))
	sql.Register(name, checkpointHookDriver{hook: &checkpointHook{
		after: func(r checkpointResult) {
			if r.err == nil && r.checkpointed > 0 {
				fmt.Printf("CHECKPOINT %d/%d\n", r.checkpointed, r.logged)
			}
		},
	}})
	ckptDB, err := openWALPool(name, file, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ckpt open:", err)
		os.Exit(2)
	}
	s.checkpointDB = ckptDB
	s.checkpointWALBytes = 20 << 10
	s.checkpointRetry = 2 * time.Millisecond
	s.startCheckpointer()

	regA, err := s.Call(context.Background(), "sessions", Request{
		Client: "codex", Host: "host", Cwd: "/repo/a", Worktree: "/repo/a",
		RemoteURL: "https://example.com/team/abrupt.git", RootCommit: "root", SessionID: "a", Source: "hook",
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "regA:", err)
		os.Exit(2)
	}
	regB, err := s.Call(context.Background(), "sessions", Request{
		Client: "codex", Host: "host", Cwd: "/repo/b", Worktree: "/repo/b",
		RemoteURL: "https://example.com/team/abrupt.git", RootCommit: "root", SessionID: "b", Source: "hook",
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "regB:", err)
		os.Exit(2)
	}
	sender := Request{ExecutionID: regA["execution_id"].(string), Generation: regA["generation"].(int64)}
	recipient := regB["agent"].(map[string]any)["name"].(string)

	for seq := 1; seq <= 500; seq++ {
		msg := sender
		msg.Key = fmt.Sprintf("abrupt-%d", seq)
		msg.To = []string{recipient}
		msg.Subject = fmt.Sprintf("s-%04d", seq)
		msg.Body = fmt.Sprintf("b-%04d-", seq) + strings.Repeat("z", 3500)
		out, err := s.Call(context.Background(), "messages", msg)
		if err != nil {
			fmt.Fprintln(os.Stderr, "send:", err)
			os.Exit(2)
		}
		fmt.Printf("COMMITTED %s\n", out["message_id"].(string))
	}
}
