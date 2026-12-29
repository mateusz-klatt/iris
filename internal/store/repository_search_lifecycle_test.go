package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func lifecycleSession(t *testing.T, s *Store, repoName, path string) (Request, map[string]any) {
	t.Helper()
	info := call(t, s, "sessions", Request{
		Client: "claude", Host: "host", SessionID: repoName,
		Cwd: path, Worktree: path, RootCommit: repoName, Source: "hook",
	})
	return Request{ExecutionID: info["execution_id"].(string), Generation: info["generation"].(int64)}, info
}

func assertMemberSearchUnavailable(t *testing.T, s *Store, principal Principal, query string) {
	t.Helper()
	for _, op := range []string{"ui_message_search", "ui_threads"} {
		_, err := s.CallAuthorized(t.Context(), principal, op, Request{Q: query})
		consoleError(t, err, "unavailable")
	}
}

func assertMemberSearchFinds(t *testing.T, s *Store, principal Principal, query string, wantIDs ...string) {
	t.Helper()
	page := accountRead(t, s, principal, "ui_message_search", Request{Q: query})
	results := page["results"].([]map[string]any)
	if len(results) != len(wantIDs) {
		t.Fatalf("ui_message_search(%q) returned %d hits (%v), want %v", query, len(results), results, wantIDs)
	}
	seen := map[string]bool{}
	for _, r := range results {
		seen[r["message_id"].(string)] = true
	}
	for _, want := range wantIDs {
		if !seen[want] {
			t.Fatalf("ui_message_search(%q) missing %s in %v", query, want, results)
		}
	}
	threads := accountRead(t, s, principal, "ui_threads", Request{Q: query})["threads"].([]map[string]any)
	if len(wantIDs) == 0 && len(threads) != 0 {
		t.Fatalf("ui_threads(%q) = %v, want empty", query, threads)
	}
	if len(wantIDs) > 0 && len(threads) == 0 {
		t.Fatalf("ui_threads(%q) returned no threads, want matches for %v", query, wantIDs)
	}
}

