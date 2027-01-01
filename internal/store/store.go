// Package store owns Iris's serialized, transactional domain state.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
	_ "modernc.org/sqlite"
	"modernc.org/sqlite/vfs"
)

//go:embed migrations/001.sql
var schema string

//go:embed migrations/002.sql
var threadsSchema string

//go:embed migrations/003.sql
var namesSchema string

//go:embed migrations/004.sql
var shellSchema string

//go:embed migrations/005.sql
var tokensSchema string

//go:embed migrations/006.sql
var pathKeySchema string

//go:embed migrations/007.sql
var waiterSchema string

//go:embed migrations/008.sql
var attentionSchema string

//go:embed migrations/009.sql
var contactSchema string

//go:embed migrations/010.sql
var watchSeenSchema string

//go:embed migrations/011.sql
var receiptsSchema string

//go:embed migrations/012.sql
var hookSeenSchema string

//go:embed migrations/013.sql
var retentionSchema string

//go:embed migrations/014.sql
var hostReportSchema string

//go:embed migrations/015.sql
var worktreeAliasSchema string

//go:embed migrations/016.sql
var receiptDueSchema string

//go:embed migrations/017.sql
var consoleAccountsSchema string

//go:embed migrations/018.sql
var consoleRevisionSchema string

//go:embed migrations/019.sql
var consoleOwnerActionsSchema string

//go:embed migrations/020.sql
var consoleAssignmentImportSchema string

//go:embed migrations/021.sql
var idleExpirySchema string

//go:embed migrations/022.sql
var reducedShellSchema string

//go:embed migrations/023.sql
var attentionIdentitySchema string

//go:embed migrations/024.sql
var removeConsoleImportSchema string

//go:embed migrations/025.sql
var restoreMarkerSchema string

//go:embed migrations/026.sql
var presenceCursorSchema string

//go:embed migrations/027.sql
var coordinationCursorSchema string

//go:embed migrations/028.sql
var leaseRenewedTickSchema string

//go:embed migrations/029.sql
var successionProvenanceSchema string

//go:embed migrations/030.sql
var processHookIndexSchema string

//go:embed migrations/031.sql
var worktreeScopeSchema string

//go:embed migrations/032.sql
var claimDelegationSchema string

//go:embed migrations/033.sql
var mailboxRetentionSchema string

//go:embed migrations/034.sql
var hostTokenBindingSchema string

//go:embed migrations/035.sql
var correspondenceLabelSchema string

//go:embed migrations/036.sql
var agentPresenceSchema string

//go:embed migrations/037.sql
var visibleMailSchema string

//go:embed migrations/038.sql
var connectorSchema string

//go:embed migrations/039.sql
var connectorOAuthSchema string

//go:embed migrations/040.sql
var connectorRetentionSchema string

//go:embed migrations/041.sql
var connectorSenderSchema string

//go:embed migrations/042.sql
var personDeliverySchema string

//go:embed migrations/043.sql
var connectorRetryTimeSchema string

//go:embed migrations/044.sql
var retryClockSchema string

//go:embed migrations/045.sql
var connectorOwnerSchema string

//go:embed migrations/046.sql
var hostTokenOwnerSchema string

//go:embed migrations/047.sql
var duplicateCopySchema string

//go:embed migrations/048.sql
var voteSchema string

//go:embed migrations/049.sql
var connectorActionSchema string

//go:embed migrations/050.sql
var deliveryAckedSchema string

//go:embed migrations/051.sql
var eventNumbersSchema string

//go:embed migrations/052.sql
var messageScopeSchema string

//go:embed migrations/053.sql
var repositorySearchSchema string

//go:embed migrations/054.sql
var eventExecutionIndexSchema string

// Clock separates lease ticks from persisted wall-clock expiries. Tick must be monotonic
// within a Store's lifetime; client timestamps never participate in lease decisions.
type Clock interface {
	Now() time.Time
	Tick() int64
}
type systemClock struct{ start time.Time }

func (c systemClock) Now() time.Time { return time.Now() }
func (c systemClock) Tick() int64    { return time.Since(c.start).Milliseconds() }

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details"`
}

func (e *Error) Error() string        { return e.Message }
func fail(code, message string) error { return &Error{code, message, map[string]any{}} }

// missing is a lookup's answer when it finds nothing: not_found for sql.ErrNoRows, and any other
// error as it is. A storage failure is not an unknown id: it must fail the transaction, so the
// client retries, instead of reaching the client as a final not_found.
func missing(err error, message string) error {
	return absent(err, "not_found", message)
}

// absent maps an empty lookup to its domain refusal while preserving storage failures.
func absent(err error, code, message string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fail(code, message)
	}
	return err
}

