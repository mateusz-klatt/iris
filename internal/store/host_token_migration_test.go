package store

import (
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"path/filepath"
	"testing"
)

// removeHostTokenBindingSchema restores the credential schema for fixtures that
// open the current store before reconstructing an older database.
//
//go:embed testdata/remove-host-token-binding.sql
var removeHostTokenBindingSchema string

func TestHostTokenBindingMigrationPreservesLegacyAuthorityAndRetirement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v33.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	schemaThrough32(t, db)
	if _, err := db.Exec("BEGIN;\n" + mailboxRetentionSchema + "COMMIT;"); err != nil {
		t.Fatal(err)
	}
	active := sha256.Sum256([]byte("active-legacy-secret"))
	revoked := sha256.Sum256([]byte("revoked-legacy-secret"))
	if _, err := db.Exec(`INSERT INTO HostToken(name,digest,created_ms,revoked_ms,last_used_ms,requests)
 VALUES('active',?,10,NULL,20,3),('revoked',?,11,21,19,4)`, active[:], revoked[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
INSERT INTO Repository(id,root_commit,name,empty_since_ms) VALUES('rp_old','root','old',25);
INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot,latest_terminal_state,latest_terminal_ms,retired_ms)
 VALUES('ag_old','previous agent','rp_old','host','codex','/w',1,'ended',12,24);
`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if n := rowCount(t, s, `SELECT COUNT(*) FROM HostToken
 WHERE host_id IS NULL AND observation_host_id IS NULL AND legacy_use_ms IS NULL
 AND observed_mismatch_ms IS NULL AND denied_mismatch_ms IS NULL
 AND ((name='active' AND digest=? AND created_ms=10 AND revoked_ms IS NULL AND last_used_ms=20 AND requests=3)
 OR (name='revoked' AND digest=? AND created_ms=11 AND revoked_ms=21 AND last_used_ms=19 AND requests=4))`, active[:], revoked[:]); n != 2 {
		t.Fatalf("migration changed existing credential data: matched %d of 2 rows", n)
	}
	if n := rowCount(t, s, "SELECT COUNT(*) FROM HostTokenPolicy WHERE id=1 AND mode='compatibility' AND owner_legacy_use_ms IS NULL"); n != 1 {
		t.Fatal("migration did not preserve compatibility")
	}
	if n := rowCount(t, s, `SELECT COUNT(*) FROM Agent JOIN Repository ON Agent.repository_id=Repository.id
 WHERE Agent.id='ag_old' AND Agent.latest_terminal_state='ended' AND Agent.latest_terminal_ms=12
 AND Agent.retired_ms=24 AND Repository.id='rp_old' AND Repository.empty_since_ms=25`); n != 1 {
		t.Fatal("migration changed the retirement history")
	}
	if name, err := s.AuthenticateToken(t.Context(), "active-legacy-secret"); err != nil || name != "active" {
		t.Fatalf("active legacy credential failed authentication: %q, %v", name, err)
	}
	if _, err := s.AuthenticateToken(t.Context(), "revoked-legacy-secret"); err == nil {
		t.Fatal("revoked legacy credential regained authority")
	}
}
