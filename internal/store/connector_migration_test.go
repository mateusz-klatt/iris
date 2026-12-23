package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/consoleauth"
)

func TestConnectorMigrationReplacesLegacyClientsAndGrants(t *testing.T) {
	file := filepath.Join(t.TempDir(), "schema038.db")
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	schemaThrough32(t, db)
	for _, query := range []string{
		"PRAGMA foreign_keys=ON", mailboxRetentionSchema, hostTokenBindingSchema, correspondenceLabelSchema, agentPresenceSchema, visibleMailSchema, connectorSchema,
		`INSERT INTO ConsoleAccount(id,username,login_key,password_hash,role,disabled,created_ms)
 VALUES('ca_person','person','person','unused','member',0,1)`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	hash, err := consoleauth.CreatePassword("synthetic legacy client secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO ConnectorClient VALUES('cc_old','Old',?,'client_secret_basic','[]',1)", hash); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO ConnectorGrant VALUES('cg_old','cc_old','ca_person','iris.read offline_access','https://iris.example/mcp',1,zeroblob(32),'iris.read',9000000000000);
INSERT INTO ConnectorCode VALUES(zeroblob(32),'cg_old','https://assistant.example/cb','challenge',1,9000000000000,NULL);
INSERT INTO ConnectorRefresh VALUES(zeroblob(32),'cg_old',1,9000000000000,NULL);
INSERT INTO ConnectorRequest VALUES(zeroblob(32),'cc_old','https://assistant.example/cb','challenge','','iris.read','https://iris.example/mcp',1,9000000000000);
CREATE TRIGGER keep_legacy_grant BEFORE DELETE ON ConnectorGrant BEGIN SELECT RAISE(ABORT,'keep legacy grant'); END;`)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := CountCopiedConnectorGrants(t.Context(), db, time.Now()); err != nil || count != 0 {
		t.Fatalf("restore-check counted %d grants that startup will revoke: %v", count, err)
	}
	if s, err := Open(file, nil); err == nil {
		_ = s.Close()
		t.Fatal("a blocked migration succeeded")
	} else if !strings.Contains(err.Error(), "keep legacy grant") {
		t.Fatalf("the migration failed before reaching the legacy grant: %v", err)
	}
	var version, records int
	err = db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),
 (SELECT COUNT(*) FROM ConnectorClient)+(SELECT COUNT(*) FROM ConnectorGrant)+(SELECT COUNT(*) FROM ConnectorCode)
 +(SELECT COUNT(*) FROM ConnectorRefresh)+(SELECT COUNT(*) FROM ConnectorRequest)`).Scan(&version, &records)
	if err != nil || version != 38 || records != 5 {
		t.Fatalf("failed upgrade left version %d and %d connector records: %v", version, records, err)
	}
	if _, err = db.Exec("DROP TRIGGER keep_legacy_grant"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	err = s.db.QueryRow("PRAGMA user_version").Scan(&version)
	if err != nil || version != latestVersion {
		t.Fatalf("opened schema version %d: %v", version, err)
	}
	for _, table := range []string{"ConnectorClient", "ConnectorGrant", "ConnectorCode", "ConnectorRefresh", "ConnectorRequestUsed"} {
		if connectorRows(t, s, table) != 0 {
			t.Errorf("%s kept legacy connector records", table)
		}
	}
	if connectorRows(t, s, "ConsoleAccount") != 1 || connectorRows(t, s, "ConnectorKey") != 1 {
		t.Fatal("the upgrade must preserve the account and initialize the signing key")
	}
	err = s.db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE name='ConnectorRequest'").Scan(&records)
	if err != nil || records != 0 {
		t.Fatalf("legacy request table count %d: %v", records, err)
	}
	if _, _, err = s.AddConnectorClient(t.Context(), "Re-registered", []string{"https://assistant.example/cb"}, ""); err != nil {
		t.Fatalf("register a client after the upgrade: %v", err)
	}
}

func TestConnectorSweepUsesIndexesWithLargeRefreshHistory(t *testing.T) {
	f := newConnectorFixture(t)
	f.tokens(t, "iris.read offline_access", 1)
	f.clock.advance(ConnectorAccessLifetime)
	now := f.clock.Now().UnixMilli()
	// One grant has an unspent refresh token. The other has only spent tokens,
	// including rows that have yet to expire.
	if _, err := f.s.db.Exec(`INSERT INTO ConnectorGrant(id,client_id,account_id,scopes,resource,created_ms)
 VALUES('cg_spent',?,?,'iris.read offline_access',?,1)`, f.client.ID, f.account.ID, connectorTestResource); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.db.Exec(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<6000)
INSERT INTO ConnectorRefresh(digest,grant_id,created_ms,expires_ms,spent_ms)
 SELECT CAST(printf('%032d',n) AS BLOB),
 CASE WHEN n<=3000 THEN (SELECT id FROM ConnectorGrant WHERE id<>'cg_spent') ELSE 'cg_spent' END,
 1,CASE WHEN n%2=0 THEN ? ELSE ?+1 END,2 FROM seq`,
		now, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, probe := range []struct {
		sql, index string
		args       []any
	}{
		{"SELECT g.id FROM ConnectorGrant g WHERE " + liveConnectorGrant, "connector_refresh_unspent_grant", []any{now}},
		{"SELECT MAX(spent_ms) FROM ConnectorRefresh WHERE grant_id=? AND spent_ms IS NOT NULL", "connector_refresh_grant_spent", []any{"cg_spent"}},
		{connectorGrantsTied, "connector_grant_expiry", []any{0, 0, connectorSweepBatch}},
		{connectorGrantsLater, "connector_grant_expiry", []any{0, now, connectorSweepBatch}},
		{expiredConnectorBatch("ConnectorRefresh"), "connector_refresh_expiry", []any{now, connectorSweepBatch}},
		{expiredConnectorBatch("ConnectorCode"), "connector_code_expiry", []any{now, connectorSweepBatch}},
		{expiredConnectorBatch("ConnectorRequestUsed"), "connector_request_used_expiry", []any{now, connectorSweepBatch}},
		{expiredConnectorBatch("ConnectorAccessHistory"), "connector_access_history_expiry", []any{now, connectorSweepBatch}},
		{expiredConnectorBatch("HostEnrollment"), "host_enrollment_expiry", []any{now, connectorSweepBatch}},
		{"SELECT COUNT(*) FROM ConnectorClient WHERE owner_account_id=?", "connector_client_owner", []any{f.account.ID}},
	} {
		rows, err := f.s.db.Query("EXPLAIN QUERY PLAN "+probe.sql, probe.args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, reserved int
			var detail string
			if err := rows.Scan(&id, &parent, &reserved, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(plan, "\n"), probe.index+" (") {
			t.Errorf("expected plan to search %s: %v", probe.index, plan)
		}
	}
	clients, err := f.s.ListConnectorClients(t.Context())
	if err != nil || len(clients) != 1 || clients[0].Grants != 1 {
		t.Fatalf("sweep kept the wrong grants: %+v, %v", clients, err)
	}
	if _, err := f.s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	var count, expired int
	err = f.s.db.QueryRow("SELECT COUNT(*),SUM(expires_ms<=?) FROM ConnectorRefresh", now).Scan(&count, &expired)
	if err != nil || count != 6001-3000 || expired != 0 {
		t.Fatalf("sweep kept %d rows including %d expired: %v", count, expired, err)
	}
}

// Each time that a retained row proves has passed counts towards the floor the upgrade starts
// from, so a clock set back during the upgrade revives nothing that had expired by then.
func TestConnectorExpiryFloorUpgradeStartsFromRetainedCredentials(t *testing.T) {
	const access, request = int64(ConnectorAccessLifetime / time.Millisecond), int64(ConnectorRequestLifetime / time.Millisecond)
	for name, tc := range map[string]struct {
		sql      string
		lifetime int64
	}{
		"grant approved":      {"UPDATE ConnectorGrant SET created_ms=?", 0},
		"access issued":       {"UPDATE ConnectorGrant SET access_expires_ms=?", access},
		"access replaced":     {"INSERT INTO ConnectorAccessHistory(digest,grant_id,expires_ms) SELECT randomblob(32),id,? FROM ConnectorGrant", access},
		"code issued":         {"UPDATE ConnectorCode SET created_ms=?1,expires_ms=?1+1", 0},
		"code redeemed":       {"UPDATE ConnectorCode SET used_ms=?", 0},
		"refresh issued":      {"UPDATE ConnectorRefresh SET created_ms=?", 0},
		"refresh spent":       {"UPDATE ConnectorRefresh SET spent_ms=?", 0},
		"request decided":     {"UPDATE ConnectorRequestUsed SET expires_ms=?", request},
		"nothing more recent": {"", 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newConnectorFixture(t)
			f.tokens(t, "iris.read offline_access", 1)
			want := f.clock.Now().UnixMilli()
			if tc.sql != "" {
				want += time.Hour.Milliseconds()
				if _, err := f.s.db.Exec(tc.sql, want+tc.lifetime); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.s.db.Exec(removeConnectorOwnerSchema + removeConnectorSenderSchema + `DROP TABLE ConnectorRequestExpiry;
DROP INDEX connector_refresh_grant_spent;
DROP INDEX connector_grant_expiry;
PRAGMA user_version=39;` + removePersonDeliverySchema); err != nil {
				t.Fatal(err)
			}
			// restore-check reads the copy before the upgrade, and counts as the hub will after it,
			// though its clock is behind the proven time.
			before, err := CountCopiedConnectorGrants(t.Context(), f.s.readDB, f.clock.Now().Add(-time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			at39, err := CountCopiedConnectorGrants(t.Context(), f.s.readDB, time.UnixMilli(want))
			if err != nil || before != at39 {
				t.Fatalf("schema 39 counts %d live grants on a clock set back and %d at the proven time: %v", before, at39, err)
			}
			f.rollBack(t, time.Minute)
			if after, err := CountCopiedConnectorGrants(t.Context(), f.s.readDB, f.clock.Now()); err != nil || after != before {
				t.Fatalf("restore-check counted %d live grants, and the upgraded hub has %d: %v", before, after, err)
			}
			var floor int64
			if err := f.s.db.QueryRow("SELECT floor_ms FROM ConnectorRequestExpiry").Scan(&floor); err != nil || floor != want {
				t.Fatalf("the upgrade set the floor to %d, want %d: %v", floor, want, err)
			}
			if now := f.s.connectorNow(); now < want {
				t.Fatalf("the connector clock resumed at %d, before %d", now, want)
			}
		})
	}
}

func TestConnectorExpiryFloorUpgradePreservesGrants(t *testing.T) {
	f := newConnectorFixture(t)
	issued := f.tokens(t, "iris.read offline_access", 1)
	pending := f.request(t, ConnectorScopeRead, 2)
	if _, err := f.s.db.Exec(removeConnectorOwnerSchema + removeConnectorSenderSchema + `DROP TABLE ConnectorRequestExpiry;
DROP INDEX connector_refresh_grant_spent;
DROP INDEX connector_grant_expiry;
PRAGMA user_version=39;` + removePersonDeliverySchema); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := Open(f.file, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	_, err = upgraded.ConnectorConsentRequest(t.Context(), connectorTestResource, f.person, pending)
	consoleError(t, err, "not_found")
	if _, err := upgraded.AuthenticateConnectorToken(t.Context(), issued.AccessToken, connectorTestResource); err != nil {
		t.Fatal("the upgrade revoked an already issued grant", err)
	}
	if _, err := upgraded.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(issued.RefreshToken)); err != nil {
		t.Fatal("the upgrade discarded the registered client or its refresh token", err)
	}
}