type Store struct {
	notes                    noteRuntime
	noteWrites               noteWriteLimits
	mu                       writerMutex
	db                       *sql.DB
	readDB                   *sql.DB
	authDB                   *sql.DB // checks bearer tokens, apart from the console's reads
	checkpointDB             *sql.DB // runs PASSIVE WAL checkpoints outside Store.mu
	walSize                  func() int64
	checkpointWALBytes       int64
	checkpointRetry          time.Duration
	checkpointWake           chan struct{}
	stopCheckpoint           context.CancelFunc
	checkpointDone           chan struct{}
	tokenUses                tokenUses
	driverName               string
	agentSearches            agentSearchLimiter
	agentSearchBatchMessages int
	agentSearchBatchBytes    int
	// repositorySearchActive is guarded by the writer and published after commit.
	repositorySearchActive bool
	// repositorySearchReads gates member search routing until startup reconciliation turns it on.
	repositorySearchReads atomic.Bool
	// Connector admission only indexes committed access-token digests. Its lock
	// is independent of the writer and the read pool.
	connectorAccessMu       sync.RWMutex
	connectorAccessByDigest map[[32]byte]connectorAccessCandidate
	connectorAccessByGrant  map[string][32]byte
	connectorWriterMu       sync.Mutex
	// connectorSend is whether connectors may send at all. Set before serving.
	connectorSend bool
	// connectorPeople is whether connectors that may send may also name people (ADR 046).
	connectorPeople bool
	// connectorMarkRead, connectorOperate and connectorAccess gate the console mutation and
	// operator scopes of ADR 053. Set before serving.
	connectorMarkRead       bool
	connectorOperate        bool
	connectorAccess         bool
	connectorHandoffs       bool
	connectorHandoffUpdates bool
	connectorWriters        map[string]int
	// The connector clock (connectorNow) is the last connector time handed out, in
	// milliseconds, and the monotonic tick when it was. Startup seeds it from the persisted
	// floor in ConnectorRequestExpiry.
	connectorClockMu   sync.Mutex
	connectorClockMS   int64
	connectorClockTick int64
	// The retry clock (retryNow) is the value that this start resumed from and the monotonic tick
	// at that moment. Only the startup transaction sets them.
	retryClockMS   int64
	retryClockTick int64
	// connectorGrantCursor is where grant cleanup resumes its scan: the expiry and rowid of
	// the last grant it examined. The zero cursor starts from the beginning.
	connectorGrantCursor connectorGrantCursor
	// Connector cleanup deletes up to connectorSweepBatch rows per table in each short
	// transaction, and at most connectorSweepBatches of them in one retention run.
	connectorSweepBatch   int
	connectorSweepBatches int
	// connectorBoot is random for each start. A signed authorization request carries it, so a
	// restart ends every undecided request.
	connectorBoot [16]byte
	// reads is cancelled when Close begins. readMu guards readsClosed and admission
	// onto readWG. Close waits out the reads it cancelled before it closes either
	// pool or releases the database lock: sql.DB.Close does not wait for a Conn
	// that readTransact has checked out, and those reads do not hold Store.mu.
	reads       context.Context
	stopReads   context.CancelFunc
	readMu      sync.Mutex
	readWG      sync.WaitGroup
	readsClosed bool
	lock        *os.File
	clock       Clock
	epoch       int64
	stream      string
	changed     chan struct{}
	// restored says this start consumed a restore marker and so runs on a new stream (ADR 006).
	restored bool
	// hostTokensEnforced is fixed by startup before the store is returned (ADR 040).
	hostTokensEnforced bool
	// transactions is process-local diagnostic state, never part of a durable cursor.
	transactions atomic.Uint64
	// cross counts cross-repository recipient attempts per credential, per minute. It is
	// guarded by mu, which every transaction holds, and lost on restart, which is fine
	// for a rate.
	cross map[string]crossWindow
	// sweepArmed tracks whether the hub's stream expiry sweep is armed.
	// lastExpireTick holds the monotonic tick of the last committed expire or arming.
	sweepArmed         bool
	lastExpireTick     int64
	observeLeaseExpiry func(LeaseExpiry)
	observeSlowWrite   func(SlowWrite)
	writerStats        writerSummaries
	shellReads         shellReadCounts
	// Wake reports and their cleanup tick are guarded by the writer lock.
	wakeReports map[string]wakeReport
	wakeSweepAt int64
	// invitationKey seals claim delegation invitations (#567). It lives only in memory, so a
	// pending invitation ends with the process; an accepted link is stored.
	invitationKey [32]byte
}
type transaction struct {
	// console is set only after transactional account/session authorization.
	console *ConsoleAccount
	// connector is set after live access-token and scope checks in this snapshot.
	connector *connectorAccess
	// Publish these changes only if the write transaction commits. A nil entry
	// forgets the grant's current digest.
	connectorAccessChanges map[string]*connectorAccessCandidate
	// connectorGrantCursor, when set, is published after COMMIT, so a failed cleanup batch
	// does not skip the grants it examined.
	connectorGrantCursor *connectorGrantCursor
	// Enable maintenance only when the transaction that initializes it commits.
	repositorySearchEnabled bool
	// boundHost comes from the current token row in this transaction.
	boundHost string
	// scope limits a member's host token to the member's repositories (ADR 051). Nil sets no limit.
	scope hostScope
	// Only cached may use the original remote spelling to check a pre-cleanup digest.
	legacyRemoteRequest *Request
	conn                *sql.Conn
	ctx                 context.Context
	s                   *Store
	notify              bool
	// expireTick records the monotonic tick of expire calls in this transaction,
	// published to Store.lastExpireTick only after COMMIT.
	expireTick        int64
	hasExpireTick     bool
	connectorWriteKey string
	connectorWriteAt  time.Time
	leaseExpiries     []LeaseExpiry
	// refused is a refusal whose side effects must still commit, such as the
	// waiter a conflicting claim leaves. Call returns it after the commit.
	refused *Error
	// A diagnostic becomes observable only after its replacement generation commits.
	generationChange *GenerationChange
	wakeReport       *wakeReport
	// A combined shell registration can fail after it inserts an Execution.
	insertedExecution string
	// replayed is set when t.succeed returns an already-committed G+1 Execution.
	replayed bool
}

// exec runs a write that streams can observe. A commit in which an exec changed a row
// wakes every connected stream: the hub coalesces commits for 10 ms from the first change
// into one wake, and each woken stream reads the store in its own transaction. Even a
// heartbeat of another Execution can make every connected stream read again (ADR 016).
// execQuiet keeps cursor and bearer-use bookkeeping from waking streams.
func (t *transaction) exec(q string, a ...any) (sql.Result, error) {
	result, err := t.execQuiet(q, a...)
	if err == nil {
		// SQLite reports actual affected rows. Publish only after the surrounding
		// transaction commits, including writes whose scoped revision is trigger-driven.
		if n, _ := result.RowsAffected(); n > 0 {
			t.notify = true
		}
	}
	return result, err
}

// execQuiet persists bookkeeping that cannot change a stream's projection.
// Consumer cursors and bearer-use counters must not create observer feedback.
func (t *transaction) execQuiet(q string, a ...any) (sql.Result, error) {
	return t.conn.ExecContext(t.ctx, q, a...)
}
func (t *transaction) row(q string, a ...any) *sql.Row { return t.conn.QueryRowContext(t.ctx, q, a...) }

// queryRows records both decoding and iteration failures. Callers check Err after
// iteration, so malformed rows cannot escape as a partially successful result.
type queryRows struct {
	*sql.Rows
	scanErr error
}

func (r *queryRows) Scan(dst ...any) { r.scanErr = r.Rows.Scan(dst...) }
func (r *queryRows) Next() bool      { return r.scanErr == nil && r.Rows.Next() }
func (r *queryRows) Err() error {
	if r.scanErr != nil {
		return r.scanErr
	}
	return r.Rows.Err()
}
func (t *transaction) rows(q string, a ...any) (*queryRows, error) {
	rows, err := t.conn.QueryContext(t.ctx, q, a...)
	if err != nil {
		return nil, err
	}
	return &queryRows{Rows: rows}, nil
}
func id(prefix string) string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error
	return prefix + hex.EncodeToString(b[:])
}

