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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
	"modernc.org/sqlite"
)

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
	ckptDB, err := openSQLite(name, sqlitefile.URI(file), 1, "PRAGMA foreign_keys=ON", "PRAGMA synchronous=FULL", "PRAGMA busy_timeout=5000", "PRAGMA temp_store=MEMORY", "PRAGMA wal_autocheckpoint=0")
	if err != nil {
		t.Fatal(err)
	}
	s.checkpointDB = ckptDB
	s.checkpointWALBytes = walBytes
	s.checkpointRetry = retry
	s.startCheckpointer(file + "-wal")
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

func TestCheckpointPragmasAndOpenFailure(t *testing.T) {
	s, _, file := testStore(t)
	var syncMode, autoPages, sizeLimit int
	var journal string
	if err := s.db.QueryRow("PRAGMA synchronous").Scan(&syncMode); err != nil || syncMode != 2 {
		t.Fatalf("writer synchronous=%d, err=%v; want 2 (FULL)", syncMode, err)
	}
	if err := s.db.QueryRow("PRAGMA wal_autocheckpoint").Scan(&autoPages); err != nil || autoPages != writerSafetyAutocheckpointPages {
		t.Fatalf("writer wal_autocheckpoint=%d, err=%v; want %d", autoPages, err, writerSafetyAutocheckpointPages)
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

	entered := make(chan struct{})
	release := make(chan struct{})
	results := make(chan checkpointResult, 16)
	var firstOnce sync.Once
	installCheckpointHook(t, s, file, 24<<10, writerSafetyAutocheckpointPages, time.Hour, &checkpointHook{
		before: func() error {
			firstOnce.Do(func() {
				close(entered)
				<-release
			})
			return nil
		},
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

	seq := 0
	for {
		seq++
		recordID(sendPaddedMessage(t, s, a, recipient, seq))
		select {
		case <-entered:
			goto inFlight
		default:
		}
		if seq > 40 {
			t.Fatal("WAL size trigger did not start background PASSIVE checkpoint")
		}
	}

inFlight:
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
	wg.Wait()
	close(release)

	res := <-results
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
	installCheckpointHook(t, s, file, 24<<10, writerSafetyAutocheckpointPages, 5*time.Millisecond, &checkpointHook{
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
	case <-time.After(3 * time.Second):
		t.Fatal("background checkpointer did not catch up frames written during checkpoint")
	}
	call(t, s, "heartbeat", heartbeatReq(a))
	if size := s.walSize(); size >= 24<<10 {
		t.Fatalf("expected reset WAL to truncate below 24 KiB, got %d bytes", size)
	}
}

func TestCheckpointLongReaderAndPostCheckpointBlockedReset(t *testing.T) {
	s, _, file := testStore(t)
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
	installCheckpointHook(t, s, file, 24<<10, writerSafetyAutocheckpointPages, 5*time.Millisecond, &checkpointHook{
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
	case <-time.After(3 * time.Second):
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
	case <-time.After(3 * time.Second):
		t.Fatal("checkpointer did not catch up after long reader closed")
	}
	call(t, s, "heartbeat", heartbeatReq(a))
	if size := s.walSize(); size >= 24<<10 {
		t.Fatalf("expected WAL to truncate below 24 KiB after reader release, got %d bytes", size)
	}

	// Sub-case B: a reader opens at the tail of an uncheckpointed WAL (taking WAL_READ_LOCK(1..4)),
	// PASSIVE then backfills 100% of those frames (checkpointed == logged, so retryTimer stays off),
	// and the next commit cannot reset -wal while the reader still holds its WAL read lock, arming
	// the catch-up retry timer.
	holdPassive := make(chan struct{})
	passiveReady := make(chan struct{})
	var holdOnce sync.Once
	installCheckpointHook(t, s, file, 24<<10, writerSafetyAutocheckpointPages, 15*time.Millisecond, &checkpointHook{
		before: func() error {
			holdOnce.Do(func() {
				close(passiveReady)
				<-holdPassive
			})
			return nil
		},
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
	for seq := 20; s.walSize() < 24<<10; seq++ {
		sendPaddedMessage(t, s, a, recipient, seq)
	}
	<-passiveReady
	if _, err := readerConn.ExecContext(t.Context(), "BEGIN DEFERRED"); err != nil {
		t.Fatal(err)
	}
	if err := readerConn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM Message").Scan(&snapshotCount); err != nil {
		t.Fatal(err)
	}
	close(holdPassive)

	var settled checkpointResult
	select {
	case settled = <-fullCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for full checkpoint before blocked-reset sub-case")
	}
	// This write cannot reset -wal because readerConn holds a WAL read mark on frames 1..settled.logged.
	call(t, s, "heartbeat", heartbeatReq(a))
	if size := s.walSize(); size < 24<<10 {
		t.Fatalf("expected pinned reader to prevent WAL truncation, got %d bytes", size)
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
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for catch-up checkpoint after blocked-reset reader closed")
		}
	}
resetReady:
	call(t, s, "heartbeat", heartbeatReq(a))
	if size := s.walSize(); size >= 24<<10 {
		t.Fatalf("expected WAL to truncate below 24 KiB after catch-up, got %d bytes", size)
	}
}

func TestCheckpointRetriesAfterBusyContention(t *testing.T) {
	s, _, file := testStore(t)
	a, _ := session(t, s, 1)
	_, br := session(t, s, 2)
	recipient := br["agent"].(map[string]any)["name"].(string)

	// Pin an early snapshot so a separate FULL checkpoint holds WAL_CKPT_LOCK in its busy handler.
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
	for seq := 2; s.walSize() < 24<<10; seq++ {
		sendPaddedMessage(t, s, a, recipient, seq)
	}

	contender, err := openSQLite("sqlite", sqlitefile.URI(file), 1, "PRAGMA busy_timeout=2000", "PRAGMA temp_store=MEMORY")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = contender.Close() }()
	contenderCtx, cancelContender := context.WithCancel(t.Context())
	defer cancelContender()
	contenderStarted := make(chan struct{})
	contenderDone := make(chan string, 1)
	go func() {
		close(contenderStarted)
		var b, l, c int
		qErr := contender.QueryRowContext(contenderCtx, "PRAGMA wal_checkpoint(RESTART)").Scan(&b, &l, &c)
		contenderDone <- fmt.Sprintf("busy=%d log=%d ckpt=%d err=%v", b, l, c, qErr)
	}()
	<-contenderStarted
	time.Sleep(15 * time.Millisecond)

	busyCh := make(chan checkpointResult, 4)
	fullCh := make(chan checkpointResult, 8)
	installCheckpointHook(t, s, file, 24<<10, writerSafetyAutocheckpointPages, 10*time.Millisecond, &checkpointHook{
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
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PASSIVE busy tuple while RESTART held WAL_CKPT_LOCK")
	}

	cancelContender()
	<-contenderDone
	if _, err := readerConn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}

	// With no new writes, the scheduled retry must recover from (1,-1,-1) and finish the checkpoint.
	select {
	case <-fullCh:
	case <-time.After(3 * time.Second):
		t.Fatal("checkpointer did not retry after PASSIVE returned busy=1")
	}
	call(t, s, "heartbeat", heartbeatReq(a))
	if size := s.walSize(); size >= 24<<10 {
		t.Fatalf("expected WAL to truncate below 24 KiB after busy recovery, got %d bytes", size)
	}
}

func TestCheckpointSafetyNetBoundsWALWhenWorkerFails(t *testing.T) {
	s, _, file := testStore(t)
	a, _ := session(t, s, 1)
	_, br := session(t, s, 2)
	recipient := br["agent"].(map[string]any)["name"].(string)

	errWorkerBroken := errors.New("injected passive checkpoint failure")
	var failures atomic.Int32
	// Worker tries at 16 KiB and fails; writer safety net is set to 32 pages (~131 KiB).
	installCheckpointHook(t, s, file, 16<<10, 32, 5*time.Millisecond, &checkpointHook{
		before: func() error {
			failures.Add(1)
			return errWorkerBroken
		},
	})

	var maxWAL, prevWAL int64
	resets := 0
	const totalMessages = 80 // >1.5 MiB of dirty B-tree + FTS5 page writes across 80 transactions
	for seq := 1; seq <= totalMessages; seq++ {
		sendPaddedMessage(t, s, a, recipient, seq)
		if seq == 20 {
			// Let the retry timer fire at least once while the worker is failing.
			time.Sleep(15 * time.Millisecond)
		}
		sz := s.walSize()
		if sz < prevWAL {
			resets++
		}
		prevWAL = sz
		if sz > maxWAL {
			maxWAL = sz
		}
	}
	if failures.Load() < 2 {
		t.Fatalf("expected failing worker to attempt multiple checkpoints, got %d", failures.Load())
	}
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

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	installCheckpointHook(t, s, file, 16<<10, writerSafetyAutocheckpointPages, time.Hour, &checkpointHook{
		before: func() error {
			once.Do(func() {
				close(entered)
				<-release
			})
			return nil
		},
	})

	written := 0
	for {
		written++
		sendPaddedMessage(t, s, a, recipient, written)
		select {
		case <-entered:
			goto closing
		default:
		}
		if written > 30 {
			t.Fatal("checkpoint worker did not start")
		}
	}

closing:
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- s.Close()
	}()
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned (%v) before in-flight checkpoint worker finished", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close failed after checkpoint worker finished: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not finish after checkpoint worker completed")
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
	if got := rowCount(t, reopened, "SELECT COUNT(*) FROM Message"); got != written {
		t.Fatalf("messages=%d after shutdown during checkpoint, want %d", got, written)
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
	ckptDB, err := openSQLite(name, sqlitefile.URI(file), 1, "PRAGMA foreign_keys=ON", "PRAGMA synchronous=FULL", "PRAGMA busy_timeout=5000", "PRAGMA temp_store=MEMORY", "PRAGMA wal_autocheckpoint=0")
	if err != nil {
		fmt.Fprintln(os.Stderr, "ckpt open:", err)
		os.Exit(2)
	}
	s.checkpointDB = ckptDB
	s.checkpointWALBytes = 20 << 10
	s.checkpointRetry = 2 * time.Millisecond
	s.startCheckpointer(file + "-wal")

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
