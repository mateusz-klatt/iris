// Package restorecheck tests a hub backup the way ADR 006 asks: on a copy, in a throwaway hub,
// never on the live database. It shows that a restored hub gives no session the authority it
// had at backup time, and that a monitor whose cursor is ahead of the restored history resets.
package restorecheck

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/sqlitefile"
	"github.com/mateusz-klatt/iris/internal/store"
)

// Options describe the destination the backup is checked for (ADR 040).
type Options struct {
	// RequireHostTokens says the destination starts with --require-host-tokens.
	RequireHostTokens bool
	// HostTokenMarker is the destination's deployment marker, as iris serve
	// --host-token-marker names it. It is read the way startup reads it; empty reads none.
	HostTokenMarker string
}

// Run copies a stable, standalone backup into the empty or missing directory scratch. It first
// reports whether the destination's startup would accept the untouched snapshot under
// its host-token policy: the snapshot's saved policy, the deployment marker or the flag in opts.
// Then it reports a recovery rehearsal: a hub on the copy, on a loopback port, and how it treats what it
// holds. An enforced rehearsal revokes the copied credentials in scratch and probes with bound
// scratch bearers it enrolls itself; its owner bearer only reads status. Run writes one line per
// check to out and fails if any check fails. Nothing outside scratch is changed: the backup and
// the marker are only read.
func Run(ctx context.Context, backup, scratch string, opts Options, out io.Writer) error {
	return run(ctx, backup, scratch, "127.0.0.1:0", opts, out)
}