func newStreamID() string {
	raw := id("")
	return raw[:8] + "-" + raw[8:12] + "-4" + raw[13:16] + "-a" + raw[17:20] + "-" + raw[20:]
}

// Open opens a store with no external enforcement marker. A persisted SQLite enforcement
// policy still applies.
func Open(filename string, clock Clock) (*Store, error) {
	return openDatabase(filename, clock, statementDriver)
}

// OpenWithHostTokens opens a store with an explicit startup requirement for host-bound
// credentials and the deployment's enforcement marker at marker. The marker belongs to the
// service's state, not to the database path, so retargeting the database (or a directory
// above it) to a compatibility backup does not move it. A persisted enforcement policy
// applies in either case.
func OpenWithHostTokens(filename string, clock Clock, marker string, requireHostTokens bool) (*Store, error) {
	return openDatabaseWithHostTokens(filename, clock, statementDriver, marker, requireHostTokens)
}

// openDatabase permits tests to wrap the real driver at its I/O boundary.
func openDatabase(filename string, clock Clock, driverName string) (*Store, error) {
	return openDatabaseWithHostTokens(filename, clock, driverName, "", false)
}

// openDatabaseWithHostTokens opens the store; markerPath, when not empty, is the external
// enforcement marker, read before the database and published before an enforced COMMIT.
func openDatabaseWithHostTokens(filename string, clock Clock, driverName, markerPath string, requireHostTokens bool) (*Store, error) {
	startup := context.Background()
	if clock == nil {
		clock = systemClock{time.Now()}
	}
	abs, err := resolveDatabasePath(filename, filepath.Abs, filepath.EvalSymlinks)
	if err != nil {
		return nil, err
	}
	lock, err := lockDatabase(abs + ".lock")
	if err != nil {
		return nil, err
	}
	marker := false
	if markerPath != "" {
		// The marker path is made absolute, because Windows publishes through \\?\. Its final
		// component is not resolved: readHostTokenMarker must see a symlink in its place and
		// refuse it. Its directory must already exist with the service's own permissions;
		// iris serve sets up the token file, and with it the default directory, first.
		if markerPath, err = filepath.Abs(markerPath); err == nil {
			marker, err = readHostTokenMarker(markerPath)
		}
		if err != nil {
			unlockDatabase(lock)
			return nil, err
		}
	}
	// A database that is there without the marker looks like an old hub to iris setup, which then
	// installs it without enforcement. So a new enforced hub publishes the marker first: a start that
	// ends anywhere after this line leaves both or only the marker.
	if _, missing := os.Lstat(abs); requireHostTokens && markerPath != "" && !marker && errors.Is(missing, os.ErrNotExist) {
		if err = writeHostTokenMarker(markerPath); err != nil {
			unlockDatabase(lock)
			return nil, fmt.Errorf("publish host token enforcement marker: %w", err)
		}
		marker = true
	}
	if err = createDatabaseFile(abs); err != nil {
		unlockDatabase(lock)
		return nil, err
	}
	// Check the schema before opening a writable handle. Read pending WAL frames
	// through a read-only VFS so a refusal leaves the database and sidecars intact.
	if err = probeStartupSchema(startup, abs, driverName, newReadOnlyVFS); err != nil {
		unlockDatabase(lock)
		return nil, err
	}
	db, err := openWALPool(driverName, abs, writerAutocheckpointPages)
	if err != nil {
		unlockDatabase(lock)
		return nil, err
	}
	reads, stopReads := context.WithCancel(startup)
	s := &Store{
		db: db, driverName: driverName, lock: lock, clock: clock,
		changed: make(chan struct{}), reads: reads, stopReads: stopReads,
		checkpointWALBytes:       defaultCheckpointWALBytes,
		checkpointRetry:          defaultCheckpointRetry,
		agentSearchBatchMessages: defaultAgentSearchMaxMessages,
		agentSearchBatchBytes:    defaultAgentSearchMaxBytes,
	}
	s.connectorAccessByDigest = make(map[[32]byte]connectorAccessCandidate)
	s.connectorAccessByGrant = make(map[string][32]byte)
	s.connectorWriters = make(map[string]int)
	s.connectorSweepBatch, s.connectorSweepBatches = connectorSweepBatch, connectorSweepBatches
	_, _ = rand.Read(s.invitationKey[:]) // crypto/rand.Read never returns an error
	_, _ = rand.Read(s.connectorBoot[:])
	if _, err = db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		_ = s.Close()
		return nil, err
	}
	err = s.transact(startup, "startup", func(t *transaction) error {
		if err := t.migrateSchema(clock.Now); err != nil {
			return err
		}
		if err := t.cleanStoredRemotes(); err != nil {
			return err
		}
		var marked int
		if err := t.row("SELECT COUNT(*) FROM RestoreMarker").Scan(&marked); err != nil {
			return err
		}
		s.restored = marked > 0
		mode, err := t.hostTokenMode()
		if err != nil {
			return err
		}
		s.hostTokensEnforced = requireHostTokens || mode || marker
		if s.hostTokensEnforced {
			if err := t.validateHostTokenStartup(s.restored); err != nil {
				return err
			}
			if !mode {
				if err := t.setHostTokensEnforced(); err != nil {
					return err
				}
			}
			// Publish before COMMIT so an interrupted cutover keeps the floor. Without a
			// deployment marker the SQLite policy is the only record.
			if markerPath != "" && !marker {
				if err := writeHostTokenMarker(markerPath); err != nil {
					return fmt.Errorf("publish host token enforcement marker: %w", err)
				}
			} else if markerPath != "" {
				if err := syncPublishedHostTokenMarker(markerPath, mode); err != nil {
					return fmt.Errorf("sync host token enforcement marker: %w", err)
				}
			}
		}
		// No shell baseline crosses a hub start. An older hub that ran in between could not keep
		// a reduced one current (ADR 018), and one writes full ones without naming the checkout
		// they came from, so they may be another checkout's (ADR 033). The first snapshot after a
		// start only sets a baseline.
		for _, table := range []string{"ReducedShellSnapshot", "ShellSnapshot"} {
			if _, err := t.exec("DELETE FROM " + table); err != nil {
				return err
			}
		}
		if err := t.fillMissingKeys(); err != nil {
			return err
		}
		// A copy made by `iris admin backup` carries a restore marker (ADR 006). Its first start
		// runs on a new stream: a client that remembers a cursor of the copied stream would
		// otherwise take attention committed after the restore, at or below that cursor, for
		// attention it was already told. The marker goes in the same transaction, so a start
		// that fails keeps it for the next one.
		if s.restored {
			if _, err := t.exec("UPDATE Meta SET stream_id=? WHERE id=1", newStreamID()); err != nil {
				return err
			}
			// A restored copy cannot know which connector grants were revoked after its backup,
			// so none survives the restore (ADR 045, D13).
			if _, err := t.execQuiet(dropRestoredCredentialsSQL); err != nil {
				return err
			}
			if _, err := t.exec("DELETE FROM RestoreMarker"); err != nil {
				return err
			}
		}
		if err := t.reconcileNoteStream(s.restored); err != nil {
			return err
		}
		// After a restore forgot it, or in a new database, the connector's request signing key
		// is made here, so the authorization endpoint never writes (ADR 045).
		if _, err := t.execQuiet(ensureConnectorKeySQL, newConnectorKey()); err != nil {
			return err
		}
		if err := t.repairEventNumbers(); err != nil {
			return err
		}
		if err := t.reconcileRepositorySearch(s.restored); err != nil {
			return err
		}
		if _, err := t.exec("UPDATE Meta SET boot_epoch=boot_epoch+1 WHERE id=1"); err != nil {
			return err
		}
		if err := t.saveEventNumbersEpoch(); err != nil {
			return err
		}
		if err := t.saveRepositorySearchEpoch(); err != nil {
			return err
		}
		// The connector clock floor survives restarts, so a clock that went back while the hub
		// was down cannot revive a connector credential that had expired (ADR 045).
		if err := t.row("SELECT m.stream_id,m.boot_epoch,e.floor_ms FROM Meta m JOIN ConnectorRequestExpiry e ON e.id=1 WHERE m.id=1").Scan(&s.stream, &s.epoch, &s.connectorClockMS); err != nil {
			return err
		}
		s.connectorClockTick = clock.Tick()
		if err := t.startRetryClock(); err != nil {
			return err
		}
		if err := t.loadConnectorAccess(); err != nil {
			return err
		}
		if _, err := t.exec("UPDATE Execution SET recovery_deadline=? WHERE state='active' AND recovery_deadline IS NULL", clock.Now().Add(120*time.Second).UnixMilli()); err != nil {
			return err
		}
		// A recovering Execution keeps the deliveries it fetched, so a restart wakes no one for
		// mail already read. One that does not recover loses them in expire, which requeues them.
		// An acknowledgement from before the crash still cannot settle a later fetch: a fetch
		// raises the attempt, and an acknowledgement must name the current one.
		return t.expire()
	})
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	// Console reads share a dedicated query_only pool outside Store.mu so slow snapshots never
	// delay heartbeats, claims, or lease expiry on the single serialized writer connection.
	readDB, err := openSQLite(driverName, readOnlyDSN(abs), 4, "PRAGMA foreign_keys=ON", "PRAGMA query_only=ON", "PRAGMA busy_timeout=5000", "PRAGMA temp_store=MEMORY")
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	s.readDB = readDB
	s.authDB, err = openSQLite(driverName, readOnlyDSN(abs), 2, "PRAGMA foreign_keys=ON", "PRAGMA query_only=ON", "PRAGMA busy_timeout=5000", "PRAGMA temp_store=MEMORY")
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	s.checkpointDB, err = openWALPool(driverName, abs, 0)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	walPath := abs + "-wal"
	s.walSize = func() int64 { return walFileSize(walPath) }
	s.startCheckpointer()
	s.setRepositorySearchReads(true)
	return s, nil
}