func TestRepositorySearchReconcileCleanRestartKeepsCatalog(t *testing.T) {
	s, clock, file := testStore(t)
	first, firstInfo := session(t, s, 1)
	firstRepo := firstInfo["repository_id"].(string)
	second, secondInfo := lifecycleSession(t, s, "second-repo", "/repo/second")
	secondRepo := secondInfo["repository_id"].(string)

	member := newSessionAccount(t, s, "clean-restart-member", "member")
	grantNamed(t, s, member, firstRepo, "ro")
	memberPrincipal := issueTestSession(t, s, member, 1)

	m1 := call(t, s, "messages", sendTo(first, "clean-ready", "Ready sapphire message", agentName(firstInfo)))["message_id"].(string)
	// Before the background builder runs, member search sees unavailable (Option B: no foreground DDL).
	assertMemberSearchUnavailable(t, s, memberPrincipal, "sapphire")
	firstIdx := buildReadyRepositorySearch(t, s, firstRepo)
	assertMemberSearchFinds(t, s, memberPrincipal, "sapphire", m1)

	// Seed 251 messages in secondRepo so one batch leaves ready=0.
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<251)
 INSERT INTO Message(id,sender_execution_id,repository_id,thread_id,subject,body,created_ms)
 SELECT printf('partial-%03d',i),?,?,printf('partial-%03d',i),'Partial','Emerald batch',? FROM n`,
		second.ExecutionID, secondRepo, clock.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	ready, err := s.buildRepositorySearchBatch(t.Context(), secondRepo)
	if err != nil || ready {
		t.Fatalf("partial build = %t, %v, want false, nil", ready, err)
	}
	secondIdx, _ := testRepositorySearchCatalog(t, s, secondRepo)
	beforeEpoch := count(t, s, "SELECT boot_epoch FROM Meta WHERE id=1")

	// Real Store.Open clean restart: keeps both ready and building catalogs intact.
	s = restart(t, s, file, clock)
	if !s.repositorySearchActive || !s.repositorySearchReads.Load() {
		t.Fatal("clean restart did not activate repository search maintenance and reads")
	}
	if got := count(t, s, "SELECT boot_epoch FROM FeatureEpoch WHERE feature='repository_search'"); got != beforeEpoch+1 {
		t.Fatalf("feature epoch = %d, want %d", got, beforeEpoch+1)
	}
	gotFirst, gotFirstReady := testRepositorySearchCatalog(t, s, firstRepo)
	gotSecond, gotSecondReady := testRepositorySearchCatalog(t, s, secondRepo)
	if gotFirst != firstIdx || !gotFirstReady || gotSecond != secondIdx || gotSecondReady {
		t.Fatalf("clean restart altered catalogs: first=(%d,%t) want (%d,true); second=(%d,%t) want (%d,false)",
			gotFirst, gotFirstReady, firstIdx, gotSecond, gotSecondReady, secondIdx)
	}
	// Ready repository is searchable immediately after clean restart without rebuild.
	assertMemberSearchFinds(t, s, memberPrincipal, "sapphire", m1)
	assertRepositorySearchIntegrity(t, s, firstIdx)

	// Draining finishes the partially built repository without rebuilding the ready one.
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	finalSecond, finalSecondReady := testRepositorySearchCatalog(t, s, secondRepo)
	if finalSecond != secondIdx || !finalSecondReady {
		t.Fatalf("resumed partial build = (%d,%t), want (%d,true)", finalSecond, finalSecondReady, secondIdx)
	}
	assertRepositorySearchIntegrity(t, s, secondIdx)
}

func TestRepositorySearchReconcileResetsOnEpochMismatchAndOrphanedDrops(t *testing.T) {
	s, clock, file := testStore(t)
	first, firstInfo := session(t, s, 1)
	firstRepo := firstInfo["repository_id"].(string)
	second, secondInfo := lifecycleSession(t, s, "older-deleted", "/repo/older-deleted")
	secondRepo := secondInfo["repository_id"].(string)

	member := newSessionAccount(t, s, "mismatch-member", "member")
	grantNamed(t, s, member, firstRepo, "ro")
	memberPrincipal := issueTestSession(t, s, member, 1)

	m1 := call(t, s, "messages", sendTo(first, "kept-repo", "Kept quartz note", agentName(firstInfo)))["message_id"].(string)
	call(t, s, "messages", sendTo(second, "gone-repo", "Deleted obsidian note", agentName(secondInfo)))
	firstIdx := buildReadyRepositorySearch(t, s, firstRepo)
	secondIdx := buildReadyRepositorySearch(t, s, secondRepo)

	// Simulate an intervening older hub: bump Meta.boot_epoch without updating
	// FeatureEpoch('repository_search'), then forget secondRepo while
	// repositorySearchActive is false so the trigger leaves secondIdx in
	// RepositorySearchDrop while its FTS table and view remain on disk.
	s.repositorySearchActive = false
	if _, err := s.db.Exec(`UPDATE Meta SET boot_epoch=boot_epoch+1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	call(t, s, "end", second)
	call(t, s, "forget", Request{RepositoryID: secondRepo})
	if n := count(t, s, `SELECT COUNT(*) FROM RepositorySearchDrop WHERE index_id=?`, secondIdx); n != 1 {
		t.Fatalf("older-hub repository delete queued %d drops, want 1", n)
	}

	// Real Store.Open detects the epoch mismatch, drops stale tables/views,
	// resets search_indexed, and refuses member search until rebuilt.
	s = restart(t, s, file, clock)
	firstTable, firstView := repositorySearchNames(firstIdx)
	secondTable, secondView := repositorySearchNames(secondIdx)
	for _, obj := range []string{firstTable, firstView, secondTable, secondView} {
		if n := count(t, s, `SELECT COUNT(*) FROM sqlite_schema WHERE name=?`, obj); n != 0 {
			t.Fatalf("stale FTS object %s survived epoch-mismatch reconciliation", obj)
		}
	}
	if n := count(t, s, `SELECT (SELECT COUNT(*) FROM RepositorySearchIndex)+(SELECT COUNT(*) FROM RepositorySearchChange)+(SELECT COUNT(*) FROM RepositorySearchDrop)`); n != 0 {
		t.Fatalf("reconciliation left %d catalog/queue rows", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM MessageScope WHERE search_indexed=1`); n != 0 {
		t.Fatalf("reconciliation left %d indexed scope rows", n)
	}
	assertMemberSearchUnavailable(t, s, memberPrincipal, "quartz")

	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	rebuiltIdx, rebuiltReady := testRepositorySearchCatalog(t, s, firstRepo)
	if !rebuiltReady || rebuiltIdx <= secondIdx {
		t.Fatalf("rebuilt catalog = (%d,%t), want new id > %d and ready=true", rebuiltIdx, rebuiltReady, secondIdx)
	}
	assertMemberSearchFinds(t, s, memberPrincipal, "quartz", m1)
	assertRepositorySearchIntegrity(t, s, rebuiltIdx)
}

func TestRepositorySearchReconcileResetsOnMarkedRestoreEvenWithMatchingEpoch(t *testing.T) {
	s, clock, file := testStore(t)
	sender, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	member := newSessionAccount(t, s, "restore-member", "member")
	grantNamed(t, s, member, repo, "ro")
	memberPrincipal := issueTestSession(t, s, member, 1)

	m1 := call(t, s, "messages", sendTo(sender, "restore-note", "Restored amber note", agentName(info)))["message_id"].(string)
	oldIdx := buildReadyRepositorySearch(t, s, repo)
	assertMemberSearchFinds(t, s, memberPrincipal, "amber", m1)

	// Close cleanly so FeatureEpoch == Meta.boot_epoch, then mark as restored
	// (simulating VACUUM INTO backup restore). Open must still drop and rebuild.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	if err := MarkRestore(t.Context(), raw, clock.Now()); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(file, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if !s.Restored() {
		t.Fatal("expected Restored() == true after MarkRestore")
	}

	oldTable, oldView := repositorySearchNames(oldIdx)
	if n := count(t, s, `SELECT COUNT(*) FROM sqlite_schema WHERE name IN (?,?)`, oldTable, oldView); n != 0 {
		t.Fatalf("marked restore kept stale FTS objects (%d)", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM RepositorySearchIndex`); n != 0 {
		t.Fatalf("marked restore kept %d catalog rows", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM MessageScope WHERE search_indexed=1`); n != 0 {
		t.Fatalf("marked restore kept %d indexed scope rows", n)
	}
	assertMemberSearchUnavailable(t, s, memberPrincipal, "amber")

	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	rebuiltIdx, ready := testRepositorySearchCatalog(t, s, repo)
	if !ready || rebuiltIdx == oldIdx {
		t.Fatalf("post-restore rebuild = (%d,%t), want fresh id != %d and ready=true", rebuiltIdx, ready, oldIdx)
	}
	assertMemberSearchFinds(t, s, memberPrincipal, "amber", m1)
	assertRepositorySearchIntegrity(t, s, rebuiltIdx)
}

func TestRepositorySearchMissingFeatureEpochFailsClosedAndHealsOnRestore(t *testing.T) {
	s, clock, file := testStore(t)
	sender, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	member := newSessionAccount(t, s, "missing-epoch-member", "member")
	grantNamed(t, s, member, repo, "ro")
	memberPrincipal := issueTestSession(t, s, member, 1)

	m1 := call(t, s, "messages", sendTo(sender, "missing-epoch-note", "Missing epoch topaz note", agentName(info)))["message_id"].(string)
	oldIdx := buildReadyRepositorySearch(t, s, repo)
	assertMemberSearchFinds(t, s, memberPrincipal, "topaz", m1)

	// Deleting the FeatureEpoch row while the catalog is marked ready must fail closed
	// (NOT EXISTS current epoch), never treating NULL != boot_epoch as ready.
	if _, err := s.db.Exec(`DELETE FROM FeatureEpoch WHERE feature='repository_search'`); err != nil {
		t.Fatal(err)
	}
	assertMemberSearchUnavailable(t, s, memberPrincipal, "topaz")

	// After a restore with the FeatureEpoch row missing, Open must drop the stale
	// catalog, reset search_indexed, re-insert the current FeatureEpoch row, and
	// refuse member searches until the background builder rebuilds.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	if err := MarkRestore(t.Context(), raw, clock.Now()); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(file, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	oldTable, oldView := repositorySearchNames(oldIdx)
	if n := count(t, s, `SELECT COUNT(*) FROM sqlite_schema WHERE name IN (?,?)`, oldTable, oldView); n != 0 {
		t.Fatalf("restore with missing FeatureEpoch kept stale FTS objects (%d)", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM FeatureEpoch WHERE feature='repository_search' AND boot_epoch=(SELECT boot_epoch FROM Meta WHERE id=1)`); n != 1 {
		t.Fatalf("startup did not heal missing FeatureEpoch row (%d)", n)
	}
	assertMemberSearchUnavailable(t, s, memberPrincipal, "topaz")

	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertMemberSearchFinds(t, s, memberPrincipal, "topaz", m1)
}

func TestBuildRepositorySearchDrainsMultiBatchCancelAndVanishedRepo(t *testing.T) {
	s, clock, _ := testStore(t)
	sender, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	second, secondInfo := lifecycleSession(t, s, "vanish-repo", "/repo/vanish")
	secondRepo := secondInfo["repository_id"].(string)

	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<260)
 INSERT INTO Message(id,sender_execution_id,repository_id,thread_id,subject,body,created_ms)
 SELECT printf('batch-%03d',i),?,?,printf('batch-%03d',i),'Batch','Copper wire',? FROM n`,
		sender.ExecutionID, repo, clock.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	call(t, s, "messages", sendTo(second, "bye", "Soon vanished", agentName(secondInfo)))

	// Canceled context exits immediately without building.
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if err := s.BuildRepositorySearch(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled BuildRepositorySearch = %v, want context.Canceled", err)
	}
	// Cancellation while waiting for the writer lock inside buildRepositorySearchBatch propagates cleanly.
	inFlight, cancelInFlight := context.WithCancel(t.Context())
	inFlight = withLockObserver(inFlight, lockObserver{
		beforeLock:  cancelInFlight,
		afterUnlock: func(time.Duration, time.Duration) {},
	})
	if err := s.BuildRepositorySearch(inFlight); !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight canceled BuildRepositorySearch = %v, want context.Canceled", err)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM RepositorySearchIndex`); n != 0 {
		t.Fatalf("canceled build created %d catalogs", n)
	}

	// Simulate a repository vanishing between nextPendingRepositorySearch and buildRepositorySearchBatch.
	call(t, s, "end", second)
	call(t, s, "forget", Request{RepositoryID: secondRepo})
	ready, err := s.buildRepositorySearchBatch(t.Context(), secondRepo)
	if err != nil || !ready {
		t.Fatalf("vanished repo build = %t, %v, want true, nil", ready, err)
	}

	// Build one batch of repo so ready=0, then verify nextPendingRepositorySearch picks it first.
	ready, err = s.buildRepositorySearchBatch(t.Context(), repo)
	if err != nil || ready {
		t.Fatalf("first 250-row batch = %t, %v, want false, nil", ready, err)
	}
	next, err := s.nextPendingRepositorySearch(t.Context())
	if err != nil || next != repo {
		t.Fatalf("nextPendingRepositorySearch = %q, %v, want %q", next, err, repo)
	}

	// Finish draining remaining batches.
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if next, err := s.nextPendingRepositorySearch(t.Context()); err != nil || next != "" {
		t.Fatalf("after drain nextPendingRepositorySearch = %q, %v, want empty", next, err)
	}
	idx, storedReady := testRepositorySearchCatalog(t, s, repo)
	if !storedReady || count(t, s, `SELECT COUNT(*) FROM MessageScope WHERE repository_id=? AND search_indexed=1`, repo) != 260 {
		t.Fatalf("drained catalog ready=%t, indexed=%d", storedReady, count(t, s, `SELECT COUNT(*) FROM MessageScope WHERE repository_id=? AND search_indexed=1`, repo))
	}
	assertRepositorySearchIntegrity(t, s, idx)
}