func run(ctx context.Context, backup, scratch, listen string, opts Options, out io.Writer) error {
	marker := false
	if opts.HostTokenMarker != "" {
		var err error
		if marker, err = store.HostTokenMarkerEnforced(opts.HostTokenMarker); err != nil {
			return fmt.Errorf("read the destination's host token marker: %w", err)
		}
	}
	copied, err := prepare(ctx, backup, scratch)
	if err != nil {
		return err
	}
	db := copied.path
	if err := checkScratchIntegrity(ctx, db); err != nil {
		return err
	}
	at := now()
	active, expired, sample, err := activeSessions(db, at)
	if err != nil {
		return err
	}
	backedUp, marked := copied.restore.stream, copied.restore.marked
	saved, err := snapshotPolicy(db)
	if err != nil {
		return fmt.Errorf("read the copy's credentials: %w", err)
	}
	c := &checker{out: out}

	var sources []string
	for _, source := range []struct {
		on   bool
		name string
	}{{opts.RequireHostTokens, "--require-host-tokens"}, {marker, "the deployment marker"}, {saved.enforced, "the snapshot's saved policy"}} {
		if source.on {
			sources = append(sources, source.name)
		}
	}
	enforced := len(sources) > 0
	c.line("== production startup on the destination")
	if copied.restore.scoped {
		c.line("the backup carries %d scoped note record(s), %d repository note scope(s), and %d account note scope(s)",
			copied.restore.notes, copied.restore.repositoryScopes, copied.restore.accountScopes)
	}
	switch {
	case !enforced:
		c.line("the destination runs in compatibility mode, where the %d active copied credentials keep working. If it enforces host-bound credentials, pass --require-host-tokens or --host-token-marker (ADR 040).", saved.active)
	case saved.unbound > 0 || (marked && saved.active > 0):
		c.check(false, "an enforced destination (%s) refuses to start this copy: %d copied credentials are active, %d of them unbound. Prepare the copy you restore with `iris admin mark-restored --require-host-tokens`, which revokes them.", strings.Join(sources, ", "), saved.active, saved.unbound)
	case saved.active > 0:
		c.check(false, "an enforced destination (%s) would start this copy, which has no restore marker, with %d copied bound credentials still active. Prepare the copy you restore with `iris admin mark-restored --require-host-tokens`, which revokes them.", strings.Join(sources, ", "), saved.active)
	default:
		c.check(true, "an enforced destination (%s) can start this copy: no copied host credential is active", strings.Join(sources, ", "))
	}
	if !enforced && saved.personal > 0 {
		c.line("warn %d of those credentials belong to computers that people added themselves (ADR 051). One that was removed after the backup works again. After the start, compare `iris token list` with the computers in use, and run `iris token revoke NAME` for the others.", saved.personal)
	}
	if marked {
		c.line("the restore marker revokes every copied connector grant on the first successful startup")
	} else {
		grants, err := snapshotConnectorGrants(ctx, db, at)
		switch {
		case err != nil:
			c.check(false, "count the backup's live connector grants: %v", err)
		case grants > 0:
			c.line("warn a production startup keeps %d live connector grant(s) if it accepts this unmarked backup. A grant revoked after the backup could work again. Run `iris admin mark-restored` on the copy you restore.", grants)
		}
	}

	c.line("== recovery rehearsal on the scratch copy")
	if enforced {
		// Copied credentials would stop an enforced start; the rehearsal is about recovery, so
		// scratch revokes them and keeps the snapshot's restore-marker state.
		if err := store.PrepareRehearsalCopy(ctx, db, at); err != nil {
			return fmt.Errorf("prepare the copy for an enforced hub: %w", err)
		}
	}
	s, err := store.OpenWithHostTokens(db, fixedClock{at: at, start: time.Now()}, "", enforced)
	if err != nil {
		return fmt.Errorf("open the copy: %w", err)
	}
	defer func() { _ = s.Close() }()
	if copied.restore.scoped {
		if err := checkRestoredNotes(ctx, db, copied.restore); err != nil {
			return err
		}
		c.line("ok   the restored copy preserves the note records and isolates their scopes")
	}

	recovering, _ := scalar(db, "SELECT COUNT(*) FROM Execution WHERE state='active' AND recovery_deadline IS NOT NULL") // the copy just opened
	c.check(recovering == active, "%d of %d sessions active at backup time are recovering, none live", recovering, active)
	if expired > 0 {
		c.line("%d session(s) had already missed their recovery window and expired at startup; their agents start a fresh session or follow the restore floor recovery procedure", expired)
	}

	owner := randomToken()
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: hub.New(s, owner, []string{listener.Addr().String()}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()
	// Plain HTTP on purpose: this is a throwaway hub on a loopback port, for this run only,
	// with bearers of its own, and nothing leaves the machine.
	hubURL := url.URL{Scheme: "http", Host: listener.Addr().String()}
	base := hubURL.String()

	var status struct {
		DatabaseBytes int64  `json:"database_bytes"`
		Stream        string `json:"stream"`
	}
	c.check(call(ctx, base, owner, "GET", "/v1/status", http.StatusOK, nil, &status) == nil, "the restored hub answers status (database %d bytes)", status.DatabaseBytes)
	// A backup made by `iris admin backup` carries a restore marker, and a hub restored from it
	// runs on a new stream (ADR 006). A copy made any other way, or by an older binary, keeps
	// the stream; that is not a failed check, but the operator should know.
	if marked {
		c.check(s.Restored() && status.Stream != "" && status.Stream != backedUp, "the backup carries a restore marker, and the restored hub runs on a new stream")
	} else {
		c.line("warn the backup has no restore marker, so the restored hub keeps its stream: a client that remembers a cursor of that stream can miss attention at or below it (ADR 006). Run `iris admin mark-restored` on the copy you restore, before its first start.")
	}
	// Consuming the marker or preparing an enforced rehearsal removes copied grants.
	// The store's list counts only grants that can still act.
	clients, err := s.ListConnectorClients(ctx)
	grants := 0
	for _, client := range clients {
		grants += client.Grants
	}
	switch {
	case err != nil:
		c.check(false, "count the copy's connector grants: %v", err)
	case marked || enforced:
		c.check(grants == 0, "no connector grant copied from the backup is still active in the rehearsal")
	}

	floor := hubclient.SessionRequest{Client: "codex", Host: "restore-check", SessionID: "restore-floor-" + randomToken()[:16], CWD: "/restore-check", Worktree: "/restore-check", Source: "hook"}
	// The probes act as machines. Under enforcement the owner bearer cannot, so they use
	// scratch bearers bound to the exact host each one presents.
	probe := owner
	if enforced {
		c.check(refused(ctx, base, owner, floor, "host_binding_required"), "the owner bearer cannot register a session on the enforced hub (401 host_binding_required)")
		probe, err = s.AddHostToken(ctx, "restore-check", floor.Host)
		c.check(err == nil, "a scratch bearer bound to host %s is enrolled for the probes", floor.Host)
		other := floor
		other.Host = "restore-check-elsewhere"
		c.check(refused(ctx, base, probe, other, "host_mismatch"), "that bearer cannot register a session for another host (401 host_mismatch)")
	}

	switch {
	case sample != nil:
		// A host that moved on since the backup presents a newer generation, which the copy has
		// never seen. It must not get the old Execution back.
		bearer := owner
		if enforced {
			bearer, err = s.AddHostToken(ctx, "restore-check-sample", sample.host)
			c.check(err == nil, "a scratch bearer bound to the sampled session's host is enrolled")
		}
		reg := hubclient.SessionRequest{Client: sample.client, Host: sample.host, SessionID: sample.session, CWD: sample.worktree, Worktree: sample.worktree, Generation: sample.highest + 1, Source: "hook"}
		c.check(lostWithHighest(ctx, base, bearer, reg, sample.highest), "a session presenting a generation the backup does not have gets no restored authority (409 lost, highest_generation=%d)", sample.highest)
	case active > 0:
		c.line("no session active at backup time has a host ID that can be enrolled for a host-bound credential (ADR 040), so restored authority is not tested")
	case expired > 0:
		c.line("no session is recovering, so there is no restored authority to test")
	default:
		c.line("no session was active at backup time, so there is no restored authority to test")
	}

	c.check(terminalFloor(ctx, base, probe, db, floor), "a terminal generation 1 refuses a generation-zero retry with floor 3 (409 lost, highest_generation=1) and leaves no generation 2")

	var fresh hubclient.SessionResponse
	// The monitor needs a session that is new to the copy. A fixed session id is not: the scratch
	// copy an earlier restore-check left holds that check's session, recovering after this start,
	// and a recovering session refuses a registration that brings no generation.
	monitor := floor
	monitor.SessionID = "restore-check-" + randomToken()[:16]
	if err := call(ctx, base, probe, "POST", "/v1/sessions", http.StatusOK, monitor, &fresh); err != nil {
		c.check(false, "a new session registers on the restored hub (%v), so its monitor cannot be tested", err)
	} else {
		c.check(resets(ctx, base, probe, fresh.ExecutionID), "a monitor whose cursor is ahead of the restored history gets a reset")
	}

	removed, err := s.Sweep(ctx)
	if err != nil {
		c.check(false, "the first retention sweep on the copy failed (%v)", err)
	} else {
		c.check(true, "the first retention sweep on the copy would remove %d events, %d idempotency records, %d finished claims, %d past waits, %d Executions, retire %d Agents and remove %d repositories", removed["events"], removed["operations"], removed["claims"], removed["waits"], removed["executions"], removed["agents"], removed["repositories"])
	}
	if err := copied.verifySource(backup); err != nil {
		c.check(false, "verify that the backup is unchanged: %v", err)
	} else {
		c.check(true, "the backup is unchanged")
	}
	if c.failed > 0 {
		return fmt.Errorf("%d of the restore checks failed", c.failed)
	}
	return nil
}

type checker struct {
	out    io.Writer
	failed int
}

func (c *checker) line(format string, args ...any) { _, _ = fmt.Fprintf(c.out, format+"\n", args...) }

func (c *checker) check(ok bool, format string, args ...any) {
	mark := "ok  "
	if !ok {
		mark = "FAIL"
		c.failed++
	}
	c.line(mark+" "+format, args...)
}

// checkScratchIntegrity inspects the isolated copy before the rehearsal can open it for writes.
func checkScratchIntegrity(ctx context.Context, path string) error {
	// An OS-level read-only SQLite connection skips CHECK validation in integrity_check.
	// Open only the scratch file with query_only enabled. The driver reports open errors on the query.
	db, _ := sql.Open("sqlite", sqlitefile.URI(path)+"?mode=rw&_pragma=query_only(1)&_pragma=temp_store(2)")
	defer func() { _ = db.Close() }()
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return fmt.Errorf("run SQLite's integrity check on the scratch copy: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("the scratch copy failed SQLite's integrity check: %s", result)
	}
	return nil
}

// requireStandaloneBackup refuses to silently omit a journal from the copy.
func requireStandaloneBackup(path string) error {
	for _, suffix := range []string{"-wal", "-journal"} {
		info, err := os.Lstat(path + suffix)
		switch {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			return fmt.Errorf("inspect the backup's %s sidecar: %w", suffix, err)
		case !info.Mode().IsRegular() || info.Size() != 0:
			return fmt.Errorf("the backup has a non-empty or non-regular %s sidecar. Make a standalone backup with iris admin backup", suffix)
		}
	}
	return nil
}

// standaloneBackupPath checks both the name the operator gave and the database it resolves to.
func standaloneBackupPath(backup string) (string, fs.FileInfo, error) {
	info, err := os.Stat(backup)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, errors.New("the backup is not a regular file")
	}
	if err := requireStandaloneBackup(backup); err != nil {
		return "", nil, err
	}
	resolved, err := resolveBackupPath(backup)
	if err != nil || resolved == backup {
		return resolved, info, err
	}
	return resolved, info, requireStandaloneBackup(resolved)
}

