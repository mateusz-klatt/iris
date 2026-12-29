package store

import (
	"context"
	"database/sql"

	"github.com/mateusz-klatt/iris/internal/config"
)

// SetObservationHost assigns an owner-verified comparison value to an active
// legacy label. The value carries no authority to act for that host.
func (s *Store) SetObservationHost(ctx context.Context, name string, host *string) error {
	var value any
	if host != nil {
		if !config.ValidHostID(*host) {
			return fail("bad_request", invalidHostID)
		}
		value = *host
	}
	return s.transact(ctx, "set_observation_host", func(t *transaction) error {
		var legacy bool
		err := t.row(`SELECT host_id IS NULL AND revoked_ms IS NULL FROM HostToken WHERE name=?`, name).Scan(&legacy)
		if err != nil {
			return missing(err, "Unknown token label.")
		}
		if !legacy || t.s.hostTokensEnforced {
			return fail("conflict", "Only active legacy tokens can be assigned an observation host.")
		}
		_, err = t.execQuiet(`UPDATE HostToken SET observation_host_id=?, observed_mismatch_ms=NULL
WHERE name=? AND observation_host_id IS NOT ?`, value, name, value)
		return err
	})
}

// TokenInventory projects the effective policy and credential metadata from a
// single read snapshot. The owner route verifies the caller before entering it.
func (s *Store) TokenInventory(ctx context.Context) (map[string]any, error) {
	s.storeTokenUses(ctx)
	var out map[string]any
	err := s.readTransact(ctx, func(t *transaction) error {
		var owner sql.NullInt64
		if err := t.row("SELECT owner_legacy_use_ms FROM HostTokenPolicy WHERE id=1").Scan(&owner); err != nil {
			return err
		}
		tokens, err := t.listTokens()
		if err != nil {
			return err
		}
		out = map[string]any{
			"host_token_mode":                  t.hostTokenModeName(),
			"legacy_owner_last_machine_use_ms": nullableMillis(owner),
			"tokens":                           tokens,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// listTokens is every token, revoked ones too. One that belongs to an account also says whose it is
// and what they call the computer (ADR 051). The others leave both out, as before there were owners.
func (t *transaction) listTokens() ([]map[string]any, error) {
	rows, err := t.rows(`SELECT name,created_ms,revoked_ms,last_used_ms,requests,host_id,observation_host_id,
 legacy_use_ms,observed_mismatch_ms,denied_mismatch_ms,owner_account_id,label FROM HostToken ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []map[string]any{}
	for rows.Next() {
		var name string
		var created, count int64
		var host, observation, owner, label sql.NullString
		var revoked, used, legacy, observed, denied sql.NullInt64
		rows.Scan(&name, &created, &revoked, &used, &count, &host, &observation, &legacy, &observed, &denied, &owner, &label)
		token := map[string]any{
			"name":                 name,
			"created_ms":           created,
			"revoked_ms":           nullableMillis(revoked),
			"last_used_ms":         nullableMillis(used),
			"requests":             count,
			"host_id":              nullableString(host),
			"observation_host_id":  nullableString(observation),
			"last_machine_use_ms":  nullableMillis(legacy),
			"observed_mismatch_ms": nullableMillis(observed),
			"denied_mismatch_ms":   nullableMillis(denied),
		}
		if owner.Valid {
			token["owner_account_id"], token["label"] = owner.String, label.String
		}
		out = append(out, token)
	}
	return out, rows.Err()
}

func (t *transaction) hostTokenModeName() string {
	if t.s.hostTokensEnforced {
		return "enforced"
	}
	return "compatibility"
}

func (t *transaction) hostTokenDiagnostics() (map[string]any, error) {
	var active int64
	var legacy, observed, denied, owner sql.NullInt64
	err := t.row(`SELECT named.active,named.legacy,named.observed,named.denied,p.owner_legacy_use_ms
FROM (SELECT COUNT(CASE WHEN host_id IS NULL AND revoked_ms IS NULL THEN 1 END) AS active,
 MAX(CASE WHEN host_id IS NULL THEN legacy_use_ms END) AS legacy,
 MAX(CASE WHEN host_id IS NULL THEN observed_mismatch_ms END) AS observed,
 MAX(CASE WHEN host_id IS NOT NULL THEN denied_mismatch_ms END) AS denied
 FROM HostToken) named JOIN HostTokenPolicy p ON p.id=1`).Scan(&active, &legacy, &observed, &denied, &owner)
	if err != nil {
		return nil, err
	}
	if owner.Valid && (!legacy.Valid || owner.Int64 > legacy.Int64) {
		legacy = owner
	}
	return map[string]any{
		"host_token_mode":            t.hostTokenModeName(),
		"active_legacy_tokens":       active,
		"last_legacy_machine_use_ms": nullableMillis(legacy),
		"last_observed_mismatch_ms":  nullableMillis(observed),
		"last_denied_mismatch_ms":    nullableMillis(denied),
	}, nil
}
