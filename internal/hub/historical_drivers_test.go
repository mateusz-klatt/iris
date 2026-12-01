//go:build compat

package hub

import (
	"database/sql"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/compattest"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestCompatM2fHubWireVersions(t *testing.T) {
	for _, tc := range []struct {
		hub                 string
		schema              int
		exact, plain        string
		classifiedHeartbeat bool
	}{
		{"v0.1.15", 28, "not_found", "not_found", false},
		{"stage1a", 29, "not_found", "lost", false},
		{"m1", 29, "lost", "not_found", true},
		// stage1b is this tree: its schema is the latest migration (031/032 came with #480, 033 with ADR 006 retention).
		{"stage1b", 33, "lost", "not_found", true},
	} {
		t.Run(tc.hub, func(t *testing.T) {
			client, dbPath := compatWireHub(t, tc.hub)
			ctx := t.Context()
			reg, err := client.RegisterSession(ctx, hubclient.SessionRequest{
				Client: "claude", Host: "host", SessionID: "wire", CWD: "/repo/w",
				Worktree: "/repo/w", Branch: "main", Source: "hook",
			})
			if err != nil || reg.ExecutionID == "" || reg.Generation != 1 {
				t.Fatalf("register: %+v, %v", reg, err)
			}
			bound, err := client.Bind(ctx, hubclient.BindRequest{
				Client: "claude", Host: "host", SessionID: "wire", SuccessionProof: true,
			})
			if err != nil || bound.ExecutionID != reg.ExecutionID || bound.Generation != reg.Generation {
				t.Fatalf("bind: %+v, %v", bound, err)
			}
			wantKind := hubclient.CandidateUnclassified
			if tc.classifiedHeartbeat {
				wantKind = hubclient.CandidateOrdinary
			}
			if class, err := bound.Classify(); err != nil || class.Kind != wantKind || !class.HookSeen {
				t.Fatalf("bind classification: %+v, %v; want kind %v with hook", class, err, wantKind)
			}
			hb, err := client.Heartbeat(ctx, reg.ExecutionID, hubclient.HeartbeatRequest{
				Generation: reg.Generation, Source: "shim", SuccessionProof: true,
			})
			if err != nil || hb.ExecutionID != reg.ExecutionID || hb.Generation != reg.Generation || hb.LeaseMS != 60000 {
				t.Fatalf("heartbeat: %+v, %v; want execution %s with a 60 s lease", hb, err, reg.ExecutionID)
			}
			if class, err := hb.Classify(); err != nil || class.Kind != wantKind {
				t.Fatalf("heartbeat classification: %+v, %v; want kind %v", class, err, wantKind)
			}

			// A live predecessor cannot succeed. The two paths differ in whether the
			// route rejects its proof or the HTTP dispatcher rejects the route.
			req := hubclient.SucceedRequest{
				Client: "claude", Host: "host", SessionID: "wire", Source: "shim",
				PriorExecutionID: reg.ExecutionID, PriorGeneration: reg.Generation,
			}
			if _, err := client.Succeed(ctx, req); !hubclient.IsCode(err, tc.exact) || hubclient.OlderHub(err) != (tc.exact == "not_found") {
				t.Fatalf("exact route: %v; want %s", err, tc.exact)
			}
			if err := client.Do(ctx, http.MethodPost, "/v1/sessions/succeed", req, nil); !hubclient.IsCode(err, tc.plain) {
				t.Fatalf("plain route: %v; want %s", err, tc.plain)
			}
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			var schema, executions, generation int
			var id, state string
			err = db.QueryRowContext(ctx, `SELECT (SELECT user_version FROM pragma_user_version),
				(SELECT count(*) FROM Execution), id, generation, state FROM Execution`).Scan(&schema, &executions, &id, &generation, &state)
			if err != nil || schema != tc.schema || executions != 1 || id != reg.ExecutionID || generation != 1 || state != "active" {
				t.Fatalf("SQLite after refusals: schema=%d executions=%d id=%s generation=%d state=%s err=%v",
					schema, executions, id, generation, state, err)
			}
		})
	}
}

func compatWireHub(t *testing.T, name string) (*hubclient.Client, string) {
	t.Helper()
	dir := t.TempDir()
	db := filepath.Join(dir, "iris.db")
	if ref, historical := compattest.HistoricalRefs[name]; historical {
		h := compattest.StartHubAt(t, compattest.BuildHistorical(t, compattest.RepoRoot(t), ref), dir)
		return h.Client(), db
	}
	s, err := store.Open(db, newLockedClock(time.Unix(1_800_000_000, 0)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	h := startMixedHub(s)
	t.Cleanup(h.Close)
	return &hubclient.Client{Config: mixedHubConfig{url: h.URL, token: "secret"}}, db
}