type preparedCopy struct {
	path, source string
	digest       [sha256.Size]byte
	restore      backupRestoreState
}

func (p preparedCopy) verifySource(backup string) error {
	resolved, _, err := standaloneBackupPath(backup)
	if err != nil {
		return err
	}
	if resolved != p.source {
		return errors.New("the backup resolves to a different file")
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return err
	}
	if sha256.Sum256(raw) != p.digest {
		return errors.New("the backup's contents changed")
	}
	return nil
}

// prepare copies the backup into an empty or missing scratch directory and records the bytes copied.
func prepare(ctx context.Context, backup, scratch string) (preparedCopy, error) {
	resolved, info, err := standaloneBackupPath(backup)
	if err != nil {
		return preparedCopy{}, err
	}
	// An empty argument names no directory. filepath.Abs would turn it into the working
	// directory and write the copy there.
	if scratch == "" {
		return preparedCopy{}, errors.New("the scratch directory is not named")
	}
	// One absolute path names the copy for every reader and writer below. Under a symlinked
	// working directory a relative one resolves one way through the operating system and
	// another through filepath.Abs, which SQLite's URI uses.
	scratch, absErr := filepath.Abs(scratch)
	entries, err := os.ReadDir(scratch)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return preparedCopy{}, fmt.Errorf("list the scratch directory: %w", err)
	}
	if len(entries) > 0 {
		return preparedCopy{}, errors.New("the scratch directory is not empty")
	}
	if absErr != nil {
		return preparedCopy{}, absErr
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return preparedCopy{}, err
	}
	if int64(len(raw)) != info.Size() {
		return preparedCopy{}, errors.New("the backup size changed while being read")
	}
	restore, err := inspectRestoreBackup(ctx, raw, info)
	if err != nil {
		return preparedCopy{}, fmt.Errorf("read the backup's restore metadata: %w", err)
	}
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return preparedCopy{}, err
	}
	db := filepath.Join(scratch, "hub.db")
	if err := writeScratchCopy(db, raw); err != nil {
		return preparedCopy{}, err
	}
	return preparedCopy{path: db, source: resolved, digest: sha256.Sum256(raw), restore: restore}, nil
}

