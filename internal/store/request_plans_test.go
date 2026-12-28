package store

import (
	"strings"
	"testing"
	"time"
)

// outsideAliasLookup is the step of a query plan that finds the few aliases which mark a host's
// context. Without it SQLite reads the aliases of every checkout that the hub has ever seen.
const outsideAliasLookup = "USING COVERING INDEX sqlite_autoindex_RepositoryAlias_1 (alias>? AND alias<?)"

func TestPlacingACheckoutDoesNotReadEveryAlias(t *testing.T) {
	for name, send := range map[string]func(*testing.T, *Store){
		"a new session": func(t *testing.T, s *Store) { session(t, s, 2) },
		"a check": func(t *testing.T, s *Store) {
			call(t, s, "check", Request{Host: "host", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: []string{"a.go"}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			tr := &sqlTracer{}
			s, err := openDatabase(t.TempDir()+"/aliases.db", newSyncFakeClock(time.Unix(1800000000, 0)), registerTraceDriver(tr))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			session(t, s, 1)
			tr.reset(true)
			send(t, s)
			records := tr.snapshot()
			tr.reset(false)
			lookups := 0
			for _, record := range records {
				if !strings.HasPrefix(record.SQL, "SELECT DISTINCT r.id,r.root_commit FROM RepositoryAlias a") {
					continue
				}
				lookups++
				plan := strings.Join(consoleExplainLines(t, s.db, record.SQL, record.Args), "; ")
				if !strings.Contains(plan, "SEARCH o "+outsideAliasLookup) {
					t.Errorf("a checkout is placed by reading every alias: %s", plan)
				}
			}
			if lookups == 0 {
				t.Fatal("the request placed no checkout")
			}
		})
	}
}
