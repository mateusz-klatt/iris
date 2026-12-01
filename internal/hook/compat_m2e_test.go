//go:build compat

package hook

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
	_ "modernc.org/sqlite"
)

// TestCompatM2eHistoricalHubsStayLost is the live half of transition row 5.
// An enabled shim asks each historical hub to succeed one lost hook execution
// on POST /v1/sessions/succeed/exact. The plain succeed route is never called
// and generation 0 is never registered. v0.1.15 and stage 1a have no exact
// route: the refusal stays lost, without the hub's raw 404, and inserts no
// execution. M1 implements the route and returns a classified shim child, so
// that one child is admitted and is the only new execution.
func TestCompatM2eHistoricalHubsStayLost(t *testing.T) {
	root := compatRepoRoot(t)
	for _, name := range []string{"v0.1.15", "stage1a", "m1"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			hub := startLiveCompatHubAt(t, compatBuildBinary(t, root, compatHistoricalRefs[name]), dir)
			trace := newCompatTrace(t, hub)
			direct := compatHookEnv(t, hub)
			getenv := func(key string) string {
				switch key {
				case "IRIS_HUB_URL":
					return trace.url
				case "CLAUDE_CODE_SESSION_ID":
					return shimSession
				default:
					return direct(key)
				}
			}
			repo := gitRepo(t)
			seed := compatClient(direct, nil)
			reg, err := seed.RegisterSession(t.Context(), hubclient.SessionRequest{
				CommonDir: repo, Client: shimClient, SessionID: shimSession, Host: "compat-host",
				CWD: repo, Worktree: repo, Source: "hook", ClientPID: 42, ClientPIDStartMS: 100,
			})
			if err != nil || reg.Generation != 1 || reg.ExecutionID == "" {
				t.Fatalf("registration = %+v, %v", reg, err)
			}
			dbPath := filepath.Join(dir, "iris.db")
			compatForceLeaseDue(t, dbPath, reg.ExecutionID)
			beforeIDs := compatExecutionIDs(t, dbPath)
			beforeRows := compatExecutionRows(t, dbPath)

			sessions := NewTestSessions(direct("IRIS_TOKEN_FILE"), func() time.Time { return time.Unix(1_800_000_000, 0).UTC() }, nil)
			if err := sessions.Protect(); err != nil {
				t.Fatal(err)
			}
			sessions.SetPublicationGuards(func(context.Context) bool { return true }, func() bool { return true })
			writeShimPredecessor(t, sessions, 1, reg.ExecutionID)
			resolver := &binding.Resolver{
				Hub: compatClient(getenv, nil), Client: shimClient, Host: "compat-host", CWD: repo,
				Getenv: getenv, Ancestor: func() (proc.Ancestor, error) {
					return proc.Ancestor{PID: 42, StartMS: 100, Name: "claude"}, nil
				},
				Evidence: sessions, SuccessionEnabled: func(context.Context) bool { return true },
				ParentAlive: func() bool { return true },
			}
			bound, err := resolver.Resolve(t.Context(), "")
			exchanges := trace.snapshot()
			var exact []compatExchange
			exactAt := -1
			for i, req := range exchanges {
				switch {
				case req.uri == "/v1/sessions/succeed":
					t.Fatalf("%s called the plain succeed route: %+v", name, exchanges)
				case req.method == http.MethodPost && (req.uri == "/v1/sessions" || req.uri == "/v1/sessions/outside"):
					if strings.Contains(req.body, `"generation":0`) || req.uri == "/v1/sessions/outside" {
						t.Fatalf("%s registered on %s: %+v", name, req.uri, exchanges)
					}
					if exactAt >= 0 {
						t.Fatalf("%s registered after the exact call: %+v", name, exchanges)
					}
					if req.status < 400 {
						t.Fatalf("%s registration succeeded before exact succession: %+v", name, req)
					}
				case strings.Contains(req.uri, "/v1/sessions/succeed/exact"):
					exact = append(exact, req)
					if exactAt < 0 {
						exactAt = i
					}
				}
			}
			if len(exact) != 1 || !strings.Contains(exact[0].body, reg.ExecutionID) {
				t.Fatalf("%s exact succeed = %+v, traffic %+v", name, exact, exchanges)
			}
			after := compatExecutionIDs(t, dbPath)
			afterRows := compatExecutionRows(t, dbPath)
			if name == "m1" {
				if err != nil || bound.Generation != 2 || bound.ExecutionID == reg.ExecutionID || bound.HookSeen || !bound.Class.IsHooklessSuccession() || bound.Class.PriorExecutionID != reg.ExecutionID || bound.Class.PriorGeneration != 1 {
					t.Fatalf("m1 successor = %+v %v", bound, err)
				}
				if exact[0].status != http.StatusOK {
					t.Fatalf("m1 exact route status = %d", exact[0].status)
				}
				want := append(append([]string{}, beforeIDs...), bound.ExecutionID)
				slices.Sort(want)
				if !slices.Equal(after, want) {
					t.Fatalf("m1 executions = %v, want %v", after, want)
				}
				raw, readErr := os.ReadFile(executionPath(sessions.memory.name(shimClient, shimSession)))
				rec, decErr := sessionproof.DecodeRecord(raw)
				if readErr != nil || decErr != nil || rec.Origin != sessionproof.OriginShim || rec.ExecutionID != bound.ExecutionID || rec.PriorExecutionID != reg.ExecutionID || rec.Generation != 2 {
					t.Fatalf("m1 published record = %+v read %v decode %v", rec, readErr, decErr)
				}
				var replayed hubclient.SucceedRequest
				if err := json.Unmarshal([]byte(exact[0].body), &replayed); err != nil {
					t.Fatal(err)
				}
				again, againErr := resolver.Hub.Succeed(t.Context(), replayed)
				replayedIDs := compatExecutionIDs(t, dbPath)
				if againErr != nil || again.ExecutionID != bound.ExecutionID || again.Generation != 2 || !slices.Equal(replayedIDs, after) {
					t.Fatalf("m1 replay = %+v %v executions %v, want %v", again, againErr, replayedIDs, after)
				}
				return
			}
			if bound != (binding.Bound{}) || !binding.IsCode(err, "lost") || hubclient.OlderHub(err) ||
				strings.Contains(err.Error(), "not_found") || strings.Contains(err.Error(), "unknown API route") {
				t.Fatalf("%s resolve = %+v %v", name, bound, err)
			}
			if !slices.Equal(beforeIDs, after) || !slices.Equal(beforeRows, afterRows) {
				t.Fatalf("%s executions changed from %v rows %v to %v rows %v after status %d", name, beforeIDs, beforeRows, after, afterRows, exact[0].status)
			}
			if exact[0].status != http.StatusNotFound {
				t.Fatalf("%s exact route status = %d, want 404", name, exact[0].status)
			}
		})
	}
}