// protectCopy applies the Windows DACL. Tests can simulate a permission failure.
var protectCopy = config.OwnerOnly

func writeScratchCopy(path string, raw []byte) error {
	// Another rehearsal can create hub.db between the directory listing and this open.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err = protectCopy(path); err == nil {
		_, err = f.Write(raw)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(path)
	}
	return err
}

type session struct {
	host, client, session, worktree string
	highest                         int
}

// now returns the wall-clock instant a restore check evaluates against. Tests replace it to
// exercise recovery-deadline boundaries without sleeping or depending on wall-clock speed.
var now = time.Now

// fixedClock pins the store's wall clock to the instant restorecheck inspected the copy, so an
// open recovery_deadline cannot expire between counting active sessions and opening the store.
// Tick stays monotonic for the throwaway hub's own leases.
type fixedClock struct {
	at, start time.Time
}

func (c fixedClock) Now() time.Time { return c.at }
func (c fixedClock) Tick() int64    { return time.Since(c.start).Milliseconds() }

// activeSessions counts the Executions startup will leave recovering at the given instant, counts any active
// rows whose saved recovery_deadline has already passed under store's <= rule, and returns the
// first recovering session whose host ID can be enrolled for a host-bound credential.
func activeSessions(path string, at time.Time) (active, expired int, sample *session, err error) {
	db, _ := sql.Open("sqlite", sqlitefile.URI(path)) // the driver only records the name; the query reports errors
	defer func() { _ = db.Close() }()
	nowMS := at.UnixMilli()
	err = db.QueryRow(`SELECT
 COALESCE(SUM(CASE WHEN recovery_deadline IS NULL OR recovery_deadline>? THEN 1 ELSE 0 END),0),
 COALESCE(SUM(CASE WHEN recovery_deadline IS NOT NULL AND recovery_deadline<=? THEN 1 ELSE 0 END),0)
 FROM Execution WHERE state='active'`, nowMS, nowMS).Scan(&active, &expired)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("read the copy: %w", err)
	}
	for offset := 0; ; offset++ {
		var s session
		err = db.QueryRow(`SELECT e.host_id,e.client,e.session_id,e.worktree,
		(SELECT MAX(h.generation) FROM Execution h WHERE h.host_id=e.host_id AND h.client=e.client AND h.session_id=e.session_id)
		FROM Execution e WHERE e.state='active' AND (e.recovery_deadline IS NULL OR e.recovery_deadline>?) ORDER BY e.rowid LIMIT 1 OFFSET ?`, nowMS, offset).Scan(&s.host, &s.client, &s.session, &s.worktree, &s.highest)
		if errors.Is(err, sql.ErrNoRows) {
			return active, expired, nil, nil
		}
		if err != nil || store.ValidHostID(s.host) {
			return active, expired, &s, err
		}
	}
}

