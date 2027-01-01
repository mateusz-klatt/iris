package restorecheck

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

// backup represents a database copied for restore on the current hub schema.
func backup(t *testing.T, active bool) string {
	t.Helper()
	path := unmarkedBackup(t, active)
	markBackup(t, path)
	return path
}

func unmarkedBackup(t *testing.T, active bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backup.db")
	s, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if active {
		if _, err := s.Call(context.Background(), "sessions", store.Request{Client: "codex", Host: "laptop", SessionID: "s1", Cwd: "/repo", Worktree: "/repo", Source: "hook"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// toPreNotes gives a current database the shape of schema 54.
const toPreNotes = `DROP TRIGGER note_repository_insert;
DROP TRIGGER note_account_insert;
DROP TABLE NoteRevision;
DROP TABLE ScopedNote;
DROP TABLE RepositoryNoteScope;
DROP TABLE AccountNoteScope;
DROP TABLE NoteDeletion;
DROP TABLE NotePolicy;
DROP TABLE NoteCountLimit;
DROP TABLE NoteStream;
DELETE FROM FeatureEpoch WHERE feature='notes';
PRAGMA user_version=54;`

// Synthetic pre-notes scenarios retain the schema 54 shape. The compat fixture
// separately opens a database written by the actual previous hub.
func preNotesBackup(t *testing.T, active bool) string {
	t.Helper()
	path := unmarkedBackup(t, active)
	execBackup(t, path, toPreNotes)
	return path
}

// markBackup sets the restore marker in the backup at path, as `iris admin backup` does.
func markBackup(t *testing.T, path string) {
	t.Helper()
	db, _ := sql.Open("sqlite", path)
	defer func() { _ = db.Close() }()
	if err := store.MarkRestore(context.Background(), db, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// A restored hub gives no session its backup-time authority, resets a monitor from after the
// backup, and says what the first sweep would remove. A marked backup's hub runs on a new
// stream; an unmarked one keeps its stream, which is a warning, not a failure (ADR 006). The
// backup itself is not changed.
func TestARestoredHubPassesEveryCheck(t *testing.T) {
	for _, tc := range []struct{ active, marked bool }{{true, true}, {false, true}, {true, false}, {false, false}} {
		name := map[bool]string{true: "with a live session", false: "with none"}[tc.active] + map[bool]string{true: ", marked", false: ", unmarked"}[tc.marked]
		active := tc.active
		t.Run(name, func(t *testing.T) {
			var src string
			if tc.marked {
				src = backup(t, active)
			} else {
				src = preNotesBackup(t, active)
			}
			before, _ := os.ReadFile(src)
			var out bytes.Buffer
			if err := Run(context.Background(), src, filepath.Join(t.TempDir(), "scratch"), Options{}, &out); err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}
			text := out.String()
			for _, want := range []string{"recovering, none live", "answers status", "refuses a generation-zero retry with floor 3 (409 lost, highest_generation=1) and leaves no generation 2", "gets a reset", "first retention sweep", "retire 0 Agents and remove 0 repositories"} {
				if !strings.Contains(text, want) {
					t.Fatalf("no %q in\n%s", want, text)
				}
			}
			if !regexp.MustCompile(`answers status \(database [0-9]+ bytes\)`).MatchString(text) {
				t.Fatalf("the size is not a whole number of bytes:\n%s", text)
			}
			if strings.Contains(text, "FAIL") {
				t.Fatal(text)
			}
			if active != strings.Contains(text, "gets no restored authority (409 lost, highest_generation=1)") {
				t.Fatal(text)
			}
			if tc.marked != strings.Contains(text, "runs on a new stream") || tc.marked == strings.Contains(text, "warn the backup has no restore marker") || tc.marked == strings.Contains(text, "Run `iris admin mark-restored` on the copy you restore") {
				t.Fatal(text)
			}
			if after, _ := os.ReadFile(src); !bytes.Equal(before, after) {
				t.Fatal("the backup was changed")
			}
		})
	}
}

func TestRestoreCheckOpensTheNamedScratchCopy(t *testing.T) {
	name := "scratch # %20"
	if runtime.GOOS != "windows" {
		name += "?restored"
	}
	src := backup(t, true)
	var out bytes.Buffer
	if err := Run(context.Background(), src, filepath.Join(t.TempDir(), name), Options{}, &out); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if !strings.Contains(out.String(), "runs on a new stream") {
		t.Fatal(out.String())
	}
}

func TestTheRestoreCheckRequiresATypedConflictWithTheExpectedFloor(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"generic conflict", `{"error":{"code":"conflict","details":{"highest_generation":1}}}`, 409},
		{"old hub", `{"error":{"code":"lost","details":{}}}`, 409},
		{"wrong floor", `{"error":{"code":"lost","details":{"highest_generation":2}}}`, 409},
		{"malformed floor", `{"error":{"code":"lost","details":{"highest_generation":"1"}}}`, 409},
		{"wrong status", `{"error":{"code":"lost","details":{"highest_generation":1}}}`, 502},
		{"different execution", `{"execution_id":"ex_fresh","generation":2}`, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			if lostWithHighest(context.Background(), srv.URL, "test-token", hubclient.SessionRequest{Generation: 3}, 1) {
				t.Fatalf("accepted %d %s", tc.status, tc.body)
			}
		})
	}
}

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTheRestoreCheckFailsIfEndingOrRetryingTheTerminalGenerationGoesWrong(t *testing.T) {
	for _, mode := range []string{"end fails", "G2 was created despite the refusal"} {
		t.Run(mode, func(t *testing.T) {
			real := httpClient
			httpClient = &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
				if mode == "end fails" && strings.HasSuffix(r.URL.Path, "/end") {
					return nil, errors.New("could not end execution")
				}
				if mode == "G2 was created despite the refusal" && r.URL.Path == "/v1/sessions" {
					r = r.Clone(r.Context())
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					_ = r.Body.Close()
					r.Body = io.NopCloser(bytes.NewReader(raw))
					var reg hubclient.SessionRequest
					if err := json.Unmarshal(raw, &reg); err != nil {
						return nil, err
					}
					if reg.RetryGeneration == 3 {
						reg.RetryGeneration = 0
						replaced, _ := json.Marshal(reg)
						r.Body = io.NopCloser(bytes.NewReader(replaced))
						r.ContentLength = int64(len(replaced))
						res, err := http.DefaultTransport.RoundTrip(r)
						if err != nil {
							return nil, err
						}
						var next hubclient.SessionResponse
						decodeErr := json.NewDecoder(res.Body).Decode(&next)
						_ = res.Body.Close()
						if decodeErr != nil || next.Generation != 2 {
							t.Errorf("failed to simulate the unintended generation: %+v, %v", next, decodeErr)
						}
						res.StatusCode = http.StatusConflict
						res.Body = io.NopCloser(strings.NewReader(`{"error":{"code":"lost","details":{"highest_generation":1}}}`))
						return res, nil
					}
				}
				return http.DefaultTransport.RoundTrip(r)
			})}
			t.Cleanup(func() { httpClient = real })
			var out bytes.Buffer
			err := Run(context.Background(), backup(t, false), filepath.Join(t.TempDir(), "scratch"), Options{}, &out)
			if err == nil || !strings.Contains(out.String(), "FAIL a terminal generation 1") {
				t.Fatalf("error = %v\n%s", err, &out)
			}
		})
	}
}

