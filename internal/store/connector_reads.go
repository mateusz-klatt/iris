package store

import "strings"

const (
	connectorFleetLimit        = 100
	connectorThreadPeopleLimit = 32
	connectorThreadMessages    = 50
	connectorThreadBytes       = 256 << 10
)

func (t *transaction) connectorListLimit(limit int) int {
	if t.connector == nil {
		return -1 // SQLite LIMIT -1 keeps the console's full lists.
	}
	return limit + 1
}

// connectorTruncated marks the enclosing object when a lookahead row proves
// that a capped MCP list omitted an item.
func (t *transaction) connectorTruncated(out map[string]any, size, limit int) bool {
	if t.connector == nil || size <= limit {
		return false
	}
	out["truncated"] = true
	return true
}

func (t *transaction) connectorWhoAmI() (map[string]any, error) {
	out := map[string]any{}
	repositories, err := t.connectorRepositories(out, true)
	if err != nil {
		return nil, err
	}
	a := t.console
	out["account"] = map[string]any{"id": a.ID, "username": a.Username, "display_name": a.DisplayName, "role": a.Role}
	out["scopes"] = strings.Split(t.connector.scopes, " ")
	out["repositories"] = repositories
	return out, nil
}

func (t *transaction) connectorRepositories(out map[string]any, identityOnly bool) ([]map[string]any, error) {
	scope, args := t.repositoryVisibleSQL("r.id")
	rows, err := t.rows(`SELECT r.id,r.name,CASE WHEN ?='operator' THEN 'rw' ELSE
 COALESCE((SELECT mode FROM ConsoleRepositoryAccess WHERE account_id=? AND repository_id=r.id),'') END,
 r.auto_claim_scope,COALESCE((SELECT MAX(substr(alias,?)) FROM RepositoryAlias WHERE repository_id=r.id AND substr(alias,1,?)=?),'')
 FROM Repository r WHERE `+scope+` ORDER BY r.id LIMIT ?`,
		append(append([]any{t.console.Role, t.console.ID, len(outsidePrefix) + 1, len(outsidePrefix), outsidePrefix}, args...), connectorFleetLimit+1)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	repositories := []map[string]any{}
	for rows.Next() {
		if t.connectorTruncated(out, len(repositories)+1, connectorFleetLimit) {
			break
		}
		var id, name, access, claimScope, host string
		rows.Scan(&id, &name, &access, &claimScope, &host)
		kind := "repository"
		if host != "" {
			kind = "outside"
		}
		repo := map[string]any{"id": id, "name": name, "kind": kind}
		if identityOnly {
			repo["access"] = access
		} else {
			repo["console_access"] = access
			if host != "" {
				repo["host"] = host
			} else {
				repo["claim_auto_scope"] = claimScope
			}
		}
		repositories = append(repositories, repo)
	}
	return repositories, rows.Err()
}

func connectorFleetAgentsSQL(scope string) string {
	// Select the roster before reading presence or calculating per-agent mail counts.
	return `WITH picked AS MATERIALIZED (SELECT a.id,a.name,a.client,a.host,a.repository_id,a.worktree,a.label,a.tone
 FROM Agent a WHERE ` + overviewAgentFilterSQL + scope + ` ORDER BY a.name LIMIT ?) ` +
		overviewAgentIdentitySQL + `COALESCE((SELECT MAX(m.created_ms) FROM Execution se JOIN Message m ON m.sender_execution_id=se.id WHERE se.agent_id=a.id),0),
 (SELECT COUNT(*) FROM Delivery d WHERE d.recipient_agent_id=a.id AND NOT EXISTS (SELECT 1 FROM Ack WHERE Ack.delivery_id=d.id)),
 a.label,a.tone FROM picked a` + overviewLatestExecutionSQL + ` ORDER BY a.name`
}

func (t *transaction) connectorThreadCount(id, visible string, args []any) (int, error) {
	var total int
	if err := t.row("SELECT COUNT(*) FROM Message m WHERE m.thread_id=? AND "+visible, append([]any{id}, args...)...).Scan(&total); err != nil {
		return 0, err
	}
	if total == 0 {
		return 0, fail("not_found", "unknown thread")
	}
	return total, nil
}

func connectorThreadPageSQL(visible string) string {
	// Only the selected rowids reach the byte-budget window. octet_length reads
	// the column sizes without copying subjects and bodies into the window.
	return `WITH candidates AS MATERIALIZED (
 SELECT m.rowid FROM Message m WHERE m.thread_id=? AND ` + visible + ` ORDER BY m.created_ms,m.rowid LIMIT ? OFFSET ?
 ), sized AS (
 SELECT m.rowid,SUM(octet_length(m.subject)+octet_length(m.body)) OVER (ORDER BY m.created_ms,m.rowid) AS bytes
 FROM candidates CROSS JOIN Message m ON m.rowid=candidates.rowid
 ), page AS MATERIALIZED (SELECT rowid FROM sized WHERE bytes<=?) `
}