// policy is what the untouched snapshot says about its credentials: whether its saved policy
// enforces host-bound ones, and how many copied ones are active, unbound and an account's own.
type policy struct {
	enforced                  bool
	active, unbound, personal int
}

// snapshotPolicy reads the snapshot's credentials before anything migrates it. Before migration
// 034 a snapshot has no saved policy and binds no credential to a host. Before 046 none belongs to
// an account.
func snapshotPolicy(path string) (policy, error) {
	db, _ := sql.Open("sqlite", sqlitefile.URI(path)) // the driver only records the name; the query reports errors
	defer func() { _ = db.Close() }()
	var p policy
	var tokens, bound, owned, saved int
	err := db.QueryRow(`SELECT
 (SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='HostToken'),
 (SELECT COUNT(*) FROM pragma_table_info('HostToken') WHERE name='host_id'),
 (SELECT COUNT(*) FROM pragma_table_info('HostToken') WHERE name='owner_account_id'),
 (SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='HostTokenPolicy')`).Scan(&tokens, &bound, &owned, &saved)
	if err != nil || tokens == 0 {
		return p, err
	}
	unbound, personal, mode := "1", "0", "'compatibility'"
	if bound == 1 {
		unbound = "host_id IS NULL"
	}
	if owned == 1 {
		personal = "owner_account_id IS NOT NULL"
	}
	if saved == 1 {
		mode = "(SELECT mode FROM HostTokenPolicy WHERE id=1)"
	}
	var saw sql.NullString
	err = db.QueryRow("SELECT COUNT(*),COALESCE(SUM("+unbound+"),0),COALESCE(SUM("+personal+"),0),"+mode+" FROM HostToken WHERE revoked_ms IS NULL").Scan(&p.active, &p.unbound, &p.personal, &saw)
	p.enforced = saw.String == "enforced"
	return p, err
}

func snapshotConnectorGrants(ctx context.Context, path string, at time.Time) (int, error) {
	db, _ := sql.Open("sqlite", sqlitefile.URI(path)) // the query reports open errors
	defer func() { _ = db.Close() }()
	return store.CountCopiedConnectorGrants(ctx, db, at)
}

