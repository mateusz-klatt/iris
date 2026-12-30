//go:build compat

package store

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/compattest"
)

// TestCompatRepositorySearchAcrossV194Rollback exercises the full upgrade,
// rollback to v1.9.4 on the current schema, and return lifecycle:
//   - v1.9.4 seeds a schema-51 database.
//   - The current hub upgrades through migration 053, builds ready per-repository FTS5
//     indexes for all three repositories (including one v1.9.4 will forget),
//     and serves member searches from them.
//   - Real v1.9.4 runs on the upgraded schema with the 053 triggers in place, sending,
//     acknowledging, claiming, sweeping, and forgetting an indexed repository.
//   - On return, the current hub detects the boot_epoch gap, drops all stale
//     and orphaned FTS5 tables/views, refuses member search with unavailable
//     before rebuild (never falling back to MessageSearch), rebuilds, and then
//     returns exact post-rollback results with zero forgotten hits.
func TestCompatRepositorySearchAcrossV194Rollback(t *testing.T) {
	bin := compattest.BuildPackageDriver(t, compattest.RepoRoot(t), compattest.HistoricalRefs["v1.9.4"], "internal/store", "compat_message_scope_driver_test.go")
	dir := t.TempDir()
	file := filepath.Join(dir, "handover.json")
	clock := &fakeClock{wall: time.Unix(1_800_000_000, 0)}
	h := messageScopeCompatHandover{
		Database: filepath.Join(dir, "hub.db"), WallMS: clock.Now().UnixMilli(), CurrentSchema: latestVersion,
	}
	runOlder := func(stage string) {
		t.Helper()
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "-test.run=^TestCompatMessageScopeDriver$", "-test.v")
		cmd.Env = append(compattest.ScrubEnv(os.Environ()), messageScopeCompatHandoverEnv+"="+file)
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestCompatMessageScopeDriver") {
			t.Fatalf("v1.9.4 %s: %v\n%s", stage, err, out)
		}
		raw, err = os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &h); err != nil {
			t.Fatal(err)
		}
	}
	openCurrent := func() *Store {
		t.Helper()
		s, err := Open(h.Database, clock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if s.lock != nil {
				_ = s.Close()
			}
		})
		assertMessageScopeCompatSchema(t, s, latestVersion)
		return s
	}

	// Stage 1: v1.9.4 seeds schema 51.
	runOlder("seed")

	// Stage 2: Current hub upgrades the schema, adds mail (including in the
	// repository v1.9.4 will forget), builds ready catalogs, and verifies member search.
	s := openCurrent()
	sender, originInfo := messageScopeCompatPeer(t, s, "origin", "sender", 1)
	recipient, recipientInfo := messageScopeCompatPeer(t, s, "recipient", "reader", 1)
	forgotten, forgottenInfo := messageScopeCompatPeer(t, s, "forgotten", "pre-forget", 0)
	originRepo := originInfo["repository_id"].(string)
	recipientRepo := recipientInfo["repository_id"].(string)
	forgottenRepo := forgottenInfo["repository_id"].(string)

	member := newSessionAccount(t, s, "compat-search-member", "member")
	grantNamed(t, s, member, recipientRepo, "ro")
	memberPrincipal := issueTestSession(t, s, member, 1)

	ackOnly(t, s, recipient)
	h.CurrentAcknowledged = call(t, s, "messages", sendTo(sender, "pre-rollback-ack", "acknowledged before downgrade", agentName(recipientInfo)))["message_id"].(string)
	ackOnly(t, s, recipient)
	h.CurrentPending = call(t, s, "messages", sendTo(sender, "pre-rollback-pending", "queued before downgrade", agentName(recipientInfo)))["message_id"].(string)
	call(t, s, "messages", sendTo(forgotten, "pre-rollback-forget", "pre-downgrade ephemeral text", agentName(forgottenInfo)))
	call(t, s, "end", forgotten)
	call(t, s, "claim", claimRequest(sender, "pre-rollback-claim", "before-rollback.txt", "exact"))

	// Upgraded database refuses member search until indexes are built.
	assertMemberSearchUnavailable(t, s, memberPrincipal, "migration")
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	originIdx, originReady := testRepositorySearchCatalog(t, s, originRepo)
	recipientIdx, recipientReady := testRepositorySearchCatalog(t, s, recipientRepo)
	forgottenIdx, forgottenReady := testRepositorySearchCatalog(t, s, forgottenRepo)
	if !originReady || !recipientReady || !forgottenReady {
		t.Fatalf("pre-downgrade catalogs ready = (%t,%t,%t), want all true", originReady, recipientReady, forgottenReady)
	}
	assertMemberSearchFinds(t, s, memberPrincipal, "migration", h.Before)
	assertMemberSearchFinds(t, s, memberPrincipal, "downgrade", h.CurrentAcknowledged, h.CurrentPending)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Stage 3: Real v1.9.4 runs on the upgraded schema, sends mail, forgets the indexed
	// "forgotten" repository, and runs sweep.
	runOlder("rollback")

	// Stage 4: Return to current hub. Open detects the boot_epoch gap, drops all
	// stale and orphaned FTS objects, and refuses member search until rebuilt.
	s = openCurrent()
	for _, id := range []int64{originIdx, recipientIdx, forgottenIdx} {
		tbl, view := repositorySearchNames(id)
		if n := rowCount(t, s, `SELECT COUNT(*) FROM sqlite_schema WHERE name IN (?,?)`, tbl, view); n != 0 {
			t.Fatalf("stale FTS object for index %d survived v1.9.4 return", id)
		}
	}
	if n := rowCount(t, s, `SELECT (SELECT COUNT(*) FROM RepositorySearchIndex)+(SELECT COUNT(*) FROM RepositorySearchChange)+(SELECT COUNT(*) FROM RepositorySearchDrop)`); n != 0 {
		t.Fatalf("return reconciliation left %d catalog/queue rows", n)
	}
	if n := rowCount(t, s, `SELECT COUNT(*) FROM MessageScope WHERE search_indexed=1`); n != 0 {
		t.Fatalf("return reconciliation left %d indexed scope rows", n)
	}
	assertMemberSearchUnavailable(t, s, memberPrincipal, "v1.9.4")

	// Rebuild and verify exact post-rollback search results and zero forgotten hits.
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	rebuiltOrigin, ok1 := testRepositorySearchCatalog(t, s, originRepo)
	rebuiltRecipient, ok2 := testRepositorySearchCatalog(t, s, recipientRepo)
	if !ok1 || !ok2 {
		t.Fatalf("post-return rebuilt catalogs ready = (%t,%t), want true,true", ok1, ok2)
	}
	if n := rowCount(t, s, `SELECT COUNT(*) FROM RepositorySearchIndex WHERE repository_id=?`, forgottenRepo); n != 0 {
		t.Fatalf("forgotten repository unexpectedly has %d catalog entries after rebuild", n)
	}
	assertRepositorySearchIntegrity(t, s, rebuiltOrigin)
	assertRepositorySearchIntegrity(t, s, rebuiltRecipient)

	assertMemberSearchFinds(t, s, memberPrincipal, "migration", h.Before)
	assertMemberSearchFinds(t, s, memberPrincipal, "downgrade", h.CurrentAcknowledged, h.CurrentPending)
	assertMemberSearchFinds(t, s, memberPrincipal, "acknowledged on v1.9.4", h.Acknowledged)
	assertMemberSearchFinds(t, s, memberPrincipal, "queued on v1.9.4", h.Pending)
	assertMemberSearchFinds(t, s, memberPrincipal, "disposable")
	assertMemberSearchFinds(t, s, memberPrincipal, "ephemeral")
}
