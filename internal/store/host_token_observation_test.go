package store

import (
	"errors"
	"reflect"
	"testing"
)

func TestSetObservationHostResetsOnlyTheObservedMismatch(t *testing.T) {
	s, _, _ := testStore(t)
	ctx := t.Context()
	principal := machineTestPrincipal(t, s, "legacy", "")
	host, replacement := "Desk-01", "desk-01"
	changes := s.Changes()
	if err := s.SetObservationHost(ctx, "legacy", &host); err != nil {
		t.Fatal(err)
	}
	if s.Changes() != changes {
		t.Fatal("an observation assignment woke coordination streams")
	}
	if _, err := s.db.Exec(`UPDATE HostToken SET legacy_use_ms=10, observed_mismatch_ms=20 WHERE name='legacy'`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host        *string
		observation any
		mismatch    any
	}{
		{&host, host, int64(20)},
		{&replacement, replacement, nil},
		{nil, nil, nil},
	} {
		// Clearing is a real reset when the current assignment has an observation.
		if tc.host == nil {
			if _, err := s.db.Exec(`UPDATE HostToken SET observed_mismatch_ms=30 WHERE name='legacy'`); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.SetObservationHost(ctx, "legacy", tc.host); err != nil {
			t.Fatal(err)
		}
		tokens, err := s.ListTokens(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := tokens[0]; got["observation_host_id"] != tc.observation || got["observed_mismatch_ms"] != tc.mismatch ||
			got["last_machine_use_ms"] != int64(10) || got["host_id"] != nil || got["requests"] != int64(0) {
			t.Fatalf("unexpected metadata after assignment %v: %v", tc.observation, got)
		}
		probe, err := s.TokenScope(ctx, principal, "unrelated-host")
		if err != nil || probe["scope"] != "legacy" || probe["last_mismatch_ms"] != tc.mismatch {
			t.Fatalf("an observation affected legacy authority: %v %v", probe, err)
		}
	}
}

func TestSetObservationHostRefusesOtherLabelsAndRollsBackOnFailure(t *testing.T) {
	s, _, _ := testStore(t)
	ctx := t.Context()
	machineTestPrincipal(t, s, "bound", "home")
	machineTestPrincipal(t, s, "revoked", "")
	machineTestPrincipal(t, s, "legacy", "")
	if _, err := s.RevokeToken(ctx, "revoked"); err != nil {
		t.Fatal(err)
	}
	valid, invalid := "home", "bad host"
	for _, tc := range []struct {
		name, code, message string
		host                *string
	}{
		{"missing", "not_found", "Unknown token label.", &valid},
		{"bound", "conflict", "Only active legacy tokens can be assigned an observation host.", &valid},
		{"revoked", "conflict", "Only active legacy tokens can be assigned an observation host.", nil},
		{"legacy", "bad_request", invalidHostID, &invalid},
	} {
		var domain *Error
		err := s.SetObservationHost(ctx, tc.name, tc.host)
		if !errors.As(err, &domain) || domain.Code != tc.code || domain.Message != tc.message {
			t.Fatalf("%s: %v, want %s %q", tc.name, err, tc.code, tc.message)
		}
	}
	if _, err := s.db.Exec(`CREATE TRIGGER reject_observation BEFORE UPDATE OF observation_host_id ON HostToken
BEGIN SELECT RAISE(ABORT,'reject observation'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetObservationHost(ctx, "legacy", &valid); err == nil {
		t.Fatal("failed observation update reported success")
	}
	if n := rowCount(t, s, `SELECT COUNT(*) FROM HostToken WHERE observation_host_id IS NOT NULL`); n != 0 {
		t.Fatalf("refused updates assigned %d hosts", n)
	}
}

func TestTokenInventoryProjectsOnlyCredentialMetadata(t *testing.T) {
	s, clock, _ := testStore(t)
	ctx := t.Context()
	if empty, err := s.TokenInventory(ctx); err != nil || !reflect.DeepEqual(empty, map[string]any{
		"host_token_mode": "compatibility", "legacy_owner_last_machine_use_ms": nil, "tokens": []map[string]any{},
	}) {
		t.Fatalf("empty token inventory: %v %v", empty, err)
	}
	machineTestPrincipal(t, s, "legacy", "")
	machineTestPrincipal(t, s, "bound", "Desk-01")
	if _, err := s.db.Exec(`UPDATE HostTokenPolicy SET owner_legacy_use_ms=50 WHERE id=1;
UPDATE HostToken SET observation_host_id='Another', legacy_use_ms=20, observed_mismatch_ms=30 WHERE name='legacy';
UPDATE HostToken SET last_used_ms=25, requests=2, denied_mismatch_ms=40 WHERE name='bound'`); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"host_token_mode": "compatibility", "legacy_owner_last_machine_use_ms": int64(50),
		"tokens": []map[string]any{
			{"name": "bound", "created_ms": clock.Now().UnixMilli(), "revoked_ms": nil, "last_used_ms": int64(25), "requests": int64(2),
				"host_id": "Desk-01", "observation_host_id": nil, "last_machine_use_ms": nil, "observed_mismatch_ms": nil, "denied_mismatch_ms": int64(40)},
			{"name": "legacy", "created_ms": clock.Now().UnixMilli(), "revoked_ms": nil, "last_used_ms": nil, "requests": int64(0),
				"host_id": nil, "observation_host_id": "Another", "last_machine_use_ms": int64(20), "observed_mismatch_ms": int64(30), "denied_mismatch_ms": nil},
		},
	}
	if got, err := s.TokenInventory(ctx); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected token inventory: %v %v", got, err)
	}
	if _, err := s.db.Exec(`UPDATE HostToken SET observed_mismatch_ms='invalid' WHERE name='legacy'`); err != nil {
		t.Fatal(err)
	}
	if out, err := s.TokenInventory(ctx); out != nil || err == nil {
		t.Fatal("corrupt token metadata produced inventory", out, err)
	}
	if _, err := s.db.Exec(`DELETE FROM HostTokenPolicy`); err != nil {
		t.Fatal(err)
	}
	if out, err := s.TokenInventory(ctx); out != nil || err == nil {
		t.Fatal("missing token policy produced inventory", out, err)
	}
}

// The hub's owner sees whose computer a token is for, also after its removal. The test above shows
// that a token without an owner has neither key.
func TestTokenInventoryNamesTheOwnerOfAPersonalToken(t *testing.T) {
	f := newConnectorFixture(t)
	c := f.addComputer(t, "MacBook")
	now := f.clock.Now().UnixMilli()
	want := map[string]any{"name": c.name, "created_ms": now, "revoked_ms": nil, "last_used_ms": nil, "requests": int64(0),
		"host_id": c.host, "observation_host_id": nil, "last_machine_use_ms": nil, "observed_mismatch_ms": nil, "denied_mismatch_ms": nil,
		"owner_account_id": f.account.ID, "label": "MacBook"}
	listed := func() {
		t.Helper()
		inventory, err := f.s.TokenInventory(t.Context())
		if err != nil || !reflect.DeepEqual(inventory["tokens"], []map[string]any{want}) {
			t.Fatalf("the inventory holds %v, want %v: %v", inventory["tokens"], want, err)
		}
		if tokens, err := f.s.ListTokens(t.Context()); err != nil || !reflect.DeepEqual(tokens, []map[string]any{want}) {
			t.Fatalf("the list holds %v, want %v: %v", tokens, want, err)
		}
	}
	listed()
	if _, err := f.s.RevokeOwnHost(t.Context(), f.person, c.name); err != nil {
		t.Fatal(err)
	}
	want["revoked_ms"] = now
	listed()
}

func TestHostTokenDiagnosticsSeparatesActiveCountFromHistory(t *testing.T) {
	s, clock, path := testStore(t)
	ctx := t.Context()
	check := func(s *Store, mode string, active int64, use, observed, denied any) {
		t.Helper()
		var out map[string]any
		err := s.readTransact(ctx, func(tx *transaction) error {
			var err error
			out, err = tx.hostTokenDiagnostics()
			return err
		})
		want := map[string]any{
			"host_token_mode": mode, "active_legacy_tokens": active, "last_legacy_machine_use_ms": use,
			"last_observed_mismatch_ms": observed, "last_denied_mismatch_ms": denied,
		}
		if err != nil || !reflect.DeepEqual(out, want) {
			t.Fatalf("diagnostics: %v %v, want %v", out, err, want)
		}
	}
	check(s, "compatibility", 0, nil, nil, nil)
	machineTestPrincipal(t, s, "active", "")
	machineTestPrincipal(t, s, "retired", "")
	machineTestPrincipal(t, s, "bound", "Desk-01")
	if _, err := s.db.Exec(`UPDATE HostTokenPolicy SET owner_legacy_use_ms=10 WHERE id=1;
UPDATE HostToken SET observation_host_id='First', legacy_use_ms=15, observed_mismatch_ms=16 WHERE name='active';
UPDATE HostToken SET observation_host_id='Another', legacy_use_ms=20, observed_mismatch_ms=30 WHERE name='retired';
UPDATE HostToken SET denied_mismatch_ms=40 WHERE name='bound'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeToken(ctx, "retired"); err != nil {
		t.Fatal(err)
	}
	check(s, "compatibility", 1, int64(20), int64(30), int64(40))
	if _, err := s.db.Exec(`UPDATE HostTokenPolicy SET owner_legacy_use_ms=50 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeToken(ctx, "active"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := openDatabaseWithHostTokens(path, clock, "sqlite", path+hostTokenMarkerSuffix, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	check(s, "enforced", 0, int64(50), int64(30), int64(40))
	if _, err := s.db.Exec(`DELETE FROM HostTokenPolicy`); err != nil {
		t.Fatal(err)
	}
	if err := s.readTransact(ctx, func(tx *transaction) error {
		_, err := tx.hostTokenDiagnostics()
		return err
	}); err == nil {
		t.Fatal("missing token policy produced diagnostics")
	}
}
