package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"regexp"

	"github.com/mateusz-klatt/iris/internal/config"
)

var tokenName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

// AddToken issues an unbound credential in compatibility mode.
func (s *Store) AddToken(ctx context.Context, name string) (string, error) {
	return s.addToken(ctx, name, "")
}

// AddHostToken issues a credential bound to the exact host ID.
func (s *Store) AddHostToken(ctx context.Context, name, host string) (string, error) {
	if !config.ValidHostID(host) {
		return "", fail("bad_request", invalidHostID)
	}
	return s.addToken(ctx, name, host)
}

// addToken returns the secret only after commit. Reusing a revoked name creates
// an independent credential with fresh usage and observation metadata.
func (s *Store) addToken(ctx context.Context, name, host string) (string, error) {
	var token string
	err := s.transact(ctx, "add_token", func(t *transaction) error {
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
 observed_mismatch_ms=NULL,denied_mismatch_ms=NULL,owner_account_id=NULL,label=NULL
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
	s.storeTokenUses(ctx)
	var out []map[string]any
	err := s.transact(ctx, "list_tokens", func(t *transaction) error {
		var err error
		out, err = t.listTokens()
		return err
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
	binding, err := t.activeTokenBinding(digest)
	return binding.name, err
}

// LookupToken authenticates a named credential without recording a use.
func (s *Store) LookupToken(ctx context.Context, token string) (string, error) {
	return s.lookupToken(ctx, sha256.Sum256([]byte(token)))
}

func (s *Store) lookupToken(ctx context.Context, digest [32]byte) (string, error) {
	var name string
	err := s.readFrom(ctx, s.authDB, func(t *transaction) error {
		var err error
		name, err = t.activeTokenName(digest[:])
		return err
	})
	return name, err
}

// AuthenticateToken checks current revocation state on every request, without a cache. The check
// only reads, on connections of its own, so it waits neither for the writer nor for the console's
// reads. The use is counted in memory and written at most once per tokenUseInterval.
func (s *Store) AuthenticateToken(ctx context.Context, token string) (string, error) {
	digest := sha256.Sum256([]byte(token))
	name, err := s.lookupToken(ctx, digest)
	if err != nil {
		return "", err
	}
	if s.countTokenUse(digest) {
		s.writeTokenUses(ctx, digest)
	}
	return name, nil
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
		if !config.ValidHostID(host) {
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

// RevokeToken ends any credential, for the hub's owner, and returns its digest, by which the hub
// closes its streams.
func (s *Store) RevokeToken(ctx context.Context, name string) (string, error) {
	var digest string
	err := s.transact(ctx, "revoke_token", func(t *transaction) (err error) {
		digest, err = t.revokeToken(name)
		return err
	})
	return digest, err
}

// revokeToken ends a credential. One that belongs to an account takes its computer's sessions and
// claims with it, because no other token is bound to that host (ADR 051).
func (t *transaction) revokeToken(name string) (string, error) {
	var digest []byte
	var host string
	var owned bool
	err := t.row("SELECT digest,COALESCE(host_id,''),owner_account_id IS NOT NULL FROM HostToken WHERE name=?", name).Scan(&digest, &host, &owned)
	if err != nil {
		return "", missing(err, "unknown token name")
	}
	_, err = t.exec("UPDATE HostToken SET revoked_ms=COALESCE(revoked_ms,?) WHERE name=?", t.s.clock.Now().UnixMilli(), name)
	if err == nil && owned {
		err = t.endHostSessions(host, hostScope{})
	}
	return base64.RawURLEncoding.EncodeToString(digest), err
}

// TokenActive checks a digest for streams already authenticated by the hub.
// RevokedTokenName names a token that was valid once and has been revoked, so the hub can log
// it apart from an unknown one. Any failure reads as not revoked.
func (s *Store) RevokedTokenName(ctx context.Context, token string) (string, bool) {
	digest := sha256.Sum256([]byte(token))
	var name string
	err := s.transact(ctx, "revoked_token_name", func(t *transaction) error {
		return t.row("SELECT name FROM HostToken WHERE digest=? AND revoked_ms IS NOT NULL", digest[:]).Scan(&name)
	})
	return name, err == nil
}
func (s *Store) TokenActive(ctx context.Context, encoded string) bool {
	digest, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	err = s.readTransact(ctx, func(t *transaction) error {
		_, err := t.activeTokenBinding(digest)
		return err
	})
	return err == nil
}