// restore-check can be run on a newly marked copy that an earlier restore-check left. That copy holds
// the earlier check's own session, recovering after the next start, so the monitor check needs a
// session new to the copy: with a fixed one, the hub refused the registration, and the check
// failed as though the monitor had not been reset.
func TestARestoreCheckChecksTheCopyAnEarlierCheckLeft(t *testing.T) {
	first := filepath.Join(t.TempDir(), "first")
	var out bytes.Buffer
	if err := Run(context.Background(), backup(t, false), first, Options{}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	markBackup(t, filepath.Join(first, "hub.db"))
	for range 2 {
		out.Reset()
		if err := Run(context.Background(), filepath.Join(first, "hub.db"), filepath.Join(t.TempDir(), "again"), Options{}, &out); err != nil || !strings.Contains(out.String(), "ok   a monitor whose cursor is ahead of the restored history gets a reset") {
			t.Fatalf("%v\n%s", err, out.String())
		}
	}
}

// It refuses to work anywhere it could overwrite something, and on anything not a database.
func TestTheRestoreCheckRefusesWhatIsNotACleanCopy(t *testing.T) {
	src := backup(t, false)
	used := t.TempDir()
	if err := os.WriteFile(filepath.Join(used, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Run(context.Background(), src, used, Options{}, &out); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("a used scratch directory: %v", err)
	}
	if err := Run(context.Background(), filepath.Dir(src), t.TempDir(), Options{}, &out); err == nil {
		t.Fatal("a directory was taken for a backup")
	}
	if err := Run(context.Background(), filepath.Join(t.TempDir(), "missing.db"), t.TempDir(), Options{}, &out); err == nil {
		t.Fatal("a missing backup was accepted")
	}
	junk := filepath.Join(t.TempDir(), "junk.db")
	if err := os.WriteFile(junk, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), junk, filepath.Join(t.TempDir(), "s"), Options{}, &out); err == nil {
		t.Fatal("a file that is not a database passed")
	}
	// The copy can also become unreadable after the backup was accepted.
	if err := checkScratchIntegrity(t.Context(), junk); err == nil || !strings.Contains(err.Error(), "run SQLite's integrity check") {
		t.Fatalf("an unreadable scratch copy returned %v", err)
	}
}

func TestScratchCopyRefusesAFileCreatedAfterListing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	first := []byte("first rehearsal")
	if err := writeScratchCopy(path, first); err != nil {
		t.Fatal(err)
	}
	if err := writeScratchCopy(path, []byte("second rehearsal")); !errors.Is(err, os.ErrExist) {
		t.Errorf("the second copy did not refuse the first: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, first) {
		t.Fatalf("the first copy changed to %q: %v", got, err)
	}
}

func TestScratchCopyRemovesTheEmptyFileIfProtectionFails(t *testing.T) {
	scratch := t.TempDir()
	path := filepath.Join(scratch, "hub.db")
	failed := errors.New("cannot protect scratch copy")
	real := protectCopy
	t.Cleanup(func() { protectCopy = real })
	protectCopy = func(got string) error {
		if info, err := os.Stat(got); err != nil || info.Size() != 0 || got != path {
			t.Fatalf("expected an empty scratch copy at %q, got %q (%v): %v", path, got, info, err)
		}
		return failed
	}
	if err := Run(t.Context(), backup(t, false), scratch, Options{}, io.Discard); !errors.Is(err, failed) {
		t.Fatalf("expected protection failure, got %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty scratch copy left behind: %v", err)
	}
}

// A check that fails says FAIL and fails the run, so a bad restore cannot read as a good one.
func TestAFailedCheckFailsTheRun(t *testing.T) {
	real := dialWatch
	dialWatch = func(context.Context, string, *websocket.DialOptions) (*websocket.Conn, *http.Response, error) {
		return nil, nil, errors.New("no socket")
	}
	t.Cleanup(func() { dialWatch = real })
	var out bytes.Buffer
	err := Run(context.Background(), backup(t, true), filepath.Join(t.TempDir(), "s"), Options{}, &out)
	if err == nil || !strings.Contains(out.String(), "FAIL a monitor") {
		t.Fatalf("%v\n%s", err, out.String())
	}
}

// A copy that opens as SQLite but not as a hub, and a hub that cannot listen, are errors.
func TestACopyThatIsNotAHubOrNoPortIsAnError(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), backup(t, false), filepath.Join(t.TempDir(), "s"), "256.0.0.1:0", Options{}, &out); err == nil {
		t.Fatal("a hub with no port to listen on passed")
	}
	unrelated := filepath.Join(t.TempDir(), "unrelated.db")
	execBackup(t, unrelated, "CREATE TABLE Unrelated (value TEXT)")
	if err := Run(t.Context(), unrelated, filepath.Join(t.TempDir(), "s"), Options{}, &out); err == nil || !strings.Contains(err.Error(), "unrecognized backup schema") {
		t.Fatalf("an intact SQLite database without hub tables returned %v", err)
	}
	noDeadlines := backup(t, false)
	execBackup(t, noDeadlines, "ALTER TABLE Execution RENAME COLUMN recovery_deadline TO unavailable")
	if err := Run(t.Context(), noDeadlines, filepath.Join(t.TempDir(), "s"), Options{}, &out); err == nil || !strings.Contains(err.Error(), "read the copy: ") {
		t.Fatalf("a copy whose sessions cannot be read returned %v", err)
	}
	odd := filepath.Join(t.TempDir(), "odd.db")
	db, err := sql.Open("sqlite", odd)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"PRAGMA user_version=2", "CREATE TABLE Meta(id INTEGER PRIMARY KEY, stream_id TEXT)", "CREATE TABLE Execution(id TEXT, host_id TEXT, client TEXT, session_id TEXT, worktree TEXT, generation INTEGER, state TEXT, recovery_deadline INTEGER)", "INSERT INTO Execution VALUES('ex','h','codex','s','/w',1,'active',NULL)", "CREATE TABLE Repository(wrong TEXT)"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	if err := Run(context.Background(), odd, filepath.Join(t.TempDir(), "s"), Options{}, &out); err == nil || !strings.Contains(err.Error(), "open the copy") {
		t.Fatalf("a database that is not a hub: %v", err)
	}
}

