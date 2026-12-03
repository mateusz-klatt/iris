package store

import (
	"crypto/sha256"
	"reflect"
	"testing"
	"time"
)

func TestTokenScopeReadsOnlyTheCurrentCredential(t *testing.T) {
	s, clock, _ := testStore(t)
	ctx := t.Context()
	const host = "Desk-01"
	token, err := s.AddHostToken(ctx, "bound", host)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(token))
	bound := Principal{Kind: HostPrincipal, CredentialDigest: digest[:]}
	legacy := machineTestPrincipal(t, s, "legacy", "")
	owner := Principal{Kind: OwnerPrincipal}
	if name, err := s.AuthenticateToken(ctx, token); err != nil || name != "bound" {
		t.Fatalf("initial authentication: %q, %v", name, err)
	}
	usedAt := clock.Now().UnixMilli()
	if got, err := s.TokenScope(ctx, bound, host); err != nil || !reflect.DeepEqual(got, map[string]any{"scope": "bound"}) {
		t.Fatalf("scope before an observation: %v, %v", got, err)
	}
	if _, err := s.db.Exec(`UPDATE HostToken SET observed_mismatch_ms=20, denied_mismatch_ms=30 WHERE name='bound';
UPDATE HostToken SET observation_host_id='Desk-01', observed_mismatch_ms=40 WHERE name='legacy'`); err != nil {
		t.Fatal(err)
	}
	actor, _ := session(t, s, 1)
	clock.advance(time.Hour)

	if name, err := s.LookupToken(ctx, token); err != nil || name != "bound" {
		t.Fatalf("read-only authentication: %q, %v", name, err)
	}
	for _, tc := range []struct {
		principal Principal
		want      map[string]any
	}{
		{bound, map[string]any{"scope": "bound", "last_mismatch_ms": int64(30)}},
		{legacy, map[string]any{"scope": "legacy", "last_mismatch_ms": int64(40)}},
		{owner, map[string]any{"scope": "legacy"}},
	} {
		if got, err := s.TokenScope(ctx, tc.principal, host); err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s scope: %v, %v, want %v", tc.principal.Kind, got, err, tc.want)
		}
	}
	_, err = s.TokenScope(ctx, bound, "desk-01")
	machineTestError(t, err, "unauthorized", "host_mismatch")
	if n := rowCount(t, s, `SELECT COUNT(*) FROM HostToken
WHERE (name='bound' AND requests=1 AND last_used_ms=? AND legacy_use_ms IS NULL AND observed_mismatch_ms=20 AND denied_mismatch_ms=30)
OR (name='legacy' AND requests=0 AND last_used_ms IS NULL AND legacy_use_ms IS NULL AND observed_mismatch_ms=40)`, usedAt); n != 2 {
		t.Fatal("scope probe changed token usage or observations")
	}
	if n := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active'", actor.ExecutionID); n != 1 {
		t.Fatal("scope probe expired a session")
	}
}

func TestTokenScopeAuthenticatesBeforeHostValidation(t *testing.T) {
	s, _, _ := testStore(t)
	ctx := t.Context()
	legacy := machineTestPrincipal(t, s, "legacy", "")
	owner := Principal{Kind: OwnerPrincipal}
	retired, err := s.AddHostToken(ctx, "retired", "home")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.RevokeToken(ctx, "retired"); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(retired))
	revoked := Principal{Kind: HostPrincipal, CredentialDigest: digest[:]}
	for _, p := range []Principal{{}, {Kind: ConsolePrincipal}, {Kind: OwnerPrincipal, SessionDigest: make([]byte, 32)}, revoked} {
		_, err := s.TokenScope(ctx, p, "")
		machineTestError(t, err, "unauthorized", "")
	}
	name, err := s.LookupToken(ctx, retired)
	if name != "" {
		t.Fatal("read-only authentication accepted a revoked credential")
	}
	machineTestError(t, err, "unauthorized", "")
	for _, p := range []Principal{owner, legacy} {
		_, err := s.TokenScope(ctx, p, "bad host")
		machineTestError(t, err, "bad_request", "")
	}

	// Startup would refuse an active legacy credential in enforced mode. This
	// fixture also exercises the probe's backstop against that state.
	bound := machineTestPrincipal(t, s, "bound", "home")
	s.hostTokensEnforced = true
	_, err = s.TokenScope(ctx, owner, "")
	machineTestError(t, err, "bad_request", "")
	_, err = s.TokenScope(ctx, owner, "home")
	machineTestError(t, err, "unauthorized", "host_binding_required")
	_, err = s.TokenScope(ctx, legacy, "home")
	machineTestError(t, err, "unauthorized", "")
	if got, err := s.TokenScope(ctx, bound, "home"); err != nil || !reflect.DeepEqual(got, map[string]any{"scope": "bound"}) {
		t.Fatalf("scope under enforcement: %v, %v", got, err)
	}
}

func TestTokenScopeRefusesMalformedObservationData(t *testing.T) {
	s, _, _ := testStore(t)
	p := machineTestPrincipal(t, s, "bound", "home")
	if _, err := s.db.Exec("UPDATE HostToken SET denied_mismatch_ms='invalid' WHERE name='bound'"); err != nil {
		t.Fatal(err)
	}
	if out, err := s.TokenScope(t.Context(), p, "home"); out != nil || err == nil {
		t.Fatalf("corrupt observation projected a scope: %v, %v", out, err)
	}
}
