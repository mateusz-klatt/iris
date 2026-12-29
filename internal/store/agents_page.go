package store

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"slices"
)

// agentList is whose list of agents a page belongs to. The remote connector and the peers tool read
// the same query and differ only in this and in what they show of a row.
type agentList struct {
	// name tells this list from every other one, so that a cursor serves only the list it came from.
	name []string
	// live is the condition on an agent's latest Execution e that makes the agent live.
	live     string
	liveArgs []any
	// visible is the condition on Agent a that keeps the agents the reader may see.
	visible     string
	visibleArgs []any
	// seen is the time that orders the list after live, and the cursor contains it. A list that shows
	// no time has 0 here. It is then in the order of names, and a heartbeat between two pages moves no
	// agent past the cursor.
	seen string
}

// lastSeenSQL is when the hub last heard from the agent's latest Execution e.
const lastSeenSQL = "COALESCE(e.last_seen_ms,0)"

// listedAgent is one row of a page. live is 1 or 0, as the cursor keeps it.
type listedAgent struct {
	wakeLive, expectsWakeReport                                                             bool
	id, name, client, host, repo, repoName, worktree, branch, state, label, tone, execution string
	seen, hookSeen, watchSeen                                                               int64
	live                                                                                    int
}

type agentsCursor struct {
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

// maxAgentIDs is how many agents one request can ask for by ID. The longest page has room for them all.
const maxAgentIDs = 100

// agentsPage lists agents with ID, exact/prefix name and state filters applied before keyset cursor
// paging: live ones first, then the latest time of list.seen, then by name. It touches no Message,
// Delivery or Claim row. next is empty on the last page.
func (t *transaction) agentsPage(r Request, list agentList) (page []listedAgent, next string, err error) {
	where := "1=1"
	var whereArgs []any
	switch r.AgentState {
	case "":
	case "live":
		where = "live=1"
	case "inactive":
		where = "live=0"
	case "lost", "ended", "offline":
		where, whereArgs = "state=?", []any{r.AgentState}
	default:
		return nil, "", fail("bad_request", "invalid agent state filter: use live, inactive, lost, ended or offline")
	}

	if len(r.AgentIDs) > maxAgentIDs {
		return nil, "", fail("bad_request", "ask for at most 100 agents by id")
	}

	// A list that isn't filtered by ID keeps the scope that it had before that filter existed.
	scope, _ := json.Marshal(slices.Concat(list.name, []string{r.Agent, r.AgentPrefix, r.AgentState}, r.AgentIDs))
	cursor := agentsCursor{Version: 1, Scope: sha256.Sum256(scope)}
	if r.Before != "" {
		raw, err := base64.RawURLEncoding.DecodeString(r.Before)
		var decoded agentsCursor
		if err != nil || json.Unmarshal(raw, &decoded) != nil ||
			decoded.Version != cursor.Version || decoded.Scope != cursor.Scope ||
			(decoded.Live != 0 && decoded.Live != 1) || decoded.SeenMS < 0 ||
			decoded.Name == "" || decoded.ID == "" {
			return nil, "", fail("bad_request", "invalid agents cursor or changed scope")
		}
		where += " AND (live<? OR (live=? AND (last_seen_ms<? OR (last_seen_ms=? AND (name>? OR (name=? AND id>?))))))"
		whereArgs = append(whereArgs, decoded.Live, decoded.Live, decoded.SeenMS, decoded.SeenMS, decoded.Name, decoded.Name, decoded.ID)
	}

	matched := overviewAgentFilterSQL + list.visible
	args := slices.Concat(list.liveArgs, list.visibleArgs)
	if r.Agent != "" {
		matched += " AND a.name=?"
		args = append(args, r.Agent)
	}
	if r.AgentPrefix != "" {
		matched += " AND a.name>=?"
		args = append(args, r.AgentPrefix)
		if upper, ok := prefixUpperBound(r.AgentPrefix); ok {
			matched += " AND a.name<?"
			args = append(args, upper)
		}
	}

	if len(r.AgentIDs) > 0 {
		ids, _ := json.Marshal(r.AgentIDs)
		matched += " AND a.id IN (SELECT value FROM json_each(?))"
		args = append(args, string(ids))
	}

	limit := boundedLimit(r.Limit, 50, 100)
	args = append(append(args, whereArgs...), limit+1)
	rows, err := t.rows(`WITH matched AS (SELECT a.id,a.name,a.client,a.host,a.repository_id,COALESCE(p.name,'') AS repository,a.worktree,COALESCE(e.branch,'') AS branch,COALESCE(e.state,'offline') AS state,`+list.seen+` AS last_seen_ms,COALESCE(e.hook_seen_ms,0) AS hook_seen_ms,COALESCE(e.watch_seen_ms,0) AS watch_seen_ms,a.label,a.tone,COALESCE(e.id,'') AS execution,e.recovery_deadline IS NULL AS wake_live,`+expectsSuccessorWakeReport+` AS expects_wake_report,CASE WHEN (`+list.live+`) THEN 1 ELSE 0 END AS live FROM Agent a`+overviewLatestExecutionSQL+` LEFT JOIN Repository p ON p.id=a.repository_id WHERE `+matched+`)
 SELECT id,name,client,host,repository_id,repository,worktree,branch,state,last_seen_ms,hook_seen_ms,watch_seen_ms,label,tone,execution,wake_live,expects_wake_report,live FROM matched WHERE `+where+` ORDER BY live DESC,last_seen_ms DESC,name ASC,id ASC LIMIT ?`, args...)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(page) == limit {
			raw, _ := json.Marshal(cursor)
			next = base64.RawURLEncoding.EncodeToString(raw)
			break
		}
		var a listedAgent
		rows.Scan(&a.id, &a.name, &a.client, &a.host, &a.repo, &a.repoName, &a.worktree, &a.branch, &a.state, &a.seen, &a.hookSeen, &a.watchSeen, &a.label, &a.tone, &a.execution, &a.wakeLive, &a.expectsWakeReport, &a.live)
		page = append(page, a)
		cursor.Live, cursor.SeenMS, cursor.Name, cursor.ID = a.live, a.seen, a.name, a.id
	}
	return page, next, rows.Err()
}

// peersPage is the filtered form of agents and everyAgent, and shows the same fields of a row, so
// neither its order nor its cursor tells when an agent was seen (ADR 004). Unlike agents it leaves
// out the repository's human inbox, which is no peer. Expiry has run in this transaction, so here an
// agent is live exactly when its latest Execution is active.
func (t *transaction) peersPage(r Request) (map[string]any, error) {
	list := agentList{name: []string{"peers by name", r.RepositoryID}, live: "e.state='active'", visible: "a.repository_id=?", visibleArgs: []any{r.RepositoryID}, seen: "0"}
	if r.All {
		list.name = []string{"all peers by name"}
		list.visible, list.visibleArgs = t.scope.sql("a.repository_id", false)
	}
	page, next, err := t.agentsPage(r, list)
	if err != nil {
		return nil, err
	}
	agents := []map[string]any{}
	for _, a := range page {
		agent := map[string]any{"id": a.id, "name": a.name, "client": a.client, "state": a.state}
		if r.All {
			agent["repository_id"], agent["repository"] = a.repo, a.repoName
		} else {
			agent["worktree"], agent["branch"] = a.worktree, a.branch
		}
		t.addPeerWake(agent, a.client, a.state, a.execution, a.hookSeen, a.wakeLive, a.expectsWakeReport)
		agents = append(agents, agent)
	}
	out := map[string]any{"agents": agents}
	if next != "" {
		out["next"] = next
	}
	return out, nil
}
