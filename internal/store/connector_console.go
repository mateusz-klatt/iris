package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
)

// Per-grant one-minute limits for state-changing console calls through a connector (ADR 053).
const (
	connectorMarkReadLimit = 30
	connectorOperateLimit  = 20
	connectorAccessLimit   = 10
)

func (t *transaction) chargeConnectorWrite(bucket string, limit int) error {
	if t.connector == nil {
		return nil
	}
	key := "connector-" + bucket + ":" + t.connector.grant
	now := t.s.clock.Now()
	if !t.s.windowRoom(key, 1, limit, now) {
		return fail("rate_limited", fmt.Sprintf("a connector may run %d %s actions a minute; retry later", limit, bucket))
	}
	t.connectorWriteKey, t.connectorWriteAt = key, now
	return nil
}

// hideClaimFence omits global claim fence counters for members (who can infer hidden repository
// claim volume from gaps) and for connector grants without iris.operate (ADR 045, ADR 053).
func (t *transaction) hideClaimFence() bool {
	if t.connector != nil {
		return t.console.Role != "operator" || !scopeHas(t.connector.scopes, ConnectorScopeOperate)
	}
	return t.console != nil && t.console.Role != "operator"
}

type consoleAccountsCursor struct {
	Version int      `json:"v"`
	Scope   [32]byte `json:"s"`
	ID      string   `json:"i"`
}

func consoleAccountMap(a ConsoleAccessAccount) map[string]any {
	grants := make([]map[string]any, len(a.Grants))
	for i, g := range a.Grants {
		grants[i] = map[string]any{"repository_id": g.RepositoryID, "mode": g.Mode}
	}
	var lastLogin sql.NullInt64
	if a.LastLoginMS != nil {
		lastLogin = sql.NullInt64{Int64: *a.LastLoginMS, Valid: true}
	}
	return map[string]any{
		"id":                    a.ID,
		"username":              a.Username,
		"display_name":          a.DisplayName,
		"role":                  a.Role,
		"disabled":              a.Disabled,
		"edit_revision":         a.EditRevision,
		"created_at":            timestamp(sql.NullInt64{Int64: a.CreatedMS, Valid: true}),
		"last_login_at":         timestamp(lastLogin),
		"ui_locale":             a.UILocale,
		"correspondence_locale": a.CorrespondenceLocale,
		"grants":                grants,
	}
}

// consoleAccounts lists console accounts and their repository grants with optional id, role and
// disabled filters before keyset cursor paging (ADR 053). PasswordHash, LoginKey and AuthVersion
// are never projected.
func (t *transaction) consoleAccounts(r Request) (map[string]any, error) {
	if r.ConnectorAccountRole != "" && !consoleRole(r.ConnectorAccountRole) {
		return nil, fail("bad_request", "invalid console role")
	}
	disabledScope := ""
	if r.ConnectorAccountDisabled != nil {
		disabledScope = strconv.FormatBool(*r.ConnectorAccountDisabled)
	}
	rawScope, _ := json.Marshal([]string{"ui-accounts", t.console.ID, r.ConnectorAccountID, r.ConnectorAccountRole, disabledScope})
	cursor := consoleAccountsCursor{Version: 1, Scope: sha256.Sum256(rawScope)}
	if r.Before != "" {
		raw, err := base64.RawURLEncoding.DecodeString(r.Before)
		var decoded consoleAccountsCursor
		if err != nil || json.Unmarshal(raw, &decoded) != nil || decoded.Version != cursor.Version || decoded.Scope != cursor.Scope || decoded.ID == "" {
			return nil, fail("bad_request", "invalid accounts cursor or changed scope")
		}
		cursor = decoded
	}

	where := "1=1"
	var args []any
	if r.ConnectorAccountID != "" {
		where += " AND id=?"
		args = append(args, r.ConnectorAccountID)
	}
	if r.ConnectorAccountRole != "" {
		where += " AND role=?"
		args = append(args, r.ConnectorAccountRole)
	}
	if r.ConnectorAccountDisabled != nil {
		where += " AND disabled=?"
		args = append(args, *r.ConnectorAccountDisabled)
	}
	if cursor.ID != "" {
		where += " AND id>?"
		args = append(args, cursor.ID)
	}

	limit := boundedLimit(r.Limit, 50, 100)
	rows, err := t.rows(`SELECT id,username,role,disabled,display_name,ui_locale,correspondence_locale,created_ms,last_login_ms,edit_revision FROM ConsoleAccount WHERE `+where+` ORDER BY id ASC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := []ConsoleAccessAccount{}
	nextCursor := ""
	for rows.Next() {
		if len(items) == limit {
			raw, _ := json.Marshal(cursor)
			nextCursor = base64.RawURLEncoding.EncodeToString(raw)
			break
		}
		var a ConsoleAccount
		var last sql.NullInt64
		rows.Scan(&a.ID, &a.Username, &a.Role, &a.Disabled, &a.DisplayName, &a.UILocale, &a.CorrespondenceLocale, &a.CreatedMS, &last, &a.EditRevision)
		if last.Valid {
			v := last.Int64
			a.LastLoginMS = &v
		}
		items = append(items, ConsoleAccessAccount{ConsoleAccount: a, Grants: []ConsoleGrant{}})
		cursor.ID = a.ID
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}

	accounts := make([]map[string]any, len(items))
	for i := range items {
		grantRows, err := t.rows("SELECT repository_id,mode FROM ConsoleRepositoryAccess WHERE account_id=? ORDER BY repository_id", items[i].ID)
		if err != nil {
			return nil, err
		}
		for grantRows.Next() {
			var g ConsoleGrant
			grantRows.Scan(&g.RepositoryID, &g.Mode)
			items[i].Grants = append(items[i].Grants, g)
		}
		err = grantRows.Err()
		_ = grantRows.Close()
		if err != nil {
			return nil, err
		}
		accounts[i] = consoleAccountMap(items[i])
	}

	out := map[string]any{"accounts": accounts}
	if nextCursor != "" {
		out["next"] = nextCursor
	}
	return out, nil
}

// consoleAccess runs ChangeConsoleAccess through Store.Call for the connector's set_account_access
// tool (ADR 053). Both disabled and grants must be present explicitly.
func (t *transaction) consoleAccess(r Request) (map[string]any, error) {
	if r.ConnectorAccountDisabled == nil {
		return nil, fail("bad_request", "disabled is required")
	}
	if r.ConnectorGrants == nil {
		return nil, fail("bad_request", "grants are required")
	}
	account, err := t.changeConsoleAccess(r.ConnectorAccountID, r.ConnectorEditRevision, r.ConnectorAccountRole, *r.ConnectorAccountDisabled, r.ConnectorGrants)
	if err != nil {
		return nil, err
	}
	return map[string]any{"account": consoleAccountMap(account)}, nil
}
