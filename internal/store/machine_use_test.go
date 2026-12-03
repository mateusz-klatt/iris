package store

import (
	"context"
	"testing"
	"time"
)

func machineInventory(t *testing.T, s *Store, name string) map[string]any {
	t.Helper()
	out, err := s.TokenInventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if name == "" {
		return out
	}
	for _, token := range out["tokens"].([]map[string]any) {
		if token["name"] == name {
			return token
		}
	}
	t.Fatalf("token %q absent from inventory", name)
	return nil
}

func TestMachineUseOwnerAndWatchRecordDifferentOutcomes(t *testing.T) {
	s, clock, _ := testStore(t)
	owner := Principal{Kind: OwnerPrincipal}
	acting, _ := session(t, s, 1)
	var use MachineUse
	ctx := WithMachineUse(t.Context(), &use)
	if _, err := s.CallAuthorized(ctx, owner, "agents", Request{}); err != nil {
		t.Fatal(err)
	}
	operationTime := clock.Now().UnixMilli()
	if got := machineInventory(t, s, "")["legacy_owner_last_machine_use_ms"]; got != operationTime {
		t.Fatalf("ordinary owner operation timestamp=%v", got)
	}
	clock.advance(time.Millisecond)
	use = MachineUse{}
	if _, err := s.CallAuthorized(ctx, owner, "validate", acting); err != nil {
		t.Fatal(err)
	}
	s.RecordMachineUse(ctx, use, false)
	if got := machineInventory(t, s, "")["legacy_owner_last_machine_use_ms"]; got != operationTime {
		t.Fatalf("validation without accepted watch changed last use to %v", got)
	}
	s.RecordMachineUse(ctx, use, true)
	if got := machineInventory(t, s, "")["legacy_owner_last_machine_use_ms"]; got != clock.Now().UnixMilli() {
		t.Fatalf("accepted watch timestamp=%v", got)
	}
}

func TestMachineUseChecksTheCurrentObservationAndCredential(t *testing.T) {
	s, clock, _ := testStore(t)
	const legacyName, boundName = "legacy", "bound"
	legacy := machineTestPrincipal(t, s, legacyName, "")
	bound := machineTestPrincipal(t, s, boundName, "desk")
	observer := "workstation"
	if err := s.SetObservationHost(t.Context(), legacyName, &observer); err != nil {
		t.Fatal(err)
	}
	actor, _ := session(t, s, 1)
	actor.Generation++
	var use MachineUse
	ctx := WithMachineUse(t.Context(), &use)
	_, err := s.CallAuthorized(ctx, legacy, "validate", actor)
	machineTestError(t, err, "lost", "")
	s.RecordMachineUse(ctx, use, false)
	got := machineInventory(t, s, legacyName)
	if got["observed_mismatch_ms"] != clock.Now().UnixMilli() || got["last_machine_use_ms"] != nil {
		t.Fatalf("refusal observation=%v", got)
	}
	if err := s.SetObservationHost(t.Context(), legacyName, nil); err != nil {
		t.Fatal(err)
	}
	s.RecordMachineUse(ctx, use, false)
	if got := machineInventory(t, s, legacyName)["observed_mismatch_ms"]; got != nil {
		t.Fatalf("obsolete observation restored after clear: %v", got)
	}
	use = MachineUse{}
	if _, err := s.CallAuthorized(ctx, legacy, "hooks_seen", Request{Host: "host"}); err != nil {
		t.Fatal(err)
	}
	if got := machineInventory(t, s, legacyName)["last_machine_use_ms"]; got != clock.Now().UnixMilli() {
		t.Fatalf("legacy use timestamp=%v", got)
	}

	use = MachineUse{}
	_, err = s.CallAuthorized(ctx, bound, "hooks_seen", Request{Host: "host"})
	machineTestError(t, err, "unauthorized", "host_mismatch")
	if _, err := s.RevokeToken(context.Background(), boundName); err != nil {
		t.Fatal(err)
	}
	s.RecordMachineUse(ctx, use, false)
	if got := machineInventory(t, s, boundName)["denied_mismatch_ms"]; got != nil {
		t.Fatalf("revoked digest updated mismatch time: %v", got)
	}
	use = MachineUse{}
	fresh := machineTestPrincipal(t, s, boundName, "desk")
	_, err = s.CallAuthorized(ctx, fresh, "hooks_seen", Request{Host: "host"})
	machineTestError(t, err, "unauthorized", "host_mismatch")
	s.RecordMachineUse(ctx, use, false)
	if got := machineInventory(t, s, boundName)["denied_mismatch_ms"]; got != clock.Now().UnixMilli() {
		t.Fatalf("active credential denied mismatch timestamp=%v", got)
	}
}