func TestRunRepositorySearchBuilderWakesOnMailMergeAndStopsCleanly(t *testing.T) {
	s, _, _ := testStore(t)
	dest, destInfo, src, srcInfo := mergeSplit(t, s)
	into, from := destInfo["repository_id"].(string), srcInfo["repository_id"].(string)
	m1 := call(t, s, "messages", sendTo(dest, "initial", "Initial silver note", agentName(destInfo)))["message_id"].(string)

	log := &syncLog{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		s.RunRepositorySearchBuilder(ctx, time.Millisecond, log)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	waitReady := func(repo string, wantMinID int64) int64 {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
			var id int64
			var ready bool
			err := s.readDB.QueryRow(`SELECT id,ready FROM RepositorySearchIndex WHERE repository_id=?`, repo).Scan(&id, &ready)
			if err == nil && ready && id >= wantMinID {
				return id
			}
		}
		t.Fatalf("repository %s did not reach ready index (minID=%d); log=%q", repo, wantMinID, log.String())
		return 0
	}

	destIdx := waitReady(into, 1)
	assertRepositorySearchHits(t, s, destIdx, "silver", m1)

	// While idle on <-changed, a first message in a second repository wakes the builder.
	m2 := call(t, s, "messages", sendTo(src, "second", "Second cobalt note", agentName(srcInfo)))["message_id"].(string)
	srcIdx := waitReady(from, destIdx+1)
	assertRepositorySearchHits(t, s, srcIdx, "cobalt", m2)

	// Merging retires both indexes; the builder wakes and rebuilds destination with both messages.
	call(t, s, "merge", mergeRequest(from, into, false))
	rebuiltIdx := waitReady(into, srcIdx+1)
	assertRepositorySearchHits(t, s, rebuiltIdx, "silver", m1)
	assertRepositorySearchHits(t, s, rebuiltIdx, "cobalt", m2)
	assertRepositorySearchIntegrity(t, s, rebuiltIdx)

	cancel()
	<-done
	if log.String() != "" {
		t.Fatalf("clean builder run logged unexpected output: %q", log.String())
	}

	// Already-canceled context exits immediately and silently.
	stopped := &syncLog{}
	s.RunRepositorySearchBuilder(ctx, time.Hour, stopped)
	if stopped.String() != "" {
		t.Fatalf("stopped builder logged: %q", stopped.String())
	}
}