type brokenTransport struct{}

func (brokenTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no route")
}

// A hub the check cannot reach fails every call it makes, and the run with it.
func TestAnUnreachableHubFailsItsChecks(t *testing.T) {
	real := httpClient
	httpClient = &http.Client{Transport: brokenTransport{}}
	t.Cleanup(func() { httpClient = real })
	var out bytes.Buffer
	err := Run(context.Background(), backup(t, true), filepath.Join(t.TempDir(), "s"), Options{}, &out)
	if err == nil || !strings.Contains(out.String(), "FAIL the restored hub answers status") {
		t.Fatalf("%v\n%s", err, out.String())
	}
	// A session that cannot register is reported as that, not as a monitor that was not reset.
	if !strings.Contains(out.String(), "FAIL a new session registers on the restored hub") || strings.Contains(out.String(), "gets a reset") {
		t.Fatalf("a refused registration was blamed on the monitor:\n%s", out.String())
	}
}

// A scratch directory that cannot be made, and a backup that cannot be read, are errors.
func TestTheCopyNeedsAScratchDirectoryAndAReadableBackup(t *testing.T) {
	src := backup(t, false)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	// Windows reports a regular file, and any path under one, as missing. A name it does not
	// allow is a path it cannot list.
	unlistable := file
	if runtime.GOOS == "windows" {
		unlistable = filepath.Join(filepath.Dir(file), "a|b")
	}
	if err := Run(context.Background(), src, unlistable, Options{}, &out); err == nil || !strings.Contains(err.Error(), "list the scratch directory") {
		t.Fatalf("a scratch path that cannot be listed: %v", err)
	}
	if err := Run(context.Background(), src, file, Options{}, &out); err == nil {
		t.Fatal("a regular file was accepted as scratch directory")
	}
	if err := Run(context.Background(), src, filepath.Join(file, "scratch"), Options{}, &out); err == nil {
		t.Fatal("a scratch directory under a file was accepted")
	}
	// An empty scratch argument is refused by name, not taken as the working directory.
	t.Chdir(t.TempDir())
	if err := Run(context.Background(), src, "", Options{}, &out); err == nil || !strings.Contains(err.Error(), "not named") {
		t.Fatalf("an empty scratch argument: %v", err)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("an empty scratch argument wrote into the working directory: %v %v", entries, err)
	}
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("root reads any file, and Windows file modes do not stop reading")
	}
	if err := os.Chmod(src, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(src, 0o600) })
	if err := Run(context.Background(), src, filepath.Join(t.TempDir(), "s"), Options{}, &out); err == nil {
		t.Fatal("an unreadable backup was copied")
	}
}