// scalar reads one number from the copy, on a connection of its own.
func scalar(path, query string, args ...any) (int, error) {
	db, _ := sql.Open("sqlite", sqlitefile.URI(path)) // the driver only records the name; the query reports errors
	defer func() { _ = db.Close() }()
	var n int
	err := db.QueryRow(query, args...).Scan(&n)
	return n, err
}

// dialWatch opens the monitor's socket, and httpClient makes the other calls. Tests replace
// them to see a check fail.
var (
	dialWatch  = websocket.Dial
	httpClient = http.DefaultClient
)

func randomToken() string {
	var b [24]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read always fills b or crashes the program.
	return hex.EncodeToString(b[:])
}

func call(ctx context.Context, base, token, method, path string, status int, body, out any) error {
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, _ := http.NewRequestWithContext(ctx, method, base+path, reader) // method and URL are this package's own
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := hubclient.NoRedirects(httpClient).Do(req)
	if err != nil {
		return hubclient.RequestError(err)
	}
	defer func() { _ = res.Body.Close() }()
	// The status is rendered from its code, and a failed read, which can quote a malformed
	// trailer, as fixed text: the report never repeats what the hub sent.
	if res.StatusCode != status {
		return fmt.Errorf("%s %s: %s", method, path, hubclient.StatusLine(res.StatusCode))
	}
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return hubclient.RequestError(err)
	}
	return json.Unmarshal(raw, out)
}

func lostWithHighest(ctx context.Context, base, token string, reg hubclient.SessionRequest, highest int) bool {
	var reply struct {
		Error struct {
			Code    string `json:"code"`
			Details struct {
				Highest *int `json:"highest_generation"`
			} `json:"details"`
		} `json:"error"`
	}
	err := call(ctx, base, token, "POST", "/v1/sessions", http.StatusConflict, reg, &reply)
	return err == nil && reply.Error.Code == "lost" && reply.Error.Details.Highest != nil && *reply.Error.Details.Highest == highest
}

// refused reports whether registering reg with bearer gets 401 with the given reason.
func refused(ctx context.Context, base, bearer string, reg hubclient.SessionRequest, reason string) bool {
	var reply struct {
		Error struct {
			Code    string `json:"code"`
			Details struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	err := call(ctx, base, bearer, "POST", "/v1/sessions", http.StatusUnauthorized, reg, &reply)
	return err == nil && reply.Error.Code == "unauthorized" && reply.Error.Details.Reason == reason
}

func terminalFloor(ctx context.Context, base, token, db string, reg hubclient.SessionRequest) bool {
	var fresh hubclient.SessionResponse
	if err := call(ctx, base, token, "POST", "/v1/sessions", http.StatusOK, reg, &fresh); err != nil || fresh.Generation != 1 || fresh.ExecutionID == "" {
		return false
	}
	if err := call(ctx, base, token, "POST", "/v1/executions/"+fresh.ExecutionID+"/end", http.StatusOK, map[string]int{"generation": 1}, &struct{}{}); err != nil {
		return false
	}
	reg.RetryGeneration = 3
	ok := lostWithHighest(ctx, base, token, reg, 1)
	terminalOnly, err := scalar(db, `SELECT COUNT(*)=1 AND MAX(generation)=1 AND MAX(state)='ended'
		FROM Execution WHERE host_id=? AND client=? AND session_id=?`, reg.Host, reg.Client, reg.SessionID)
	return ok && err == nil && terminalOnly == 1
}

// resets opens a monitor with a cursor far beyond the restored history, as a monitor that
// lived on after the backup has, and reports whether its first frame is a reset.
func resets(ctx context.Context, base, token, execution string) bool {
	url := "ws" + strings.TrimPrefix(base, "http") + "/v1/watch?execution_id=" + execution + "&after=1000000000&stream=from-before-the-restore"
	dial, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, _, err := dialWatch(dial, url, &websocket.DialOptions{HTTPClient: hubclient.NoRedirects(httpClient), HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}, Subprotocols: []string{"iris.v1"}})
	if err != nil {
		return false
	}
	defer func() { _ = conn.CloseNow() }()
	_, raw, err := conn.Read(dial)
	return err == nil && strings.Contains(string(raw), `"kind":"reset"`)
}