func TestRunRepositorySearchBuilderLogsFaultBacksOffAndExitsSilentlyOnCancel(t *testing.T) {
	// 1) Persistent read failure logs, backs off, retries, and stops on cancel during backoff.
	s, _, _ := testStore(t)
	_ = s.readDB.Close()
	log := &syncLog{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		s.RunRepositorySearchBuilder(ctx, 2*time.Millisecond, log)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(log.String(), "repository search builder failed") < 2 {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("builder did not log retries: %q", log.String())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done

	// Cancel specifically while sleeping inside the retry timer backoff.
	ctxBackoff, cancelBackoff := context.WithCancel(t.Context())
	doneBackoff := make(chan struct{})
	logBackoff := &syncLog{}
	go func() {
		s.RunRepositorySearchBuilder(ctxBackoff, time.Hour, logBackoff)
		close(doneBackoff)
	}()
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(logBackoff.String(), "repository search builder failed") {
		if time.Now().After(deadline) {
			cancelBackoff()
			<-doneBackoff
			t.Fatalf("builder did not enter backoff: %q", logBackoff.String())
		}
		time.Sleep(time.Millisecond)
	}
	cancelBackoff()
	<-doneBackoff

	// 2) Cancellation while a batch enters buildRepositorySearchBatch exits silently without logging.
	s2, _, _ := testStore(t)
	sender, info := session(t, s2, 1)
	call(t, s2, "messages", sendTo(sender, "blocked", "Blocked by cancellation", agentName(info)))
	ctxBlocked, cancelBlocked := context.WithCancel(t.Context())
	ctxBlocked = withLockObserver(ctxBlocked, lockObserver{
		beforeLock:  cancelBlocked,
		afterUnlock: func(time.Duration, time.Duration) {},
	})
	logBlocked := &syncLog{}
	s2.RunRepositorySearchBuilder(ctxBlocked, time.Hour, logBlocked)
	if logBlocked.String() != "" {
		t.Fatalf("canceled in-flight builder logged: %q", logBlocked.String())
	}
}

func TestRepositorySearchLifecycleStorageFailuresRollBack(t *testing.T) {
	// Exercise every SQL error branch in reconcileRepositorySearch,
	// resetRepositorySearchCatalog, saveRepositorySearchEpoch,
	// nextPendingRepositorySearch, and BuildRepositorySearch.
	s, _, file := testStore(t)
	sender, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	call(t, s, "messages", sendTo(sender, "fault-note", "Fault emerald note", agentName(info)))
	buildReadyRepositorySearch(t, s, repo)

	runStartupTx := func() error {
		return s.transact(t.Context(), "test_write", func(tx *transaction) error {
			if err := tx.reconcileRepositorySearch(true); err != nil {
				return err
			}
			if _, err := tx.execQuiet("UPDATE Meta SET boot_epoch=boot_epoch+1 WHERE id=1"); err != nil {
				return err
			}
			return tx.saveRepositorySearchEpoch()
		})
	}

	before := databaseState(t, s)
	fault := installFaultDriver(t, s, file)
	fault.discover = true
	if err := runStartupTx(); !errors.Is(err, errStorageFault) {
		t.Fatalf("discover startup fault: %v", err)
	}
	trace := append([]string(nil), fault.trace...)
	fault.discover = false
	if databaseState(t, s) != before {
		t.Fatal("failed startup reconciliation modified database state")
	}
	for i, stmt := range trace {
		fault.at, fault.count, fault.trace = i+1, 0, nil
		err := runStartupTx()
		fault.at = 0
		if !errors.Is(err, errStorageFault) {
			t.Fatalf("startup fault %d (%s): %v, want errStorageFault", i+1, stmt, err)
		}
		if databaseState(t, s) != before {
			t.Fatalf("startup fault %d (%s) left partial state", i+1, stmt)
		}
	}
	if err := runStartupTx(); err != nil {
		t.Fatalf("retry startup reconciliation: %v", err)
	}

	// Fault every SQL statement executed by BuildRepositorySearch (both read probes
	// and writer build statements) and verify recovery succeeds once faults clear.
	fault.trace, fault.count, fault.at, fault.discover = nil, 0, 0, true
	if err := s.BuildRepositorySearch(t.Context()); !errors.Is(err, errStorageFault) {
		t.Fatalf("discover BuildRepositorySearch fault: %v", err)
	}
	buildTrace := append([]string(nil), fault.trace...)
	fault.discover = false
	for i, stmt := range buildTrace {
		fault.at, fault.count, fault.trace = i+1, 0, nil
		err := s.BuildRepositorySearch(t.Context())
		fault.at = 0
		if !errors.Is(err, errStorageFault) {
			t.Fatalf("BuildRepositorySearch fault %d (%s): %v, want errStorageFault", i+1, stmt, err)
		}
	}
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatalf("BuildRepositorySearch recovery failed: %v", err)
	}
	// Also verify both read probes in nextPendingRepositorySearch propagate errors.
	for _, at := range []int{1, 2} {
		fault.at, fault.count, fault.trace = at, 0, nil
		if _, err := s.nextPendingRepositorySearch(t.Context()); !errors.Is(err, errStorageFault) {
			t.Fatalf("nextPendingRepositorySearch fault %d: %v, want errStorageFault", at, err)
		}
		fault.at = 0
	}
}

func TestBuildRepositorySearchHealsReadyCatalogWithPendingRow(t *testing.T) {
	s, _, file := testStore(t)
	sender, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	member := newSessionAccount(t, s, "heal-member", "member")
	grantNamed(t, s, member, repo, "ro")
	memberPrincipal := issueTestSession(t, s, member, 1)

	m1 := call(t, s, "messages", sendTo(sender, "heal-1", "Heal garnet first", agentName(info)))["message_id"].(string)
	m2 := call(t, s, "messages", sendTo(sender, "heal-2", "Heal garnet second", agentName(info)))["message_id"].(string)
	oldIdx := buildReadyRepositorySearch(t, s, repo)
	assertMemberSearchFinds(t, s, memberPrincipal, "garnet", m1, m2)

	// Force BOTH inconsistent states on a ready catalog:
	// 1) m1 still has its posting in oldIdx's FTS5 table, with search_indexed flipped back to 0;
	// 2) m3 exists in MessageScope with search_indexed=0 and was never posted to oldIdx.
	if _, err := s.db.Exec(`UPDATE MessageScope SET search_indexed=0 WHERE repository_id=? AND message_id=?`, repo, m1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE FeatureEpoch SET boot_epoch=-1 WHERE feature='repository_search'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO Message(id,sender_execution_id,repository_id,thread_id,subject,body,created_ms) VALUES('ms_heal_missing',?,?,?,'Heal missing','Heal garnet third',?)`,
		sender.ExecutionID, repo, "ms_heal_missing", s.clock.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE FeatureEpoch SET boot_epoch=(SELECT boot_epoch FROM Meta WHERE id=1) WHERE feature='repository_search'`); err != nil {
		t.Fatal(err)
	}

	// Fault every SQL boundary on the ready-with-pending healing path so any
	// failure rolls back atomically without leaving partial catalog state.
	before := databaseState(t, s)
	fault := installFaultDriver(t, s, file)
	everyStorageFault(t, fault, func() error {
		_, err := s.buildRepositorySearchBatch(t.Context(), repo)
		return err
	}, func() {
		if databaseState(t, s) != before {
			t.Fatal("failed ready-catalog heal left partial state")
		}
	})

	// RunRepositorySearchBuilder must heal the inconsistent catalog without
	// spinning, retire the old FTS objects, and execute only the retirement and
	// reconstruction writer transactions.
	ctx, cancel := context.WithCancel(t.Context())
	var writes atomic.Int64
	builderCtx := WithLockObserver(ctx, func(time.Duration, time.Duration) {
		writes.Add(1)
	})
	var logBuf strings.Builder
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunRepositorySearchBuilder(builderCtx, 5*time.Millisecond, &logBuf)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		pending, err := s.nextPendingRepositorySearch(t.Context())
		if err != nil {
			cancel()
			<-done
			t.Fatal(err)
		}
		if pending == "" {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("builder spun on ready catalog with pending row: pending=%q log=%q", pending, logBuf.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := writes.Load(); got != 2 {
		t.Fatalf("builder writer transactions = %d, want 2 (retire + rebuild)", got)
	}
	if logBuf.Len() != 0 {
		t.Fatalf("unexpected builder fault log while healing ready catalog: %q", logBuf.String())
	}

	oldTable, oldView := repositorySearchNames(oldIdx)
	if n := count(t, s, `SELECT COUNT(*) FROM sqlite_schema WHERE name IN (?,?)`, oldTable, oldView); n != 0 {
		t.Fatalf("retired catalog %d kept %d FTS objects on disk", oldIdx, n)
	}
	newIdx, ready := testRepositorySearchCatalog(t, s, repo)
	if !ready || newIdx == oldIdx {
		t.Fatalf("healed catalog = (%d,%t), want new id != %d and ready=true", newIdx, ready, oldIdx)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM MessageScope WHERE repository_id=? AND search_indexed=0`, repo); n != 0 {
		t.Fatalf("healed catalog still has %d unindexed rows", n)
	}
	assertRepositorySearchIntegrity(t, s, newIdx)
	assertMemberSearchFinds(t, s, memberPrincipal, "garnet", m1, m2, "ms_heal_missing")
}
