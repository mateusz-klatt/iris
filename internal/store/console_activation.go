package store

import (
	"context"

	"github.com/mateusz-klatt/iris/internal/consoleauth"
)

// activationRead never calls expiry bookkeeping or commits a write transaction. Its
// deferred rollback also releases a snapshot after cancellation or an error.
func (s *Store) activationRead(ctx context.Context, f func(*transaction) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	defer func() { _, _ = c.ExecContext(context.Background(), "ROLLBACK") }()
	if _, err = c.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	s.transactions.Add(1)
	return f(&transaction{conn: c, ctx: ctx, s: s})
}

// HasEnabledConsoleOperator checks the persisted operator role without expiry
// bookkeeping, writes or notifications. It does not prove possession of an
// operator password; explicit owner activation performs that separate check.
func (s *Store) HasEnabledConsoleOperator(ctx context.Context) (bool, error) {
	var enabled bool
	err := s.activationRead(ctx, func(t *transaction) error {
		return t.row("SELECT EXISTS(SELECT 1 FROM ConsoleAccount WHERE role='operator' AND disabled=0)").Scan(&enabled)
	})
	if err != nil {
		return false, err
	}
	return enabled, nil
}

// RecordConsoleActivationPrepared is a trusted owner audit primitive. The hub
// calls it only after fresh provisioning and successful key publication. It does
// not create or inspect the key, or change the running console's startup gate.
func (s *Store) RecordConsoleActivationPrepared(ctx context.Context, accountID string) error {
	return s.transact(ctx, "record_console_activation", func(t *transaction) error {
		return t.consoleOwnerAction(accountID, "activation_prepared")
	})
}

// PrepareConsoleActivation is a trusted owner setup primitive. The hub must
// authenticate the owner and verify before's password outside the store lock
// before calling it. This transaction rechecks the verified snapshot and enabled
// operator role, clears every console session and connector grant, and records verification.
// The audit record does not claim that subsequent key creation or activation
// succeeded. No browser session is issued and account credentials never escape
// through its result, including when a read, write or commit fails.
func (s *Store) PrepareConsoleActivation(ctx context.Context, before ConsoleAccount) (ConsoleAccount, error) {
	if consoleauth.ValidateHash(before.PasswordHash) != nil {
		return ConsoleAccount{}, fail("bad_request", "invalid console activation material")
	}
	var account ConsoleAccount
	err := s.transact(ctx, "prepare_console_activation", func(t *transaction) error {
		var err error
		account, err = t.consoleSnapshot(before)
		if err != nil {
			return err
		}
		if account.Role != "operator" || !account.Enabled() {
			return fail("unauthorized", "enabled console operator required")
		}
		if _, err = t.exec("DELETE FROM ConsoleSession"); err != nil {
			return err
		}
		// Every connector was approved through the browser authority this resets (ADR 045).
		if err = t.revokeConnectorGrants("1=1"); err != nil {
			return err
		}
		if err = t.dropEnrollments("1=1"); err != nil {
			return err
		}
		if err = t.consoleOwnerAction(account.ID, "activation_verified"); err != nil {
			return err
		}
		t.notify = true
		return nil
	})
	if err != nil {
		return ConsoleAccount{}, err
	}
	account.PasswordHash, account.LoginKey = "", ""
	return account, nil
}
