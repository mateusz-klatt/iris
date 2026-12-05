package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

func TestHostTokenIssuanceAndRotation(t *testing.T) {
	s, clock, _ := testStore(t)
	ctx := t.Context()
	const primary, spare, host = "laptop", "laptop-spare", "Desk-01"
	old, err := s.AddHostToken(ctx, primary, host)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := s.AddHostToken(ctx, spare, host)
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := base64.RawURLEncoding.DecodeString(old); err != nil || len(raw) != 32 {
		t.Fatal("unexpected token format", err)
	}
	if name, err := s.AuthenticateToken(ctx, old); err != nil || name != primary {
		t.Fatalf("initial authentication: %q, %v", name, err)
	}
	const newHost = "Replacement-01"
	secret, err := s.AddHostToken(ctx, primary, newHost)
	machineTestError(t, err, "conflict", "")
	if secret != "" {
		t.Fatal("active label replacement returned a secret")
	}
	if n := rowCount(t, s, "SELECT COUNT(*) FROM HostToken WHERE host_id=? AND revoked_ms IS NULL", host); n != 2 {
		t.Fatalf("want two active labels for the exact host, got %d", n)
	}

	now := clock.Now().UnixMilli()
	if _, err := s.db.Exec(`UPDATE HostToken SET observation_host_id=?,legacy_use_ms=?,observed_mismatch_ms=?,denied_mismatch_ms=? WHERE name=?`, host, now, now, now, primary); err != nil {
		t.Fatal(err)
	}
	oldDigest, err := s.RevokeToken(ctx, primary)
	if err != nil {
		t.Fatal(err)
	}
	if name, err := s.AuthenticateToken(ctx, sibling); err != nil || name != spare {
		t.Fatalf("revocation affected the sibling label: %q, %v", name, err)
	}
	clock.advance(time.Second)
	fresh, err := s.AddHostToken(ctx, primary, newHost)
	if err != nil || fresh == old {
		t.Fatal("replacement did not issue an independent secret", err)
	}
	var digest []byte
	err = s.db.QueryRow(`SELECT digest FROM HostToken WHERE name=? AND host_id=? AND created_ms=?
AND revoked_ms IS NULL AND last_used_ms IS NULL AND requests=0 AND observation_host_id IS NULL
AND legacy_use_ms IS NULL AND observed_mismatch_ms IS NULL AND denied_mismatch_ms IS NULL`, primary, newHost, clock.Now().UnixMilli()).Scan(&digest)
	if err != nil {
		t.Fatal("replacement retained metadata or missed the new binding", err)
	}
	wantDigest := sha256.Sum256([]byte(fresh))
	if !bytes.Equal(digest, wantDigest[:]) {
		t.Fatal("replacement did not store the digest of the issued secret")
	}
	if s.TokenActive(ctx, oldDigest) {
		t.Fatal("old digest became active after replacement")
	}
	_, err = s.AuthenticateToken(ctx, old)
	machineTestError(t, err, "unauthorized", "")
	if name, err := s.AuthenticateToken(ctx, fresh); err != nil || name != primary {
		t.Fatalf("replacement authentication: %q, %v", name, err)
	}
}

func TestHostTokenIssuanceValidatesInputs(t *testing.T) {
	s, _, _ := testStore(t)
	for _, tc := range []struct{ name, host string }{
		{"laptop", ""},
		{"laptop", "Operator"},
		{"laptop", "desk room"},
		{"invalid label", "Desk-01"},
	} {
		secret, err := s.AddHostToken(t.Context(), tc.name, tc.host)
		machineTestError(t, err, "bad_request", "")
		if secret != "" {
			t.Fatalf("invalid name %q or host %q returned a secret", tc.name, tc.host)
		}
	}
	if n := rowCount(t, s, "SELECT COUNT(*) FROM HostToken"); n != 0 {
		t.Fatalf("invalid issuance created %d credentials", n)
	}
}

func TestLegacyTokenIssuanceRequiresCompatibility(t *testing.T) {
	s, clock, path := testStore(t)
	ctx := t.Context()
	const name, host = "laptop", "Desk-01"
	if _, err := s.AddHostToken(ctx, name, host); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeToken(ctx, name); err != nil {
		t.Fatal(err)
	}
	legacy, err := s.AddToken(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if n := rowCount(t, s, "SELECT COUNT(*) FROM HostToken WHERE host_id IS NULL AND revoked_ms IS NULL"); n != 1 {
		t.Fatalf("legacy replacement kept the previous binding, unbound credentials: %d", n)
	}
	if _, err := s.RevokeToken(ctx, name); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	enforced, err := openDatabaseWithHostTokens(path, clock, "sqlite", path+hostTokenMarkerSuffix, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = enforced.Close() })
	for _, label := range []string{"new-label", name, ""} {
		secret, err := enforced.AddToken(ctx, label)
		var domain *Error
		if secret != "" || !errors.As(err, &domain) || domain.Code != "bad_request" || domain.Message != "A host ID is required. Use iris token add --host-id ID NAME." {
			t.Fatalf("legacy issuance for %q did not require host enrollment: %v", label, err)
		}
	}
	if n := rowCount(t, enforced, "SELECT COUNT(*) FROM HostToken WHERE revoked_ms IS NULL"); n != 0 {
		t.Fatalf("legacy issuance left %d active credentials", n)
	}
	secret, err := enforced.AddHostToken(ctx, name, host)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := enforced.AuthenticateToken(ctx, secret); err != nil || got != name {
		t.Fatalf("bound issuance under enforcement: %q, %v", got, err)
	}
	_, err = enforced.AuthenticateToken(ctx, legacy)
	machineTestError(t, err, "unauthorized", "")
}

func TestHostTokenIssuanceReturnsSecretOnlyAfterCommit(t *testing.T) {
	s, _, _ := testStore(t)
	if _, err := s.db.Exec(`
CREATE TABLE IssueParent(id INTEGER PRIMARY KEY);
CREATE TABLE IssueChild(parent INTEGER REFERENCES IssueParent(id) DEFERRABLE INITIALLY DEFERRED);
CREATE TRIGGER issue_adds_invalid_reference AFTER INSERT ON HostToken BEGIN
 INSERT INTO IssueChild VALUES(1);
END`); err != nil {
		t.Fatal(err)
	}
	secret, err := s.AddHostToken(t.Context(), "laptop", "Desk-01")
	if err == nil || secret != "" {
		t.Fatal("failed commit returned a credential")
	}
	if n := rowCount(t, s, "SELECT COUNT(*) FROM HostToken"); n != 0 {
		t.Fatalf("failed commit left %d credentials", n)
	}
}
