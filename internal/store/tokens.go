package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"regexp"
)

var tokenName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

// AddToken issues an unbound credential in compatibility mode.
func (s *Store) AddToken(ctx context.Context, name string) (string, error) {
	return s.addToken(ctx, name, "")
}

// AddHostToken issues a credential bound to the exact host ID.
func (s *Store) AddHostToken(ctx context.Context, name, host string) (string, error) {
	if !validHostID(host) {
		return "", fail("bad_request", invalidHostID)
	}
	return s.addToken(ctx, name, host)
}

// addToken returns the secret only after commit. Reusing a revoked name creates
// an independent credential with fresh usage and observation metadata.
func (s *Store) addToken(ctx context.Context, name, host string) (string, error) {
	var token string
	err := s.transact(ctx, func(t *transaction) error {
		if host == "" && t.s.hostTokensEnforced {
			return fail("bad_request", "A host ID is required. Use iris token add --host-id ID NAME.")
		}
		if !tokenName.MatchString(name) {
			return fail("bad_request", "token name must be 1-64 ASCII letters, digits, dots, underscores or hyphens, starting with a letter or digit")
		}
		var raw [32]byte
		_, _ = rand.Read(raw[:]) // crypto/rand.Read never returns an error
		token = base64.RawURLEncoding.EncodeToString(raw[:])
		digest := sha256.Sum256([]byte(token))
		result, err := t.exec(`INSERT INTO HostToken(name,digest,created_ms,host_id) VALUES(?,?,?,NULLIF(?,''))
ON CONFLICT(name) DO UPDATE SET
 digest=excluded.digest,created_ms=excluded.created_ms,host_id=excluded.host_id,
 revoked_ms=NULL,last_used_ms=NULL,requests=0,observation_host_id=NULL,legacy_use_ms=NULL,
 observed_mismatch_ms=NULL,denied_mismatch_ms=NULL
WHERE HostToken.revoked_ms IS NOT NULL`, name, digest[:], s.clock.Now().UnixMilli(), host)
		if err != nil {
			return err
		}
		n, _ := result.RowsAffected()
		if n == 0 {
			return fail("conflict", "token name already exists; revoke it before replacing")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

func (s *Store) ListTokens(ctx context.Context) ([]map[string]any, error) {
	out := []map[string]any{}
	err := s.transact(ctx, func(t *transaction) error {
		rows, err := t.rows("SELECT name,created_ms,revoked_ms,last_used_ms,requests FROM HostToken ORDER BY name")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name string
			var created, count int64
			var revoked, used sql.NullInt64
			rows.Scan(&name, &created, &revoked, &used, &count)
			out = append(out, map[string]any{"name": name, "created_ms": created, "revoked_ms": nullableMillis(revoked), "last_used_ms": nullableMillis(used), "requests": count})
		}
		return rows.Err()
	})
	return out, err
}
func nullableMillis(n sql.NullInt64) any {
	if n.Valid {
		return n.Int64
	}
	return nil
}

func (t *transaction) activeTokenName(digest []byte) (string, error) {
	var name string
	err := t.row("SELECT name FROM HostToken WHERE digest=? AND revoked_ms IS NULL", digest).Scan(&name)
	return name, absent(err, "unauthorized", invalidMachineToken)
}

// LookupToken authenticates a named credential without recording a use.
func (s *Store) LookupToken(ctx context.Context, token string) (string, error) {
	digest := sha256.Sum256([]byte(token))
	var name string
	err := s.readTransact(ctx, func(t *transaction) error {
		var err error
		name, err = t.activeTokenName(digest[:])
		return err
	})
	return name, err
}

// AuthenticateToken checks current revocation state on every request, without a cache.
func (s *Store) AuthenticateToken(ctx context.Context, token string) (string, error) {
	digest := sha256.Sum256([]byte(token))
	var name string
	err := s.transact(ctx, func(t *transaction) error {
		var err error
		name, err = t.activeTokenName(digest[:])
		if err != nil {
			return err
		}
		_, err = t.execQuiet("UPDATE HostToken SET last_used_ms=?,requests=requests+1 WHERE name=?", s.clock.Now().UnixMilli(), name)
		return err
	})
	return name, err
}

// TokenScope verifies a trusted machine principal against the requested host in
// a read-only snapshot. Only the caller's scope and relevant mismatch time leave
// that snapshot.
func (s *Store) TokenScope(ctx context.Context, p Principal, host string) (map[string]any, error) {
	var out map[string]any
	err := s.readTransact(ctx, func(t *transaction) error {
		if (p.Kind != OwnerPrincipal && p.Kind != HostPrincipal) || len(p.SessionDigest) != 0 {
			return fail("unauthorized", invalidMachineToken)
		}
		var boundHost string
		if p.Kind == HostPrincipal {
			var err error
			boundHost, err = t.activeTokenHost(p.CredentialDigest)
			if err != nil {
				return err
			}
		}
		if !validHostID(host) {
			return fail("bad_request", invalidHostID)
		}
		if p.Kind == OwnerPrincipal && t.s.hostTokensEnforced {
			return hostBindingRequired()
		}
		scope := "legacy"
		if boundHost != "" {
			if boundHost != host {
				return hostMismatch()
			}
			scope = "bound"
		}
		out = map[string]any{"scope": scope}
		if p.Kind == HostPrincipal {
			var mismatch sql.NullInt64
			err := t.row(`SELECT CASE WHEN host_id IS NULL THEN observed_mismatch_ms ELSE denied_mismatch_ms END
FROM HostToken WHERE digest=? AND revoked_ms IS NULL`, p.CredentialDigest).Scan(&mismatch)
			if err != nil {
				return absent(err, "unauthorized", invalidMachineToken)
			}
			if mismatch.Valid {
				out["last_mismatch_ms"] = mismatch.Int64
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) RevokeToken(ctx context.Context, name string) (string, error) {
	var digest []byte
	err := s.transact(ctx, func(t *transaction) error {
		err := t.row("SELECT digest FROM HostToken WHERE name=?", name).Scan(&digest)
		if errors.Is(err, sql.ErrNoRows) {
			return fail("not_found", "unknown token name")
		}
		if err != nil {
			return err
		}
		_, err = t.exec("UPDATE HostToken SET revoked_ms=COALESCE(revoked_ms,?) WHERE name=?", s.clock.Now().UnixMilli(), name)
		return err
	})
	return base64.RawURLEncoding.EncodeToString(digest), err
}

// TokenActive checks a digest for streams already authenticated by the hub.
// RevokedTokenName names a token that was valid once and has been revoked, so the hub can log
// it apart from an unknown one. Any failure reads as not revoked.
func (s *Store) RevokedTokenName(ctx context.Context, token string) (string, bool) {
	digest := sha256.Sum256([]byte(token))
	var name string
	err := s.transact(ctx, func(t *transaction) error {
		return t.row("SELECT name FROM HostToken WHERE digest=? AND revoked_ms IS NOT NULL", digest[:]).Scan(&name)
	})
	return name, err == nil
}
func (s *Store) TokenActive(ctx context.Context, encoded string) bool {
	digest, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	var n int
	err = s.transact(ctx, func(t *transaction) error {
		return t.row("SELECT COUNT(*) FROM HostToken WHERE digest=? AND revoked_ms IS NULL", digest).Scan(&n)
	})
	return err == nil && n == 1
}
