package store

import (
	"errors"
	"testing"
)

type repositorySearchFaultScenario struct {
	run       func() error
	unchanged func()
	recovered func()
	publishes bool
}

func TestRepositorySearchStorageFailuresRollBackAndRetry(t *testing.T) {
	for _, operation := range []struct {
		name  string
		setup func(*testing.T, *Store) repositorySearchFaultScenario
	}{
		{"initial build", repositorySearchBuildFault},
		{"indexed edit", repositorySearchEditFault},
		{"merge drops indexes", repositorySearchMergeFault},
	} {
		t.Run(operation.name, func(t *testing.T) {
			s, _, file := testStore(t)
			plan := operation.setup(t, s)
			before := databaseState(t, s)
			watch := s.Changes()
			assertNoPending := func() {
				t.Helper()
				if n := count(t, s, `SELECT (SELECT COUNT(*) FROM RepositorySearchChange)+(SELECT COUNT(*) FROM RepositorySearchDrop)`); n != 0 {
					t.Fatalf("transaction left %d pending index changes", n)
				}
			}
			assertRolledBack := func() {
				t.Helper()
				if databaseState(t, s) != before {
					t.Fatal("storage failure exposed partial mail or coordination state")
				}
				assertNoPending()
				select {
				case <-watch:
					t.Fatal("storage failure notified a watcher")
				default:
				}
				plan.unchanged()
			}
			fault := installFaultDriver(t, s, file)
			fault.discover = true
			if err := plan.run(); !errors.Is(err, errStorageFault) {
				t.Fatalf("discover with failed commit: %v", err)
			}
			trace := append([]string(nil), fault.trace...)
			fault.discover = false
			assertRolledBack()
			for i, statement := range trace {
				fault.at, fault.count, fault.trace = i+1, 0, nil
				err := plan.run()
				fault.at = 0
				if !errors.Is(err, errStorageFault) {
					t.Fatalf("fault %d (%s): %v, want the injected storage failure", i+1, statement, err)
				}
				assertRolledBack()
			}
			if err := plan.run(); err != nil {
				t.Fatalf("retry after storage recovered: %v", err)
			}
			assertNoPending()
			plan.recovered()
			var published bool
			select {
			case <-watch:
				published = true
			default:
			}
			if published != plan.publishes {
				t.Fatalf("retry notified a watcher = %t, want %t", published, plan.publishes)
			}
		})
	}
}

func repositorySearchBuildFault(t *testing.T, s *Store) repositorySearchFaultScenario {
	t.Helper()
	sender, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	message := call(t, s, "messages", sendTo(sender, "flowers", "Plant daffodils", agentName(info)))["message_id"].(string)
	epoch := count(t, s, "SELECT boot_epoch FROM FeatureEpoch WHERE feature='repository_search'")
	return repositorySearchFaultScenario{
		run: func() error {
			ready, err := s.buildRepositorySearchBatch(t.Context(), repo)
			if ready != (err == nil) {
				t.Errorf("one-batch build returned ready=%t, err=%v", ready, err)
			}
			return err
		},
		unchanged: func() {
			if s.repositorySearchActive || count(t, s, "SELECT boot_epoch FROM FeatureEpoch WHERE feature='repository_search'") != epoch ||
				count(t, s, "SELECT COUNT(*) FROM RepositorySearchIndex") != 0 ||
				count(t, s, "SELECT COUNT(*) FROM MessageScope WHERE search_indexed=1") != 0 ||
				count(t, s, "SELECT COUNT(*) FROM sqlite_schema WHERE name GLOB 'repository_search_*' AND type IN ('table','view')") != 0 {
				t.Fatal("failed build published its catalog, scope marks or schema objects")
			}
		},
		recovered: func() {
			index, ready := testRepositorySearchCatalog(t, s, repo)
			if !ready {
				t.Fatal("retried build left the catalog unready")
			}
			assertRepositorySearchHits(t, s, index, "daffodils", message)
			assertRepositorySearchIntegrity(t, s, index)
		},
	}
}

