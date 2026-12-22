package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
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

type connectorAgentsCursor struct {
	Version int      `json:"v"`
	Scope   [32]byte `json:"s"`
	Live    int      `json:"l"`
	SeenMS  int64    `json:"t"`
	Name    string   `json:"n"`
	ID      string   `json:"i"`
}

// prefixUpperBound returns the smallest string strictly greater than every
// string beginning with prefix in SQLite's BINARY collation. Valid UTF-8
// never contains 0xff, so ok is false only for all-0xff raw byte strings.
func prefixUpperBound(prefix string) (string, bool) {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1]), true
		}
	}
	return "", false
}

// consoleAgents lists readable agents with exact/prefix name, repository and
// state filters applied before keyset cursor paging. It evaluates liveness at
// one as_of clock snapshot using stored deadlines (like fleet) without touching
// Message, Delivery or Claim rows.
func (t *transaction) consoleAgents(r Request) (map[string]any, error) {
	var stateClause string
	var stateArgs []any
	switch r.ConnectorAgentState {
	case "":
	case "live":
		stateClause = " AND live=1"
	case "inactive":
		stateClause = " AND live=0"
	case "lost", "ended", "offline":
		stateClause = " AND state=?"
		stateArgs = []any{r.ConnectorAgentState}
	default:
		return nil, fail("bad_request", "invalid agent state filter")
	}

	rawScope, _ := json.Marshal([]string{
		"ui-agents", t.console.ID, r.RepositoryID, r.Agent, r.ConnectorAgentPrefix, r.ConnectorAgentState,
	})
	cursor := connectorAgentsCursor{Version: 1, Scope: sha256.Sum256(rawScope)}
	if r.Before != "" {
		raw, err := base64.RawURLEncoding.DecodeString(r.Before)
		var decoded connectorAgentsCursor
		if err != nil || json.Unmarshal(raw, &decoded) != nil ||
			decoded.Version != cursor.Version || decoded.Scope != cursor.Scope ||
			(decoded.Live != 0 && decoded.Live != 1) || decoded.SeenMS < 0 ||
			decoded.Name == "" || decoded.ID == "" {
			return nil, fail("bad_request", "invalid agents cursor or changed scope")
		}
		cursor = decoded
	}

	liveArgs := t.connectorLiveArgs()
	asOf := time.UnixMilli(liveArgs[0].(int64)).UTC().Format(time.RFC3339Nano)
	scope, scopeArgs := t.repositoryVisibleSQL("a.repository_id")

	innerWhere := overviewAgentFilterSQL + scope
	args := slices.Concat(liveArgs, scopeArgs)
	if r.RepositoryID != "" {
		innerWhere += " AND a.repository_id=?"
		args = append(args, r.RepositoryID)
	}
	if r.Agent != "" {
		innerWhere += " AND a.name=?"
		args = append(args, r.Agent)
	}
	if r.ConnectorAgentPrefix != "" {
		innerWhere += " AND a.name>=?"
		args = append(args, r.ConnectorAgentPrefix)
		if upper, ok := prefixUpperBound(r.ConnectorAgentPrefix); ok {
			innerWhere += " AND a.name<?"
			args = append(args, upper)
		}
	}

	outerWhere := "1=1" + stateClause
	args = append(args, stateArgs...)
	if r.Before != "" {
		outerWhere += " AND (live<? OR (live=? AND (last_seen_ms<? OR (last_seen_ms=? AND (name>? OR (name=? AND id>?))))))"
		args = append(args, cursor.Live, cursor.Live, cursor.SeenMS, cursor.SeenMS, cursor.Name, cursor.Name, cursor.ID)
	}

	limit := boundedLimit(r.Limit, 50, 100)
	q := `WITH matched AS (SELECT a.id,a.name,a.client,a.host,a.repository_id,a.worktree,COALESCE(e.branch,'') AS branch,COALESCE(e.state,'offline') AS state,COALESCE(e.last_seen_ms,0) AS last_seen_ms,COALESCE(e.hook_seen_ms,0) AS hook_seen_ms,COALESCE(e.watch_seen_ms,0) AS watch_seen_ms,a.label,a.tone,CASE WHEN (` + connectorLiveSQL + `) THEN 1 ELSE 0 END AS live FROM Agent a` + overviewLatestExecutionSQL + ` WHERE ` + innerWhere + `) SELECT id,name,client,host,repository_id,worktree,branch,state,last_seen_ms,hook_seen_ms,watch_seen_ms,label,tone,live FROM matched WHERE ` + outerWhere + ` ORDER BY live DESC,last_seen_ms DESC,name ASC,id ASC LIMIT ?`

	rows, err := t.rows(q, append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	agents := []map[string]any{}
	out := map[string]any{"as_of": asOf}
	for rows.Next() {
		if len(agents) == limit {
			raw, _ := json.Marshal(cursor)
			out["next"] = base64.RawURLEncoding.EncodeToString(raw)
			break
		}
		var id, name, client, host, repo, worktree, branch, state, label, tone string
		var seen, hookSeen, watchSeen int64
		var live int
		rows.Scan(&id, &name, &client, &host, &repo, &worktree, &branch, &state, &seen, &hookSeen, &watchSeen, &label, &tone, &live)
		agent := map[string]any{
			"id":            id,
			"name":          name,
			"client":        client,
			"host":          host,
			"repository_id": repo,
			"worktree":      worktree,
			"branch":        branch,
			"live":          live == 1,
			"state":         state,
			"last_seen":     timestamp(sql.NullInt64{Int64: seen, Valid: seen > 0}),
			"hook_seen":     timestamp(sql.NullInt64{Int64: hookSeen, Valid: hookSeen > 0}),
			"watch_seen":    timestamp(sql.NullInt64{Int64: watchSeen, Valid: watchSeen > 0}),
		}
		putText(agent, "label", label)
		putText(agent, "tone", tone)
		agents = append(agents, agent)
		cursor.Live, cursor.SeenMS, cursor.Name, cursor.ID = live, seen, name, id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["agents"] = agents
	return out, nil
}
