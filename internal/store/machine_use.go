package store

import (
	"context"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
)

// MachineUse captures a verified credential and mismatch decision inside an
// operation transaction. It retains only the policy inputs for the writeback.
type MachineUse struct {
	kind     PrincipalKind
	digest   []byte
	binding  hostTokenBinding
	at       int64
	mismatch bool
}

type machineUseKey struct{}

// WithMachineUse captures diagnostics for one call. Ordinary successful use
// commits with the operation. The transport records mismatches and handshakes.
func WithMachineUse(ctx context.Context, use *MachineUse) context.Context {
	return context.WithValue(ctx, machineUseKey{}, use)
}

func machineUseFrom(ctx context.Context) *MachineUse {
	use, _ := ctx.Value(machineUseKey{}).(*MachineUse)
	return use
}

func (u *MachineUse) observeHost(host string) {
	if u != nil && u.binding.host == "" && u.binding.observationHost != "" &&
		host != u.binding.observationHost && config.ValidHostID(host) {
		u.mismatch = true
	}
}

func (t *transaction) recordLegacyUse(u MachineUse) {
	if u.kind == OwnerPrincipal {
		_, _ = t.execQuiet(`UPDATE HostTokenPolicy SET owner_legacy_use_ms=?
WHERE id=1 AND mode='compatibility' AND (owner_legacy_use_ms IS NULL OR owner_legacy_use_ms<?)`, u.at, u.at)
	} else if u.kind == HostPrincipal && u.binding.host == "" {
		_, _ = t.execQuiet(`UPDATE HostToken SET legacy_use_ms=?
WHERE digest=? AND revoked_ms IS NULL AND host_id IS NULL AND (legacy_use_ms IS NULL OR legacy_use_ms<?)`, u.at, u.digest, u.at)
	}
}

// RecordMachineUse writes mismatch timestamps after the domain outcome. A
// deferred success records a handshake or ticket that only the transport sees.
func (s *Store) RecordMachineUse(ctx context.Context, u MachineUse, deferredSuccess bool) {
	if u.kind == "" || (!deferredSuccess && !u.mismatch) || (u.binding.host != "" && !u.mismatch) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_ = s.transact(ctx, "record_machine_use", func(t *transaction) error {
		if deferredSuccess {
			t.recordLegacyUse(u)
		}
		if !u.mismatch {
			return nil
		}
		if u.binding.host != "" {
			_, err := t.execQuiet(`UPDATE HostToken SET denied_mismatch_ms=MAX(COALESCE(denied_mismatch_ms,?),?)
WHERE digest=? AND revoked_ms IS NULL AND host_id=?`, u.at, u.at, u.digest, u.binding.host)
			return err
		}
		_, err := t.execQuiet(`UPDATE HostToken SET observed_mismatch_ms=MAX(COALESCE(observed_mismatch_ms,?),?)
WHERE digest=? AND revoked_ms IS NULL AND host_id IS NULL AND observation_host_id=?`, u.at, u.at, u.digest, u.binding.observationHost)
		return err
	})
}