func repositorySearchEditFault(t *testing.T, s *Store) repositorySearchFaultScenario {
	t.Helper()
	sender, info := session(t, s, 1)
	message := call(t, s, "messages", sendTo(sender, "lunch", "Bring apples", agentName(info)))["message_id"].(string)
	index := buildReadyRepositorySearch(t, s, info["repository_id"].(string))
	return repositorySearchFaultScenario{
		run: func() error {
			return s.transact(t.Context(), func(tx *transaction) error {
				if _, err := tx.exec("UPDATE Message SET body='Bring pears' WHERE id=?", message); err != nil {
					return err
				}
				return tx.event("", "", "changed", "")
			})
		},
		unchanged: func() {
			assertRepositorySearchHits(t, s, index, "apples", message)
			assertRepositorySearchHits(t, s, index, "pears")
			assertRepositorySearchIntegrity(t, s, index)
		},
		recovered: func() {
			assertRepositorySearchHits(t, s, index, "apples")
			assertRepositorySearchHits(t, s, index, "pears", message)
			assertRepositorySearchIntegrity(t, s, index)
		},
		publishes: true,
	}
}

func repositorySearchMergeFault(t *testing.T, s *Store) repositorySearchFaultScenario {
	t.Helper()
	destination, intoInfo, source, fromInfo := mergeSplit(t, s)
	into, from := intoInfo["repository_id"].(string), fromInfo["repository_id"].(string)
	first := call(t, s, "messages", sendTo(destination, "dest-party", "Picnic planning", agentName(intoInfo)))["message_id"].(string)
	second := call(t, s, "messages", sendTo(source, "source-party", "Picnic supplies", agentName(fromInfo)))["message_id"].(string)
	destinationIndex := buildReadyRepositorySearch(t, s, into)
	sourceIndex := buildReadyRepositorySearch(t, s, from)
	return repositorySearchFaultScenario{
		run: func() error {
			_, err := s.Call(t.Context(), "merge", mergeRequest(from, into, false))
			return err
		},
		unchanged: func() {
			assertRepositorySearchHits(t, s, destinationIndex, "picnic", first)
			assertRepositorySearchHits(t, s, sourceIndex, "picnic", second)
			assertRepositorySearchIntegrity(t, s, destinationIndex)
			assertRepositorySearchIntegrity(t, s, sourceIndex)
		},
		recovered: func() {
			if n := count(t, s, "SELECT COUNT(*) FROM RepositorySearchIndex WHERE repository_id IN (?,?)", from, into); n != 0 {
				t.Fatalf("retried merge retained %d old catalog entries", n)
			}
			merged := buildReadyRepositorySearch(t, s, into)
			assertRepositorySearchHits(t, s, merged, "picnic", first, second)
			assertRepositorySearchIntegrity(t, s, merged)
		},
		publishes: true,
	}
}

func TestRepositorySearchUnavailableAfterReopeningOldCatalog(t *testing.T) {
	s, clock, file := testStore(t)
	sender, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	call(t, s, "messages", sendTo(sender, "trip", "Museum visit", agentName(info)))
	index := buildReadyRepositorySearch(t, s, repo)
	epoch := count(t, s, "SELECT boot_epoch FROM Meta WHERE id=1")
	s = restart(t, s, file, clock)
	if now := count(t, s, "SELECT boot_epoch FROM Meta WHERE id=1"); now <= epoch {
		t.Fatalf("boot epoch after reopening = %d, want greater than %d", now, epoch)
	}
	ready, err := s.buildRepositorySearchBatch(t.Context(), repo)
	var unavailable *Error
	if ready || !errors.As(err, &unavailable) || unavailable.Code != "unavailable" {
		t.Fatalf("build before catalog reconciliation = %t, %v, want unavailable", ready, err)
	}
	after, storedReady := testRepositorySearchCatalog(t, s, repo)
	if after != index || !storedReady || s.repositorySearchActive ||
		count(t, s, "SELECT boot_epoch FROM FeatureEpoch WHERE feature='repository_search'") != epoch {
		t.Fatal("reopen of an unreconciled catalog changed the saved index or claimed its feature epoch")
	}
}
