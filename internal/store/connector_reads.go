package store

import (
	"database/sql"
	"slices"
	"strings"
	"time"
)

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

// connectorLiveSQL is whether Execution e holds its lease or is within its recovery window:
// what expireExecutionsSQL would not mark lost. Console reads run no expiry, so state='active'
// alone can be stale. It reads the stored deadlines: it cannot tell that the next expiry would
// first credit a hub stall. Its arguments are connectorLiveArgs.
const connectorLiveSQL = `e.state='active' AND ((e.recovery_deadline IS NOT NULL AND e.recovery_deadline>?) OR
 (e.recovery_deadline IS NULL AND e.boot_epoch=? AND e.deadline_tick_ms>?))`

func (t *transaction) connectorLiveArgs() []any {
	return []any{t.s.clock.Now().UnixMilli(), t.s.epoch, t.s.clock.Tick()}
}

// connectorFleetClaims lists up to limit of a repository's claims that are in force by their
// stored deadlines. A hub stall the next expiry would credit can make it omit a claim that
// expiry would keep. Only the fleet read may use it: for every decision, a claim whose deadline
// has passed still holds until an expiry run revokes it. A release or an operator can end any
// claim sooner.
func (t *transaction) connectorFleetClaims(repo string, limit int) ([]map[string]any, error) {
	live := t.connectorLiveArgs()
	now := live[0] // one wall-clock sample decides both the holder and the claim
	args := slices.Concat([]any{repo}, live, []any{now, limit})
	return t.listClaims(repo, claimsSQL+" AND "+connectorLiveSQL+" AND (c.expires_ms IS NULL OR c.expires_ms>?) ORDER BY c.fence LIMIT ?", args...)
}

// connectorFleetAgentsSQL lists live agents first, then the most recently seen, then by name,
// so that the limit omits the agents that matter least. Agent names are unique. The arguments
// are connectorLiveSQL's, the scope's and the limit.
func connectorFleetAgentsSQL(scope string) string {
	// Select the roster before calculating per-agent mail counts. An agent with no Execution
	// has NULL sort keys, which SQLite orders last here.
	return `WITH picked AS MATERIALIZED (SELECT a.id,a.name,a.client,a.host,a.repository_id,a.worktree,a.label,a.tone,e.id AS latest_execution_id,` + connectorLiveSQL + ` AS live
 FROM Agent a` + overviewLatestExecutionSQL + ` WHERE ` + overviewAgentFilterSQL + scope + ` ORDER BY live DESC,e.last_seen_ms DESC,a.name LIMIT ?) ` +
		overviewAgentIdentitySQL + `COALESCE((SELECT MAX(m.created_ms) FROM Execution se JOIN Message m ON m.sender_execution_id=se.id WHERE se.agent_id=a.id),0),
 (SELECT COUNT(*) FROM Delivery d WHERE d.recipient_agent_id=a.id AND NOT EXISTS (SELECT 1 FROM Ack WHERE Ack.delivery_id=d.id)),
 a.label,a.tone FROM picked a LEFT JOIN Execution e ON e.id=a.latest_execution_id ORDER BY a.live DESC,e.last_seen_ms DESC,a.name`
}

// connectorAgentCountSQL counts the agents a cut roster was taken from; the caller appends the
// same repository scope, so agents the account cannot read are never counted.
const connectorAgentCountSQL = `SELECT COUNT(*) FROM Agent a WHERE ` + overviewAgentFilterSQL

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

// consoleAgents lists the agents that the account may see. It evaluates liveness at one as_of clock
// snapshot using stored deadlines, like fleet, because a console read runs no expiry.
func (t *transaction) consoleAgents(r Request) (map[string]any, error) {
	liveArgs := t.connectorLiveArgs()
	asOf := time.UnixMilli(liveArgs[0].(int64)).UTC().Format(time.RFC3339Nano)
	visible, visibleArgs := t.repositoryVisibleSQL("a.repository_id")
	if r.RepositoryID != "" {
		visible += " AND a.repository_id=?"
		visibleArgs = append(visibleArgs, r.RepositoryID)
	}
	page, next, err := t.agentsPage(r, agentList{
		name: []string{"ui-agents", t.console.ID, r.RepositoryID},
		live: connectorLiveSQL, liveArgs: liveArgs,
		visible: visible, visibleArgs: visibleArgs,
		seen: lastSeenSQL,
	})
	if err != nil {
		return nil, err
	}
	agents := []map[string]any{}
	for _, a := range page {
		agent := map[string]any{
			"id":            a.id,
			"name":          a.name,
			"client":        a.client,
			"host":          a.host,
			"repository_id": a.repo,
			"worktree":      a.worktree,
			"branch":        a.branch,
			"live":          a.live == 1,
			"state":         a.state,
			"last_seen":     timestamp(sql.NullInt64{Int64: a.seen, Valid: a.seen > 0}),
			"hook_seen":     timestamp(sql.NullInt64{Int64: a.hookSeen, Valid: a.hookSeen > 0}),
			"watch_seen":    timestamp(sql.NullInt64{Int64: a.watchSeen, Valid: a.watchSeen > 0}),
		}
		putText(agent, "label", a.label)
		putText(agent, "tone", a.tone)
		agents = append(agents, agent)
	}
	out := map[string]any{"as_of": asOf, "agents": agents}
	if next != "" {
		out["next"] = next
	}
	return out, nil
}