func compatOpenHubDB(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	dsn := "file:" + (&url.URL{Path: filepath.ToSlash(dbPath)}).EscapedPath() + "?_pragma=busy_timeout(8000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func compatForceLeaseDue(t *testing.T, dbPath, id string) {
	t.Helper()
	db := compatOpenHubDB(t, dbPath)
	var last error
	for range 20 {
		res, err := db.Exec("UPDATE Execution SET deadline_tick_ms=0 WHERE id=?", id)
		if err != nil {
			last = err
			time.Sleep(50 * time.Millisecond)
			continue
		}
		n, err := res.RowsAffected()
		if err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("execution %s was not stored", id)
		}
		return
	}
	t.Fatalf("could not move the lease: %v", last)
}

type compatExecutionRow struct {
	id         string
	generation int
	state      string
	deadline   int64
}

func compatExecutionRows(t *testing.T, dbPath string) []compatExecutionRow {
	t.Helper()
	db := compatOpenHubDB(t, dbPath)
	rows, err := db.Query("SELECT id, generation, state, deadline_tick_ms FROM Execution ORDER BY generation, id")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []compatExecutionRow
	for rows.Next() {
		var row compatExecutionRow
		if err := rows.Scan(&row.id, &row.generation, &row.state, &row.deadline); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func compatExecutionIDs(t *testing.T, dbPath string) []string {
	t.Helper()
	db := compatOpenHubDB(t, dbPath)
	rows, err := db.Query("SELECT id FROM Execution ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}