// The pool can replace its single connection. Like readOnlyDSN, carry the
// settings in the URI for every open and check them eagerly at startup.
func openWALPool(driverName, abs string, autoPages int) (*sql.DB, error) {
	settings := []string{
		"foreign_keys=ON", "synchronous=FULL", "busy_timeout=5000", "temp_store=MEMORY",
		fmt.Sprintf("wal_autocheckpoint=%d", autoPages),
	}
	if autoPages > 0 {
		// Truncate the WAL when the writer reuses it after a reset. Commits extend
		// the file again as they append new frames.
		settings = append(settings, "journal_size_limit=0")
	}
	dsn := sqlitefile.URI(abs) + "?" + url.Values{"_pragma": settings}.Encode()
	for i := range settings {
		settings[i] = "PRAGMA " + settings[i]
	}
	return openSQLite(driverName, dsn, 1, settings...)
}

func readOnlyDSN(abs string) string {
	return sqlitefile.URI(abs) + "?_pragma=foreign_keys(ON)&_pragma=query_only(ON)&_pragma=busy_timeout(5000)&_pragma=temp_store(2)"
}

// temp_store=MEMORY: the hub's image is FROM scratch, with no temporary directory, and a large
// delete's statement journal or a sort would otherwise need one. A sweep of 17,153 events made
// the hub crash-loop with IOERR_GETTEMPPATH before this (ADR 006's first deploy).
func openSQLite(driverName, dsn string, maxConns int, pragmas ...string) (*sql.DB, error) {
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	for _, q := range pragmas {
		if _, err = db.Exec(q); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return db, nil
}

func newReadOnlyVFS(fsys fs.FS) (string, io.Closer, error) {
	return vfs.New(fsys)
}

// probeFS aliases the probed database to a fixed name so SQLite never treats a basename such as
// ":memory:" as a special URI target while reading pending WAL frames through the read-only VFS.
type probeFS struct {
	dir  fs.FS
	base string
}

func (p probeFS) Open(name string) (fs.File, error) {
	return p.dir.Open(p.base + strings.TrimPrefix(name, "probe.db"))
}

func probeStartupSchema(ctx context.Context, abs, driverName string, newVFS func(fs.FS) (string, io.Closer, error)) error {
	journal, err := startupSidecar(abs + "-journal")
	if err != nil {
		return err
	}
	wal, err := startupSidecar(abs + "-wal")
	if err != nil {
		return err
	}
	// The immutable probe cannot recover a rollback journal. Even a cold
	// nonempty journal is ambiguous here; require offline recovery of the copy.
	// The one exception is a new database whose very first write broke off: nothing was committed,
	// so skip the read-only probe (which cannot read a torn uncommitted first page or roll back a
	// journal over an empty -wal file) and let the writable open undo the journal.
	if journal != nil && journal.Size() != 0 {
		if firstWriteBrokeOff(abs, wal) {
			return nil
		}
		return errors.New("cannot establish the committed schema with a nonempty rollback journal; recover the database offline")
	}
	return withReadOnlySQLiteSnapshot(abs, driverName, wal != nil, newVFS, func(db *sql.DB) error {
		return checkStartupSchema(ctx, db)
	})
}

// withReadOnlySQLiteSnapshot includes committed WAL records without changing
// the database or its sidecars. The caller must rule out a rollback journal.
func withReadOnlySQLiteSnapshot(abs, driverName string, hasWAL bool, newVFS func(fs.FS) (string, io.Closer, error), inspect func(*sql.DB) error) error {
	dsn := sqlitefile.URI(abs) + "?immutable=1&_pragma=query_only(ON)&_pragma=busy_timeout(5000)&_pragma=temp_store(2)"
	if hasWAL {
		id, fsCloser, err := newVFS(probeFS{dir: os.DirFS(filepath.Dir(abs)), base: filepath.Base(abs)})
		if err != nil {
			return err
		}
		defer func() { _ = fsCloser.Close() }()
		dsn = "file:probe.db?vfs=" + id + "&_pragma=locking_mode(EXCLUSIVE)&_pragma=query_only(ON)&_pragma=busy_timeout(5000)&_pragma=temp_store(2)"
	}
	db, err := openSQLite(driverName, dsn, 1)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return inspect(db)
}

// firstWriteBrokeOff reports that the rollback journal belongs to the first write of a new database,
// which SQLite undoes to an empty file when it opens it. The journal's header gives the number of
// pages before the write, and that write makes only the first page. A larger file has other content,
// so there the journal stays ambiguous. SQLite fills in the start of the header, its magic number,
// once the journal is on the disk, and writes to the database only after that. Until then it is zero.
//
// A young database keeps everything in its write-ahead log, and a power cut can bring its deleted
// first journal back. Undoing that write would delete the log, so with one the journal is refused. The
// first write itself never has a log: WAL mode begins with it.
func firstWriteBrokeOff(abs string, wal fs.FileInfo) bool {
	const magic = "\xd9\xd5\x05\xf9\x20\xa1\x63\xd7" // https://sqlite.org/fileformat2.html#the_rollback_journal
	const unsynced = "\x00\x00\x00\x00\x00\x00\x00\x00"
	const pageSize = 4096
	if wal != nil && wal.Size() != 0 {
		return false
	}
	var header [28]byte // magic, record count, nonce, pages before the write, sector size, page size
	info, err := os.Lstat(abs)
	file, openErr := os.Open(abs + "-journal")
	if openErr == nil {
		_, openErr = io.ReadFull(file, header[:])
		_ = file.Close()
	}
	if errors.Join(err, openErr) != nil || binary.BigEndian.Uint32(header[16:]) != 0 || binary.BigEndian.Uint32(header[24:]) != pageSize {
		return false
	}
	start := string(header[:8])
	return start == magic && info.Size() <= pageSize || start == unsynced && info.Size() == 0
}

func startupSidecar(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect database sidecar: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("database sidecar is not a regular file: %q", path)
	}
	return info, nil
}

