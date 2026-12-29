package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode"
)

// A person adds a computer of their own with a code (ADR 051). The console shows the code once, and
// the computer sends it to the hub to get its token. So the token, which lasts, never passes through
// a clipboard or a shell's history. The hub chooses the computer's host ID and the token's name, and
// the person gives the computer a label.
const (
	// MaxOwnHostTokens bounds what one account has at a time: its active tokens and the codes that
	// can still become one.
	MaxOwnHostTokens = 10
	// HostEnrollmentLifetime is how long a code works, on the connector clock. If the hub crashes and
	// its wall clock is set back before the next start, a code can get up to that time again (ADR 045,
	// Clock rollback).
	HostEnrollmentLifetime = 5 * time.Minute

	maxHostLabel = 64

	// pendingEnrollmentSQL holds for a code that a computer can still use at ?2.
	pendingEnrollmentSQL = "used_ms IS NULL AND expires_ms>?2"
)

// HostEnrollment is a code that a person has asked for and no computer has used yet. The code itself
// is never part of it.
type HostEnrollment struct {
	ID        string `json:"enrollment_id"`
	HostID    string `json:"host_id"`
	Label     string `json:"label"`
	CreatedMS int64  `json:"created_ms"`
	ExpiresMS int64  `json:"expires_ms"`
}

// OwnHost is a computer that a person added. Its token is never part of it.
type OwnHost struct {
	Name       string `json:"name"`
	Label      string `json:"label"`
	HostID     string `json:"host_id"`
	CreatedMS  int64  `json:"created_ms"`
	LastUsedMS *int64 `json:"last_used_ms"`
	Requests   int64  `json:"requests"`
}

// ValidateHostLabel checks what a person calls their computer. The details of a refusal name the
// field, so that a form can mark it. The label follows the rule for a connector client's name: the
// console shows it in a sentence too.
func ValidateHostLabel(label string) error {
	directs := func(r rune) bool { return unicode.Is(unicode.Bidi_Control, r) }
	if label == "" || !connectorText(label, maxHostLabel) || strings.TrimSpace(label) != label || strings.IndexFunc(label, directs) >= 0 {
		return &Error{Code: "bad_request", Message: "computer label must be 1-64 bytes of printable UTF-8 without direction controls or surrounding spaces",
			Details: map[string]any{"field": "label"}}
	}
	return nil
}

// shortID is id with 64 random bits instead of 128. People read these in lists and commands.
func shortID(prefix string) string { return id(prefix)[:len(prefix)+16] }

// CreateHostEnrollment makes a code with which the signed-in person adds one computer. The code
// exists nowhere else: only its SHA-256 digest is stored. before is the account whose password the
// transport has just verified: its password or access changing since then refuses the code.
func (s *Store) CreateHostEnrollment(ctx context.Context, p Principal, before ConsoleAccount, label string) (HostEnrollment, string, error) {
	if err := ValidateHostLabel(label); err != nil {
		return HostEnrollment{}, "", err
	}
	code, digest := connectorToken()
	e := HostEnrollment{ID: id("he_"), HostID: shortID("h_"), Label: label}
	err := s.transact(ctx, "create_host_enrollment", func(t *transaction) error {
		account, err := t.connectorPerson(p)
		if err != nil {
			return err
		}
		if account.ID != before.ID {
			return fail("forbidden", "only the current account may add its own computer")
		}
		if _, err = t.consoleSnapshot(before); err != nil {
			return err
		}
		if e.CreatedMS, err = t.persistConnectorClock(); err != nil {
			return err
		}
		e.ExpiresMS = e.CreatedMS + HostEnrollmentLifetime.Milliseconds()
		var held int
		if err = t.row(`SELECT (SELECT COUNT(*) FROM HostToken WHERE owner_account_id=?1 AND revoked_ms IS NULL)
 +(SELECT COUNT(*) FROM HostEnrollment WHERE owner_account_id=?1 AND `+pendingEnrollmentSQL+`)`, account.ID, e.CreatedMS).Scan(&held); err != nil {
			return err
		}
		if held >= MaxOwnHostTokens {
			return &Error{Code: "conflict", Message: "this account has as many computers as it may add; remove one first",
				Details: map[string]any{"limit": "host_token_limit"}}
		}
		if _, err = t.execQuiet("INSERT INTO HostEnrollment(id,digest,owner_account_id,host_id,token_name,label,created_ms,expires_ms) VALUES(?,?,?,?,?,?,?,?)",
			e.ID, digest, account.ID, e.HostID, shortID("ht_"), label, e.CreatedMS, e.ExpiresMS); err != nil {
			return err
		}
		return t.consoleAction(account.ID, account.ID, "host_enroll_create")
	})
	if err != nil {
		return HostEnrollment{}, "", err
	}
	return e, code, nil
}

