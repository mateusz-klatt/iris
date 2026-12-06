// Package restorecheck tests a hub backup the way ADR 006 asks: on a copy, in a throwaway hub,
// never on the live database. It shows that a restored hub gives no session the authority it
// had at backup time, and that a monitor whose cursor is ahead of the restored history resets.
package restorecheck

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

// Run copies backup into the empty or missing directory scratch, starts a hub on the copy on a
// loopback port with a token of its own, and checks how the restored hub treats what it holds.
// It writes one line per check to out and fails if any check fails. Nothing outside scratch is
// changed: the backup is only read.
func Run(ctx context.Context, backup, scratch string, out io.Writer) error {
	return RunWithHostTokens(ctx, backup, scratch, false, out)
}

// RunWithHostTokens checks the snapshot for a destination that can require
// host-bound tokens. It rehearses recovery even when the snapshot has blockers.
func RunWithHostTokens(ctx context.Context, backup, scratch string, requireHostTokens bool, out io.Writer) error {
	return run(ctx, backup, scratch, "127.0.0.1:0", requireHostTokens, out)
}

func run(ctx context.Context, backup, scratch, listen string, requireHostTokens bool, out io.Writer) error {
	db, err := prepare(backup, scratch)
	if err != nil {
		return err
	}
	policy, err := store.InspectRestorePolicy(ctx, db, requireHostTokens)
	if err != nil {
		return fmt.Errorf("open the copy: %w", err)
	}
	c := &checker{out: out}
	productionErr := c.reportProductionPolicy(policy)
	active, sample, err := activeSessions(ctx, db)
	if err != nil {
		return err
	}
	if err := store.PrepareRestoreRehearsal(ctx, db, time.Now()); err != nil {
		return fmt.Errorf("prepare the copy for enforced rehearsal: %w", err)
	}
	s, err := store.OpenWithHostTokens(db, nil, "", true)
	if err != nil {
		return fmt.Errorf("open the copy: %w", err)
	}
	defer func() { _ = s.Close() }()

	recovering, err := scalar(db, "SELECT COUNT(*) FROM Execution WHERE state='active' AND recovery_deadline IS NOT NULL") // the copy just opened
	c.check(err == nil && recovering == active, "%d of %d sessions active at backup time are recovering, none live", recovering, active)

	const rehearsalHost = "restore-check"
	token, err := s.AddHostToken(ctx, "restore-check-"+randomToken()[:16], rehearsalHost)
	if err != nil {
		return fmt.Errorf("enroll the rehearsal host: %w", err)
	}
	sampleToken := token
	if sample != nil && sample.host != rehearsalHost {
		sampleToken, err = s.AddHostToken(ctx, "restore-sample-"+randomToken()[:16], sample.host)
		if err != nil {
			return fmt.Errorf("enroll the sampled host: %w", err)
		}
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
	// with a token of its own, and nothing leaves the machine.
	base := "http://" + listener.Addr().String()

	var status struct {
		DatabaseBytes int64  `json:"database_bytes"`
		Stream        string `json:"stream"`
	}
	err = call(ctx, base, owner, "GET", "/v1/status", http.StatusOK, nil, &status)
	c.check(err == nil && status.Stream != "", "the restored hub answers status (database %d bytes)", status.DatabaseBytes)
	// A backup made by `iris admin backup` carries a restore marker, and a hub restored from it
	// runs on a new stream (ADR 006). A copy made any other way, or by an older binary, keeps
	// the stream; that is not a failed check, but the operator should know.
	if policy.Marked {
		c.check(s.Restored() && status.Stream != "" && status.Stream != policy.Stream, "the backup carries a restore marker, and the restored hub runs on a new stream")
	} else if policy.Stream == "" {
		c.line("warn the backup has no restore marker or saved stream. The restored hub initializes a new stream (ADR 006).")
	} else {
		command := "iris admin mark-restored"
		if policy.Enforced {
			command += " --require-host-tokens"
		}
		c.line("warn the backup has no restore marker, so the restored hub keeps its stream: a client that remembers a cursor of that stream can miss attention at or below it (ADR 006). Run `%s` on the copy you restore, before its first start.", command)
	}

	if sample != nil {
		// A host that moved on since the backup presents a newer generation, which the copy has
		// never seen. It must not get the old Execution back.
		cwd := sample.worktree
		if cwd == "" {
			cwd = "/restore-check"
		}
		reg := hubclient.SessionRequest{Client: sample.client, Host: sample.host, SessionID: sample.session, CWD: cwd, Worktree: sample.worktree, Generation: sample.highest + 1, Source: "hook"}
		c.check(lostWithHighest(ctx, base, sampleToken, reg, sample.highest), "a session presenting a generation the backup does not have gets no restored authority (409 lost, highest_generation=%d)", sample.highest)
	} else if active == 0 {
		c.line("no session was active at backup time, so there is no restored authority to test")
	} else {
		c.line("no active session in the backup is eligible for machine enrollment, so there is no restored authority to sample")
	}

	floor := hubclient.SessionRequest{Client: "codex", Host: rehearsalHost, SessionID: "restore-floor-" + randomToken()[:16], CWD: "/restore-check", Worktree: "/restore-check", Source: "hook"}
	c.check(terminalFloor(ctx, base, token, db, floor), "a terminal generation 1 refuses a generation-zero retry with floor 3 (409 lost, highest_generation=1) and leaves no generation 2")

	var fresh hubclient.SessionResponse
	// The monitor needs a session that is new to the copy. A fixed session id is not: the scratch
	// copy an earlier restore-check left holds that check's session, recovering after this start,
	// and a recovering session refuses a registration that brings no generation.
	monitor := floor
	monitor.SessionID = "restore-check-" + randomToken()[:16]
	if err := call(ctx, base, token, "POST", "/v1/sessions", http.StatusOK, monitor, &fresh); err != nil {
		c.check(false, "a new session registers on the restored hub (%v), so its monitor cannot be tested", err)
	} else {
		c.check(resets(ctx, base, token, fresh), "a monitor whose cursor is ahead of the restored history gets a reset")
	}

	removed, err := s.Sweep(ctx)
	c.check(err == nil, "the first retention sweep on the copy would remove %d events, %d idempotency records, %d finished claims, %d Executions, retire %d Agents and remove %d repositories", removed["events"], removed["operations"], removed["claims"], removed["executions"], removed["agents"], removed["repositories"])
	if c.failed > 0 {
		return errors.Join(productionErr, fmt.Errorf("%d of the restore checks failed", c.failed))
	}
	return productionErr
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

func (c *checker) reportProductionPolicy(policy store.RestorePolicy) error {
	mode := func(enforced bool) string {
		if enforced {
			return "enforced"
		}
		return "compatibility"
	}
	c.line("production host-token policy: snapshot %s, destination %s", mode(policy.SavedEnforced), mode(policy.Enforced))
	if policy.BlockingCredentials == 0 {
		return nil
	}
	kind := "active unbound named credential"
	if policy.Marked {
		kind = "active copied named credential"
	}
	if policy.BlockingCredentials != 1 {
		kind += "s"
	}
	err := fmt.Errorf("production startup would refuse the snapshot (%d %s)", policy.BlockingCredentials, kind)
	if policy.Marked {
		// The copied credentials are the ones mark-restored with --require-host-tokens revokes.
		err = fmt.Errorf("%w; on the copy you restore, run iris admin mark-restored --require-host-tokens, then enroll host-bound tokens", err)
	}
	c.line("FAIL %s", err)
	return err
}

// prepare refuses a scratch directory that holds anything, copies the backup into it, and
// returns the copy's path.
func prepare(backup, scratch string) (string, error) {
	info, err := os.Stat(backup)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("the backup is not a regular file")
	}
	// An empty argument names no directory. filepath.Abs would turn it into the working
	// directory and write the copy there.
	if scratch == "" {
		return "", errors.New("the scratch directory is not named")
	}
	// One absolute path names the copy for every reader and writer below; a relative one could
	// resolve one way through the operating system and another way through filepath.Abs. Abs
	// fails only without a working directory, and then MkdirAll of the empty path fails too.
	scratch, absErr := filepath.Abs(scratch)
	if entries, err := os.ReadDir(scratch); err == nil && len(entries) > 0 {
		return "", errors.New("the scratch directory is not empty")
	}
	if err := errors.Join(absErr, os.MkdirAll(scratch, 0o700)); err != nil {
		return "", err
	}
	raw, err := os.ReadFile(backup)
	if err != nil {
		return "", err
	}
	db := filepath.Join(scratch, "hub.db")
	return db, os.WriteFile(db, raw, 0o600)
}

type session struct {
	host, client, session, worktree string
	highest                         int
}

// activeSessions counts every active Execution and samples one eligible for enrollment.
func activeSessions(ctx context.Context, path string) (int, *session, error) {
	// prepare made path absolute.
	dsn := "file:" + (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath() + "?mode=ro&immutable=1"
	db, _ := sql.Open("sqlite", dsn) // the driver only records the name; the query reports errors
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM Execution WHERE state='active'").Scan(&n); err != nil {
		return 0, nil, fmt.Errorf("read the copy: %w", err)
	}
	if n == 0 {
		return 0, nil, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT e.host_id,e.client,e.session_id,e.worktree,
		(SELECT MAX(h.generation) FROM Execution h WHERE h.host_id=e.host_id AND h.client=e.client AND h.session_id=e.session_id)
		FROM Execution e WHERE e.state='active' AND e.client<>'' AND e.client<>'human' AND e.session_id<>'' ORDER BY e.id`)
	if err != nil {
		return n, nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s session
		if err := rows.Scan(&s.host, &s.client, &s.session, &s.worktree, &s.highest); err != nil {
			return n, nil, err
		}
		if config.ValidHostID(s.host) {
			return n, &s, nil
		}
	}
	return n, nil, rows.Err()
}

// scalar reads one number from the copy, on a connection of its own.
func scalar(path, query string, args ...any) (int, error) {
	db, _ := sql.Open("sqlite", path) // the driver only records the name; the query reports errors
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
	res, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != status {
		return fmt.Errorf("%s %s: %s", method, path, res.Status)
	}
	return json.NewDecoder(res.Body).Decode(out)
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
func resets(ctx context.Context, base, token string, fresh hubclient.SessionResponse) bool {
	query := url.Values{
		"execution_id": {fresh.ExecutionID},
		"generation":   {strconv.Itoa(fresh.Generation)},
		"after":        {"1000000000"},
		"stream":       {"from-before-the-restore"},
	}
	target := "ws" + strings.TrimPrefix(base, "http") + "/v1/watch?" + query.Encode()
	dial, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, _, err := dialWatch(dial, target, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}, Subprotocols: []string{"iris.v1"}})
	if err != nil {
		return false
	}
	defer func() { _ = conn.CloseNow() }()
	_, raw, err := conn.Read(dial)
	return err == nil && strings.Contains(string(raw), `"kind":"reset"`)
}