// checkStartupSchema refuses unknown unversioned data and the reverted ADR 037 schema.
func checkStartupSchema(ctx context.Context, db *sql.DB) error {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == 0 {
		var hasObjects bool
		if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name NOT GLOB 'sqlite_*')").Scan(&hasObjects); err != nil {
			return err
		}
		if hasObjects {
			return errors.New("cannot open an unversioned database with existing schema objects")
		}
		return nil
	}
	var worktreeIdentity, autoClaimScope, priorExecutionID int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='WorktreeIdentity'").Scan(&worktreeIdentity); err != nil {
		return err
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('Repository') WHERE name='auto_claim_scope'").Scan(&autoClaimScope); err != nil {
		return err
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('Execution') WHERE name='prior_execution_id'").Scan(&priorExecutionID); err != nil {
		return err
	}
	if version < 31 && (worktreeIdentity > 0 || autoClaimScope > 0 || ((version == 29 || version == 30) && priorExecutionID == 0)) {
		return fmt.Errorf("cannot open database with reverted ADR 037 schema (user_version=%d); restore the pre-ADR-037 backup", version)
	}
	return nil
}

// errStoreClosed is what a console read receives once Close has begun. The
// database lock is still held until every read that started earlier returns.
var errStoreClosed = errors.New("store closed")

func (s *Store) Close() error {
	// Admit no further console read, then cancel the ones already in readTransact.
	// The flag and the WaitGroup share readMu, so a read cannot pass the gate
	// after Close has decided to wait and then be missed by that wait.
	s.readMu.Lock()
	s.readsClosed = true
	s.readMu.Unlock()
	// Historical fixtures build a Store with no read pool, so there is no cancel.
	if s.stopReads != nil {
		s.stopReads()
	}
	// Both a pending writer and an in-flight PASSIVE can take time. Close
	// the read gate and cancel snapshots before waiting for either.
	s.storeTokenUses(context.Background())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopCheckpointer()
	// sql.DB.Close does not wait for a Conn readTransact has checked out, and
	// those reads do not hold Store.mu. Wait while still holding mu, so no writer
	// begins, then close the pools and only then drop the database lock.
	s.readWG.Wait()
	var readErr error
	if s.checkpointDB != nil {
		readErr = s.checkpointDB.Close()
	}
	if s.readDB != nil {
		readErr = errors.Join(readErr, s.readDB.Close())
	}
	if s.authDB != nil {
		readErr = errors.Join(readErr, s.authDB.Close())
	}
	err := s.db.Close()
	unlockDatabase(s.lock)
	s.lock = nil
	return errors.Join(readErr, err)
}

func (s *Store) beginConsoleRead() error {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	if s.readsClosed {
		return errStoreClosed
	}
	s.readWG.Add(1)
	return nil
}

func (s *Store) endConsoleRead() { s.readWG.Done() }

func (s *Store) Changes() <-chan struct{} { s.mu.Lock(); defer s.mu.Unlock(); return s.changed }

// SetStreamSweep records whether the hub's stream expiry sweep is armed.
// Arming snapshots the monotonic tick so an earlier idle gap is not credited.
func (s *Store) SetStreamSweep(armed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if armed && !s.sweepArmed {
		s.lastExpireTick = s.clock.Tick()
	}
	s.sweepArmed = armed
}

// Restored reports whether this start consumed a restore marker, and so runs on a new stream
// (ADR 006). It never changes after Open.
func (s *Store) Restored() bool { return s.restored }