// RedeemHostEnrollment gives the computer that sends a code its host ID and its token, once. A
// computer that loses the answer needs a new code.
func (s *Store) RedeemHostEnrollment(ctx context.Context, code string) (hostID, token string, err error) {
	digest := connectorDigest(code)
	// Anyone can send a code, so one that doesn't work is refused without waiting for the writer.
	if err = s.readTransact(ctx, func(t *transaction) error {
		_, err := t.pendingEnrollment(digest, t.connectorNow())
		return err
	}); err != nil {
		return "", "", err
	}
	token, tokenDigest := connectorToken()
	err = s.transact(ctx, "redeem_host_enrollment", func(t *transaction) error {
		now, err := t.persistConnectorClock()
		if err != nil {
			return err
		}
		e, err := t.pendingEnrollment(digest, now)
		if err != nil {
			return err
		}
		if _, err = t.execQuiet("UPDATE HostEnrollment SET used_ms=? WHERE digest=?", now, digest); err != nil {
			return err
		}
		if _, err = t.exec("INSERT INTO HostToken(name,digest,created_ms,host_id,owner_account_id,label) VALUES(?,?,?,?,?,?)",
			e.name, tokenDigest, s.clock.Now().UnixMilli(), e.host, e.owner, e.label); err != nil {
			return err
		}
		hostID = e.host
		return t.consoleAction(e.owner, e.owner, "host_enroll_complete")
	})
	if err != nil {
		return "", "", err
	}
	return hostID, token, nil
}

type hostEnrollmentRow struct{ owner, host, name, label string }

// pendingEnrollment finds a code that works at now. Any other code gets the same answer: one that
// never existed, one used, cancelled or expired, and one whose account has lost its access.
func (t *transaction) pendingEnrollment(digest []byte, now int64) (hostEnrollmentRow, error) {
	var e hostEnrollmentRow
	err := t.row(`SELECT e.owner_account_id,e.host_id,e.token_name,e.label
 FROM HostEnrollment e JOIN ConsoleAccount a ON a.id=e.owner_account_id
 WHERE e.digest=?1 AND `+pendingEnrollmentSQL+` AND `+connectorAccountEligibleSQL, digest, now).Scan(&e.owner, &e.host, &e.name, &e.label)
	if errors.Is(err, sql.ErrNoRows) {
		// A hub without this route answers unauthorized too, so the reason says that the code was refused.
		return e, &Error{Code: "unauthorized", Message: "unknown or expired enrollment code", Details: map[string]any{"reason": "enrollment_code"}}
	}
	return e, err
}

// OwnHosts lists the computers that the signed-in person has added, and the codes that a computer
// can still use. A row that cannot be read fails the whole list.
func (s *Store) OwnHosts(ctx context.Context, p Principal) ([]OwnHost, []HostEnrollment, error) {
	s.storeTokenUses(ctx)
	var hosts []OwnHost
	var pending []HostEnrollment
	err := s.readTransact(ctx, func(t *transaction) error {
		account, err := t.connectorPerson(p)
		if err != nil {
			return err
		}
		if hosts, err = t.ownHosts(account.ID); err != nil {
			return err
		}
		pending, err = t.pendingEnrollments(account.ID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return hosts, pending, nil
}

func (t *transaction) ownHosts(account string) ([]OwnHost, error) {
	rows, err := t.rows(`SELECT name,label,host_id,created_ms,last_used_ms,requests FROM HostToken
 WHERE owner_account_id=? AND revoked_ms IS NULL ORDER BY created_ms,name`, account)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	hosts := []OwnHost{}
	for rows.Next() {
		var h OwnHost
		rows.Scan(&h.Name, &h.Label, &h.HostID, &h.CreatedMS, &h.LastUsedMS, &h.Requests)
		hosts = append(hosts, h)
	}
	return hosts, rows.Err()
}

func (t *transaction) pendingEnrollments(account string) ([]HostEnrollment, error) {
	rows, err := t.rows(`SELECT id,host_id,label,created_ms,expires_ms FROM HostEnrollment
 WHERE owner_account_id=?1 AND `+pendingEnrollmentSQL+` ORDER BY created_ms,id`, account, t.connectorNow())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	pending := []HostEnrollment{}
	for rows.Next() {
		var e HostEnrollment
		rows.Scan(&e.ID, &e.HostID, &e.Label, &e.CreatedMS, &e.ExpiresMS)
		pending = append(pending, e)
	}
	return pending, rows.Err()
}

// RevokeOwnHost removes one of the signed-in person's computers, as RevokeToken does for the hub's
// owner. A token of anyone else, one without an owner and one already revoked are unknown to them.
func (s *Store) RevokeOwnHost(ctx context.Context, p Principal, name string) (digest string, err error) {
	err = s.transact(ctx, "revoke_own_host", func(t *transaction) error {
		account, err := t.connectorPerson(p)
		if err != nil {
			return err
		}
		var known bool
		if err = t.row("SELECT 1 FROM HostToken WHERE name=? AND owner_account_id=? AND revoked_ms IS NULL", name, account.ID).Scan(&known); err != nil {
			return missing(err, "unknown computer")
		}
		if digest, err = t.revokeToken(name); err != nil {
			return err
		}
		return t.consoleAction(account.ID, account.ID, "host_revoke")
	})
	if err != nil {
		return "", err
	}
	return digest, nil
}

// CancelHostEnrollment deletes one of the signed-in person's codes that no computer has used, expired
// or not. A used one is unknown: an answer that it was cancelled would hide the computer it added.
func (s *Store) CancelHostEnrollment(ctx context.Context, p Principal, enrollmentID string) error {
	return s.transact(ctx, "cancel_host_enrollment", func(t *transaction) error {
		account, err := t.connectorPerson(p)
		if err != nil {
			return err
		}
		result, err := t.execQuiet("DELETE FROM HostEnrollment WHERE id=? AND owner_account_id=? AND used_ms IS NULL", enrollmentID, account.ID)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return fail("not_found", "unknown enrollment code")
		}
		return t.consoleAction(account.ID, account.ID, "host_revoke")
	})
}