func pinNow(t *testing.T, at time.Time) {
	t.Helper()
	real := now
	calls := 0
	now = func() time.Time {
		calls++
		if calls == 1 {
			return at
		}
		// Any second wall-clock read would jump ahead and flip an open 1 ms deadline.
		return at.Add(time.Hour)
	}
	t.Cleanup(func() { now = real })
}

func registerSession(t *testing.T, s *store.Store, host, sessionID string, generations int) string {
	t.Helper()
	ctx := context.Background()
	var exID string
	for g := 1; g <= generations; g++ {
		res, err := s.Call(ctx, "sessions", store.Request{Client: "codex", Host: host, SessionID: sessionID, Cwd: "/repo", Worktree: "/repo", Source: "hook"})
		if err != nil {
			t.Fatal(err)
		}
		exID = res["execution_id"].(string)
		if g < generations {
			if _, err := s.Call(ctx, "end", store.Request{ExecutionID: exID, Generation: int64(g)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return exID
}

func executionState(t *testing.T, path, id string) (state string, deadline sql.NullInt64) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.QueryRow("SELECT state,recovery_deadline FROM Execution WHERE id=?", id).Scan(&state, &deadline); err != nil {
		t.Fatal(err)
	}
	return state, deadline
}

// Active rows whose saved recovery_deadline has already passed expire at startup under store's <=
// rule. restore-check agrees with startup using one wall-clock instant so open deadlines cannot
// flip between counting and opening, does not sample expired rows, and reports their count in a
// plain line when non-zero.
func TestRecoveryDeadlinesAgreeWithStartup(t *testing.T) {
	// Pin the check clock a minute behind wall-clock time so an open deadline 1 ms ahead of at
	// is already past real time.Now() and would fail if store.OpenWithHostTokens used wall time.
	at := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	atMS := at.UnixMilli()

	t.Run("an expired row at the exact deadline", func(t *testing.T) {
		pinNow(t, at)
		src := filepath.Join(t.TempDir(), "backup.db")
		s, err := store.Open(src, nil)
		if err != nil {
			t.Fatal(err)
		}
		expiredID := registerSession(t, s, "expired-host", "s-expired", 1)
		alreadyLostID := registerSession(t, s, "lost-host", "s-lost", 1)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		execBackup(t, src, fmt.Sprintf("UPDATE Execution SET recovery_deadline=%d WHERE id='%s'", atMS, expiredID))
		execBackup(t, src, fmt.Sprintf("UPDATE Execution SET state='lost',recovery_deadline=%d WHERE id='%s'", atMS-60_000, alreadyLostID))
		markBackup(t, src)

		scratch := filepath.Join(t.TempDir(), "scratch")
		var out bytes.Buffer
		if err := Run(context.Background(), src, scratch, Options{RequireHostTokens: true}, &out); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		text := out.String()
		for _, want := range []string{
			"ok   0 of 0 sessions active at backup time are recovering, none live",
			"1 session(s) had already missed their recovery window and expired at startup; their agents start a fresh session or follow the restore floor recovery procedure",
			"no session is recovering, so there is no restored authority to test",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("no %q in\n%s", want, text)
			}
		}
		if strings.Contains(text, "FAIL") || strings.Contains(text, "gets no restored authority") {
			t.Fatal(text)
		}
		if state, _ := executionState(t, filepath.Join(scratch, "hub.db"), expiredID); state != "lost" {
			t.Fatalf("expired row state = %q, want lost", state)
		}
	})

	t.Run("an open saved deadline", func(t *testing.T) {
		pinNow(t, at)
		src := filepath.Join(t.TempDir(), "backup.db")
		s, err := store.Open(src, nil)
		if err != nil {
			t.Fatal(err)
		}
		openID := registerSession(t, s, "open-host", "s-open", 2)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		execBackup(t, src, fmt.Sprintf("UPDATE Execution SET recovery_deadline=%d WHERE id='%s'", atMS+1, openID))
		markBackup(t, src)

		scratch := filepath.Join(t.TempDir(), "scratch")
		var out bytes.Buffer
		if err := Run(context.Background(), src, scratch, Options{RequireHostTokens: true}, &out); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		text := out.String()
		for _, want := range []string{
			"ok   1 of 1 sessions active at backup time are recovering, none live",
			"ok   a session presenting a generation the backup does not have gets no restored authority (409 lost, highest_generation=2)",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("no %q in\n%s", want, text)
			}
		}
		if strings.Contains(text, "FAIL") || strings.Contains(text, "missed their recovery window") {
			t.Fatal(text)
		}
		if state, dl := executionState(t, filepath.Join(scratch, "hub.db"), openID); state != "active" || !dl.Valid || dl.Int64 != atMS+1 {
			t.Fatalf("open row = (%q, %+v), want (active, %d)", state, dl, atMS+1)
		}
	})

	t.Run("a mix of expired, open, and no-deadline rows", func(t *testing.T) {
		pinNow(t, at)
		src := filepath.Join(t.TempDir(), "backup.db")
		s, err := store.Open(src, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Insert the expired row first with a higher generation so sampling it by mistake is
		// immediately visible from highest_generation.
		expiredID := registerSession(t, s, "expired-host", "s-expired", 3)
		openID := registerSession(t, s, "open-host", "s-open", 2)
		liveID := registerSession(t, s, "live-host", "s-live", 1)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		execBackup(t, src, fmt.Sprintf("UPDATE Execution SET recovery_deadline=%d WHERE id='%s'", atMS-21_287, expiredID))
		execBackup(t, src, fmt.Sprintf("UPDATE Execution SET recovery_deadline=%d WHERE id='%s'", atMS+1, openID))
		markBackup(t, src)

		scratch := filepath.Join(t.TempDir(), "scratch")
		var out bytes.Buffer
		if err := Run(context.Background(), src, scratch, Options{RequireHostTokens: true}, &out); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		text := out.String()
		for _, want := range []string{
			"ok   2 of 2 sessions active at backup time are recovering, none live",
			"1 session(s) had already missed their recovery window and expired at startup; their agents start a fresh session or follow the restore floor recovery procedure",
			"ok   a session presenting a generation the backup does not have gets no restored authority (409 lost, highest_generation=2)",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("no %q in\n%s", want, text)
			}
		}
		if strings.Contains(text, "FAIL") {
			t.Fatal(text)
		}
		scratchDB := filepath.Join(scratch, "hub.db")
		if state, _ := executionState(t, scratchDB, expiredID); state != "lost" {
			t.Fatalf("expired row state = %q, want lost", state)
		}
		if state, dl := executionState(t, scratchDB, openID); state != "active" || !dl.Valid || dl.Int64 != atMS+1 {
			t.Fatalf("open row = (%q, %+v), want (active, %d)", state, dl, atMS+1)
		}
		wantLiveDeadline := at.Add(120 * time.Second).UnixMilli()
		if state, dl := executionState(t, scratchDB, liveID); state != "active" || !dl.Valid || dl.Int64 != wantLiveDeadline {
			t.Fatalf("no-deadline row = (%q, %+v), want (active, %d)", state, dl, wantLiveDeadline)
		}
	})

	t.Run("only expired rows", func(t *testing.T) {
		pinNow(t, at)
		src := filepath.Join(t.TempDir(), "backup.db")
		s, err := store.Open(src, nil)
		if err != nil {
			t.Fatal(err)
		}
		firstID := registerSession(t, s, "host-one", "s1", 1)
		secondID := registerSession(t, s, "host-two", "s2", 1)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		execBackup(t, src, fmt.Sprintf("UPDATE Execution SET recovery_deadline=%d WHERE id='%s'", atMS-21_287, firstID))
		execBackup(t, src, fmt.Sprintf("UPDATE Execution SET recovery_deadline=%d WHERE id='%s'", atMS, secondID))
		if err := store.MarkRestoredWithHostTokens(context.Background(), src, at); err != nil {
			t.Fatal(err)
		}

		scratch := filepath.Join(t.TempDir(), "scratch")
		var out bytes.Buffer
		if err := Run(context.Background(), src, scratch, Options{RequireHostTokens: true}, &out); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		text := out.String()
		for _, want := range []string{
			"ok   0 of 0 sessions active at backup time are recovering, none live",
			"2 session(s) had already missed their recovery window and expired at startup; their agents start a fresh session or follow the restore floor recovery procedure",
			"no session is recovering, so there is no restored authority to test",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("no %q in\n%s", want, text)
			}
		}
		if strings.Contains(text, "FAIL") || strings.Contains(text, "gets no restored authority") {
			t.Fatal(text)
		}
		scratchDB := filepath.Join(scratch, "hub.db")
		for _, id := range []string{firstID, secondID} {
			if state, _ := executionState(t, scratchDB, id); state != "lost" {
				t.Fatalf("%s state = %q, want lost", id, state)
			}
		}
	})
}