// HostTokensEnforced reports the durable policy applied when this store opened.
func (s *Store) HostTokensEnforced() bool { return s.hostTokensEnforced }

// TransactionCount reports how many transactions successfully began in this Store.
// It includes transactions that later rolled back and resets when the Store is reopened.
func (s *Store) TransactionCount() uint64 { return s.transactions.Load() }

// writerMutex lets a transaction leave the queue when its own deadline passes,
// without a goroutine that could acquire the lock after the caller has left.
type writerMutex struct {
	init sync.Once
	held chan struct{}
}

func (m *writerMutex) slot() chan struct{} {
	m.init.Do(func() { m.held = make(chan struct{}, 1) })
	return m.held
}

func (m *writerMutex) Lock()   { m.slot() <- struct{}{} }
func (m *writerMutex) Unlock() { <-m.held }

func (m *writerMutex) lock(ctx context.Context) error {
	select {
	case m.slot() <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type lockObserver struct {
	beforeLock  func()
	afterUnlock func(wait, held time.Duration)
}

type lockObserverKey struct{}

func withLockObserver(ctx context.Context, observer lockObserver) context.Context {
	return context.WithValue(ctx, lockObserverKey{}, observer)
}

// WithLockObserver reports time spent waiting for and holding the writer lock.
// The observer runs after unlock, or with zero hold time if the wait was canceled.
func WithLockObserver(ctx context.Context, observe func(wait, held time.Duration)) context.Context {
	return withLockObserver(ctx, lockObserver{afterUnlock: observe})
}

// LeaseExpiry describes a committed monotonic lease expiry in the current boot.
type LeaseExpiry struct {
	ExecutionID                          string
	HeartbeatMode                        bool
	RenewalAgeMS, OverdueMS, ExpireGapMS int64
}

// SetLeaseExpiryObserver observes committed lease losses after releasing the
// writer lock. Recovery deadline and old-epoch losses do not use this observer.
func (s *Store) SetLeaseExpiryObserver(observe func(LeaseExpiry)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observeLeaseExpiry = observe
}

func (s *Store) transact(ctx context.Context, operation string, f func(*transaction) error) error {
	observer, hasObserver := ctx.Value(lockObserverKey{}).(lockObserver)
	if hasObserver && observer.beforeLock != nil {
		observer.beforeLock()
	}
	requested := time.Now()
	if err := s.mu.lock(ctx); err != nil {
		wait := time.Since(requested)
		s.writerStats.abandoned(operation, wait, err)
		if hasObserver {
			observer.afterUnlock(wait, 0)
		}
		return err
	}
	acquired := time.Now()
	observeSlow := s.observeSlowWrite
	timing := SlowWrite{Operation: operation, Wait: acquired.Sub(requested), Failed: true}
	phase, started := &timing.Begin, acquired
	nextPhase := func(next *time.Duration) {
		now := time.Now()
		*phase = now.Sub(started)
		phase, started = next, now
	}
	var expiries []LeaseExpiry
	defer func() {
		released := time.Now()
		observe := s.observeLeaseExpiry
		s.mu.Unlock()
		timing.Held = released.Sub(acquired)
		// On success the final nextPhase(nil) left started at the end of COMMIT.
		// Neither publication nor connection cleanup counts toward a late commit.
		s.writerStats.acquired(ctx, timing, started)
		if hasObserver {
			observer.afterUnlock(timing.Wait, timing.Held)
		}
		for _, expiry := range expiries {
			observe(expiry)
		}
		if observeSlow != nil && timing.Held > slowWriteThreshold {
			observeSlow(timing)
		}
		if !timing.Failed {
			s.wakeCheckpointer()
		}
	}()
	c, err := s.db.Conn(ctx)
	if err != nil {
		nextPhase(nil)
		return err
	}
	defer func() { _ = c.Close() }()
	// Cancellation can be reported after SQLite has executed BEGIN. Install cleanup
	// before starting it, so that error cannot leak an open transaction into the pool.
	defer func() { _, _ = c.ExecContext(context.Background(), "ROLLBACK") }() // also covers cancellation and panics
	defer func() {
		// Stop a failed phase before rollback and connection cleanup.
		if phase != nil {
			nextPhase(nil)
		}
	}()
	if _, err = c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	nextPhase(&timing.Body)
	s.transactions.Add(1)
	tx := &transaction{conn: c, ctx: ctx, s: s}
	if err = f(tx); err != nil {
		return err
	}
	if s.repositorySearchActive || tx.repositorySearchEnabled {
		if err = tx.flushRepositorySearch(); err != nil {
			return err
		}
	}
	// The driver can report cancellation after executing COMMIT. Once ready to commit, get a
	// definite result so post-commit state (connector admission, cursors and stream wakes) stays
	// aligned with SQLite (#864, point 54).
	commitContext := context.WithoutCancel(ctx)
	nextPhase(&timing.Commit)
	_, err = c.ExecContext(commitContext, "COMMIT")
	nextPhase(nil)
	if err != nil {
		return err
	}
	s.repositorySearchActive = s.repositorySearchActive || tx.repositorySearchEnabled
	s.applyConnectorAccess(tx.connectorAccessChanges)
	if tx.wakeReport != nil {
		s.saveWakeReport(*tx.wakeReport)
	}
	if tx.connectorGrantCursor != nil {
		s.connectorGrantCursor = *tx.connectorGrantCursor // only cleanup, holding the writer, uses it
	}
	if tx.hasExpireTick {
		s.lastExpireTick = tx.expireTick
	}
	if tx.connectorWriteKey != "" {
		s.chargeWindow(tx.connectorWriteKey, 1, tx.connectorWriteAt)
	}
	expiries = tx.leaseExpiries
	if tx.notify {
		close(s.changed)
		s.changed = make(chan struct{})
	}
	timing.Failed = false
	return nil
}

func (s *Store) readTransact(ctx context.Context, f func(*transaction) error) error {
	return s.readFrom(ctx, s.readDB, f)
}

func (s *Store) readFrom(ctx context.Context, db *sql.DB, f func(*transaction) error) error {
	if err := s.beginConsoleRead(); err != nil {
		return err
	}
	defer s.endConsoleRead()
	// The caller's deadline and Close both end the snapshot. Close waits until
	// this returns, so a read cannot still hold SQLite after the lock is released.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.reads, cancel)
	defer stop()
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	// Cancellation can be reported after SQLite has executed BEGIN DEFERRED. Install cleanup
	// before starting it, so an aborted call never leaves a read snapshot pinned on the connection.
	defer func() { _, _ = c.ExecContext(context.Background(), "ROLLBACK") }()
	if _, err = c.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return err
	}
	s.transactions.Add(1)
	tx := &transaction{conn: c, ctx: ctx, s: s}
	if err = f(tx); err != nil {
		return err
	}
	_, err = c.ExecContext(ctx, "COMMIT")
	return err
}

const (
	stallThresholdMS = 5000
	stallStepMS      = 20000
	stallCapMS       = 60000
)

// stallCapSQL returns the SQL expression for an Execution's stall-credit deadline ceiling.
func stallCapSQL(prefix string) string {
	return prefix + `lease_renewed_tick_ms+CASE WHEN ` + prefix + `heartbeat_mode<>0 THEN 60000 ELSE 900000 END+?`
}

// stallCreditWhereSQL returns the shared SQL predicate identifying non-recovering active
// Executions in the current epoch whose deadline fell due in (prev, tick] and remains below cap.
func stallCreditWhereSQL(prefix string) string {
	return prefix + `recovery_deadline IS NULL AND ` + prefix + `boot_epoch=? AND ` +
		prefix + `deadline_tick_ms>? AND ` + prefix + `deadline_tick_ms<=? AND ` +
		stallCapSQL(prefix) + `>?`
}

var creditStallSQL = `UPDATE Execution SET deadline_tick_ms=MIN(?+?,` + stallCapSQL("") + `) WHERE state='active' AND ` + stallCreditWhereSQL("")

// stallCreditGap reports the previous committed expire tick in this transaction or store
// and whether a monotonic gap past 5 s with the stream sweep armed qualifies as a hub stall.
func (t *transaction) stallCreditGap(tick int64) (prev int64, stalled bool) {
	prev = t.s.lastExpireTick
	if t.hasExpireTick {
		prev = t.expireTick
	}
	return prev, t.s.sweepArmed && tick-prev > stallThresholdMS
}

// stallCreditArgs returns the bound parameters matching stallCreditWhereSQL.
func (t *transaction) stallCreditArgs(prev, tick int64) []any {
	return []any{t.s.epoch, prev, tick, stallCapMS, tick}
}

const expiredExecutionsWhere = `WHERE state='active' AND
 ((recovery_deadline IS NOT NULL AND recovery_deadline<=?) OR
 (recovery_deadline IS NULL AND (boot_epoch<>? OR deadline_tick_ms<=?)))`
const expireExecutionsSQL = `UPDATE Execution SET state='lost' ` + expiredExecutionsWhere + ` RETURNING id`

const observeExpirySQL = expireExecutionsSQL + `,heartbeat_mode,lease_renewed_tick_ms,deadline_tick_ms,boot_epoch,recovery_deadline IS NULL`

const expiredClaimsSQL = `SELECT c.fence,c.repository_id FROM Claim c JOIN Execution e ON e.id=c.execution_id
 WHERE c.revoked_ms IS NULL AND (e.state<>'active' OR (c.expires_ms IS NOT NULL AND c.expires_ms<=?))`

const missedReceiptsSQL = `SELECT id,recipient_agent_id FROM Delivery WHERE receipt_due_ms IS NOT NULL AND receipt_due_ms<=? AND id NOT IN (SELECT delivery_id FROM Ack)`

const requeueExecutionSQL = `SELECT id,recipient_agent_id FROM Delivery WHERE execution_id=? AND NOT EXISTS (SELECT 1 FROM Ack WHERE delivery_id=Delivery.id)`

const expireConsoleSessionsSQL = `DELETE FROM ConsoleSession WHERE expires_ms<=?`

func (t *transaction) expire() error {
	now, tick := t.s.clock.Now().UnixMilli(), t.s.clock.Tick()
	prev, stalled := t.stallCreditGap(tick)
	if stalled {
		args := append([]any{tick, stallStepMS, stallCapMS}, t.stallCreditArgs(prev, tick)...)
		if _, err := t.execQuiet(creditStallSQL, args...); err != nil {
			return err
		}
	}
	t.expireTick, t.hasExpireTick = tick, true
	observed := t.s.observeLeaseExpiry != nil
	q := expireExecutionsSQL
	if observed {
		q = observeExpirySQL
	}
	rows, err := t.rows(q, now, t.s.epoch, tick)
	if err != nil {
		return err
	}
	var lost []string
	for rows.Next() {
		var ex string
		if observed {
			var heartbeatMode, ordinaryLease bool
			var renewed, deadline, epoch int64
			rows.Scan(&ex, &heartbeatMode, &renewed, &deadline, &epoch, &ordinaryLease)
			if ordinaryLease && epoch == t.s.epoch {
				t.leaseExpiries = append(t.leaseExpiries, LeaseExpiry{
					ExecutionID: ex, HeartbeatMode: heartbeatMode,
					RenewalAgeMS: tick - renewed, OverdueMS: tick - deadline, ExpireGapMS: tick - prev,
				})
			}
		} else {
			rows.Scan(&ex)
		}
		lost = append(lost, ex)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	if err = t.settleLost(lost, now); err != nil {
		return err
	}
	return t.wakeMissedReceipts(now)
}

// settleLost finishes the loss of the Executions that this transaction marked lost: it announces
// it, ends their claims and every expired one, and frees the mail they had fetched.
func (t *transaction) settleLost(lost []string, now int64) error {
	// A lost session changes what the console shows even when it held no claims, so it moves
	// the event cursor the console refreshes on. Its claims, if any, end below.
	// This one event, not one per Execution, is also how a stream learns that its
	// Execution is lost. The UPDATE that marked it runs through rows, which does not notify.
	// The event wakes the stream; its next read fails the liveness check and closes
	// the socket.
	if len(lost) > 0 {
		if err := t.event("", "", "changed", ""); err != nil {
			return err
		}
	}
	rows, err := t.rows(expiredClaimsSQL, now)
	if err != nil {
		return err
	}
	type expired struct {
		f int64
		r string
	}
	var old []expired
	for rows.Next() {
		var x expired
		rows.Scan(&x.f, &x.r)
		old = append(old, x)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, x := range old {
		if _, err = t.exec("UPDATE Claim SET revoked_ms=? WHERE fence=?", now, x.f); err != nil {
			return err
		}
		if err = t.wakeWaiters(x.r); err != nil {
			return err
		}
	}
	// Requeue only the Executions that changed state in this transaction. A scan
	// of every ended Execution would grow with history on every maintenance wake.
	for _, ex := range lost {
		if err := t.recordAgentTerminalState(ex, now); err != nil {
			return err
		}
		if err = t.requeue(ex); err != nil {
			return err
		}
	}
	return nil
}

// wakeMissedReceipts wakes, once, each delivery whose fetch asked for a receipt that has not come
// by its due time (ADR 010): the response was likely lost, and the mail is still the fetcher's.
// A delivery acked or fetched again since is not woken for the older fetch: an ack settles it,
// and a newer fetch has set a new due time.
func (t *transaction) wakeMissedReceipts(now int64) error {
	rows, err := t.rows(missedReceiptsSQL, now)
	if err != nil {
		return err
	}
	type missed struct{ id, agent string }
	var all []missed
	for rows.Next() {
		var m missed
		rows.Scan(&m.id, &m.agent)
		all = append(all, m)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, m := range all {
		if _, err = t.exec("UPDATE Delivery SET receipt_due_ms=NULL WHERE id=?", m.id); err != nil {
			return err
		}
		if err = t.event(m.agent, "", "inbox_changed", m.id); err != nil {
			return err
		}
	}
	return nil
}

// requeue frees the unacknowledged deliveries of an Execution that just ended or was lost, and
// wakes their recipient: the mail was fetched, but whoever fetched it is gone, so nobody may
// have read it. Each is announced once, because a freed delivery no longer matches.
func (t *transaction) requeue(ex string) error {
	rows, err := t.rows(requeueExecutionSQL, ex)
	if err != nil {
		return err
	}
	type freed struct{ id, agent string }
	var all []freed
	for rows.Next() {
		var f freed
		rows.Scan(&f.id, &f.agent)
		all = append(all, f)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, f := range all {
		if _, err = t.exec("UPDATE Delivery SET execution_id=NULL,attention=1,receipt_due_ms=NULL WHERE id=?", f.id); err != nil {
			return err
		}
		if err = t.event(f.agent, "", "inbox_changed", f.id); err != nil {
			return err
		}
	}
	return nil
}
func (t *transaction) event(agent, ex, kind, object string) error {
	return t.eventAt(agent, ex, kind, object, "", "")
}

// eventAt records an event. worktreeKey and repo are set on claim_available.
// Waking deletes the Waiter, so the event has to remember the waiter's checkout
// and the repository that owned the wait. Replay must not guess that repository
// from the Execution: a submodule wait belongs to the submodule (ADR 033).
// Every other event leaves both columns null.
func (t *transaction) eventAt(agent, ex, kind, object, worktreeKey, repo string) error {
	now := t.s.clock.Now().UnixMilli()
	if agent == "" {
		_, err := t.exec("INSERT INTO Event(kind,agent_id,execution_id,object_id,created_ms,worktree_key,repository_id) VALUES(?,NULL,NULLIF(?,''),?,?,NULLIF(?,''),NULLIF(?,''))", kind, ex, object, now, worktreeKey, repo)
		if err == nil {
			t.notify = true
		}
		return err
	}
	var seq int64
	if err := t.row("UPDATE Agent SET event_seq=event_seq+1 WHERE id=? RETURNING event_seq", agent).Scan(&seq); err != nil {
		return err
	}
	if _, err := t.exec("INSERT INTO Event(kind,agent_id,execution_id,object_id,created_ms,worktree_key,repository_id,agent_seq) VALUES(?,?,NULLIF(?,''),?,?,NULLIF(?,''),NULLIF(?,''),?)", kind, agent, ex, object, now, worktreeKey, repo, seq); err != nil {
		return err
	}
	if kind == "inbox_changed" {
		if _, err := t.exec("UPDATE Delivery SET attention_seq=? WHERE id=?", seq, object); err != nil {
			return err
		}
	}
	t.notify = true
	return nil
}
func (t *transaction) cached(e execution, key, route string, request Request) (map[string]any, bool, error) {
	if key == "" {
		return nil, false, fail("bad_request", "a retry key is required")
	}
	var old []byte
	var result string
	err := t.row("SELECT request_hash,result_json FROM Operation WHERE principal_agent_id=? AND key=?", e.AgentID, key).Scan(&old, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	// key_reused takes the hook's fail-open path and would turn a refusal into an
	// allow. A v0.1.13 row still matches, and so does a later spelling of a checkout
	// this hub has already established. An unidentified path stays in the hash, so
	// a cache hit cannot replay one checkout's allow for another.
	stored := hex.EncodeToString(old)
	fresh, err := t.operationHash(e, route, request)
	if err != nil {
		return nil, false, err
	}
	if stored != hex.EncodeToString(fresh) && stored != hex.EncodeToString(legacyOperationHash(route, request)) {
		matches, err := t.matchesLegacyRemoteHash(e, stored, route, request.Source)
		if err != nil {
			return nil, false, err
		}
		if !matches {
			return nil, false, fail("key_reused", "retry key was used for a different request")
		}
	}
	var out map[string]any
	decoder := json.NewDecoder(strings.NewReader(result))
	decoder.UseNumber()
	err = decoder.Decode(&out)
	return out, true, err
}
func (t *transaction) remember(e execution, key, route string, request Request, result any) error {
	body, _ := json.Marshal(result) // results are hub-owned JSON maps, never client metadata
	hash, err := t.operationHash(e, route, request)
	if err != nil {
		return err
	}
	// Only an older hub still ages the record by created_ms.
	_, err = t.exec("INSERT INTO Operation(principal_agent_id,key,request_hash,result_json,created_ms,retry_ms) VALUES(?,?,?,?,?,?)", e.AgentID, key, hash, string(body), t.s.clock.Now().UnixMilli(), t.retryNow())
	return err
}

func createDatabaseFile(filename string) error {
	file, err := os.OpenFile(filename, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	return file.Close()
}

func resolveDatabasePath(filename string, absolute, evalLinks func(string) (string, error)) (string, error) {
	abs, err := absolute(filename)
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
		return "", err
	}
	if real, evalErr := evalLinks(abs); evalErr == nil {
		abs = real
	} else if !errors.Is(evalErr, os.ErrNotExist) {
		return "", evalErr
	} else {
		parent, evalErr := evalLinks(filepath.Dir(abs))
		if evalErr != nil {
			return "", evalErr
		}
		abs = filepath.Join(parent, filepath.Base(abs))
	}
	return abs, nil
}
