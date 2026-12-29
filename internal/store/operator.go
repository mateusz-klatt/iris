package store

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

// The operator has a mailbox per repository, but never a live session or lease.
func (t *transaction) human(repo string) (string, error) {
	// A merge preserves the source's mailbox id and may leave it as the only
	// human mailbox here. The first slot remains the destination's address when
	// both repositories already had human mail.
	var agent string
	err := t.row("SELECT id FROM Agent WHERE repository_id=? AND host='operator' AND client='human' AND worktree='' ORDER BY slot,id LIMIT 1", repo).Scan(&agent)
	if err == nil {
		return agent, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	agent = "human_" + repo
	_, err = t.exec("INSERT OR IGNORE INTO Agent(id,name,repository_id,host,client,worktree,slot) VALUES(?,?,?,?,?,?,1)", agent, agent, repo, "operator", "human", "")
	return agent, err
}
func (t *transaction) operatorRepository(r Request) (string, error) {
	// The operator writes from a repository's view, and that is the message's own
	// repository, even when it replies to mail from another one (ADR 004).
	repo := r.RepositoryID
	if repo == "" && r.ReplyTo != "" {
		if err := t.row("SELECT repository_id FROM Message WHERE id=?", r.ReplyTo).Scan(&repo); err != nil {
			return "", missing(err, "unknown reply")
		}
	}
	if repo == "" && len(r.To) > 0 {
		if err := t.row("SELECT repository_id FROM Agent WHERE (name=? OR id=?) AND retired_ms IS NULL", r.To[0], r.To[0]).Scan(&repo); err != nil {
			return "", missing(err, "unknown recipient")
		}
	}
	if repo == "" {
		return "", fail("bad_request", "repository or recipient required")
	}
	return repo, nil
}

func (t *transaction) operatorSender(repo string) (execution, error) {
	// The operator may write from any repository on the hub, but only from one that exists.
	var known int
	if err := t.row("SELECT COUNT(*) FROM Repository WHERE id=? AND "+notResources("id"), repo).Scan(&known); err != nil {
		return execution{}, err
	}
	if known == 0 {
		return execution{}, fail("not_found", "unknown repository")
	}
	agent, err := t.human(repo)
	if err != nil {
		return execution{}, err
	}
	ex := "operator_" + repo
	_, err = t.exec(`INSERT OR IGNORE INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,deadline_tick_ms,state,client_pid,client_pid_start_ms,single_session) VALUES(?,?,?,'operator','human',?,1,'','',?,0,'ended',0,0,0)`, ex, agent, repo, ex, t.s.epoch)
	return execution{ID: ex, AgentID: agent, Repo: repo, Generation: 1}, err
}

// operatorCached searches all preserved operator principals in the request's
// repository. A merge changes where a recipient or reply resolves, but must not
// change the namespace of a send whose response was lost. Retired explicit ids
// can locate their old principal only for this lookup, never for a new send.
func (t *transaction) operatorCached(repo string, r Request) (map[string]any, bool, error) {
	rows, err := t.rows(`SELECT o.request_hash,o.result_json FROM Operation o JOIN Agent a ON a.id=o.principal_agent_id
 WHERE o.key=? AND a.host='operator' AND a.client='human' AND a.worktree=''
 AND (a.repository_id=?
 OR a.repository_id=(SELECT repository_id FROM Agent WHERE id=? AND host='operator' AND client='human' AND worktree='')
 OR a.repository_id=(SELECT e.repository_id FROM Execution e JOIN Agent origin ON origin.id=e.agent_id
 WHERE e.id=? AND origin.host='operator' AND origin.client='human' AND origin.worktree='')) ORDER BY a.id`, r.Key, repo, "human_"+repo, "operator_"+repo)
	if err != nil {
		return nil, false, err
	}
	type savedOperation struct {
		hash   []byte
		result string
	}
	operations := []savedOperation{}
	for rows.Next() {
		var operation savedOperation
		rows.Scan(&operation.hash, &operation.result)
		operations = append(operations, operation)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, false, err
	}
	var result map[string]any
	matches := 0
	raw, _ := json.Marshal(struct {
		Route   string
		Request any
	}{"message", r})
	hash := sha256.Sum256(raw)
	for _, operation := range operations {
		if !bytes.Equal(operation.hash, hash[:]) {
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(operation.result))
		decoder.UseNumber()
		if err = decoder.Decode(&result); err != nil {
			return nil, false, err
		}
		matches++
	}
	if matches > 1 {
		return nil, false, fail("key_reused", "retry key matches multiple preserved operator origins; inspect history before sending with a new key")
	}
	if matches == 1 {
		return result, true, nil
	}
	if len(operations) > 0 {
		return nil, false, fail("key_reused", "retry key was used for a different request in a preserved operator origin")
	}
	return nil, false, nil
}
func (t *transaction) operator(op string, r Request) (map[string]any, error) {
	switch op {
	case "ui_messages":
		r.Source = "operator"
		return t.send(r)
	case "ui_overview":
		if t.connector != nil && r.ConnectorIdentityOnly {
			return t.connectorWhoAmI()
		}
		return t.overviewView(r.Compact)
	case "ui_deliveries":
		return t.deliveries(r)
	case "ui_threads":
		return t.threads(r)
	case "ui_thread":
		return t.thread(r)
	case "ui_revoke":
		var repo string
		if err := t.row("SELECT repository_id FROM Claim WHERE fence=?", r.Fence).Scan(&repo); err != nil {
			return nil, missing(err, "unknown claim")
		}
		if err := t.chargeConnectorWrite("operate", connectorOperateLimit); err != nil {
			return nil, err
		}
		result, err := t.exec("UPDATE Claim SET revoked_ms=? WHERE fence=? AND revoked_ms IS NULL", t.s.clock.Now().UnixMilli(), r.Fence)
		if err != nil {
			return nil, err
		}
		n, _ := result.RowsAffected()
		revoked := n > 0
		out := map[string]any{"fence": r.Fence, "repository_id": repo, "revoked": revoked}
		if !revoked {
			return out, nil
		}
		return out, t.wakeWaiters(repo)
	case "ui_doctor_get":
		// Every host's last report (ADR 007), or one host's when r.Host names it (ADR 053). A host
		// that never reported is not among them, rather than shown as healthy: the console gets those
		// apart.
		rows, err := t.rows(doctorHostsSQL, r.Host, r.Host)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		hosts, unreported := []map[string]any{}, []map[string]any{}
		for rows.Next() {
			var host string
			var raw sql.NullString
			var seen sql.NullInt64
			rows.Scan(&host, &raw, &seen)
			entries := []map[string]any{{}}
			if raw.Valid {
				if entries, err = hostReports(raw.String); err != nil {
					return nil, err
				}
			}
			for _, entry := range entries {
				entry["host"] = host
				if seen.Valid {
					entry["last_seen"] = timestamp(seen)
				}
			}
			if raw.Valid {
				hosts = append(hosts, entries...)
			} else {
				unreported = append(unreported, entries...)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		diagnostics, err := t.hostTokenDiagnostics()
		if err != nil {
			return nil, err
		}
		out := map[string]any{"hosts": hosts, "host_tokens": diagnostics}
		if t.connector == nil {
			out["unreported"] = unreported
		}
		return out, nil
	case "ui_doctor_put":
		for _, c := range r.Clients {
			switch c["status"] {
			case "ok", "not_configured", "needs_human", "silent", "slow":
			default:
				return nil, fail("bad_request", "invalid doctor status")
			}
		}
		// Without clients the list is empty, not null: the console reads it as a list.
		report := map[string]any{"checked_at": r.CheckedAt, "clients": append([]map[string]any{}, r.Clients...)}
		if r.CurrentDamagedEndMarkers != nil {
			report["current_damaged_end_markers"] = *r.CurrentDamagedEndMarkers
		}
		if r.EndMarkerScanIncomplete != nil {
			report["end_marker_scan_incomplete"] = *r.EndMarkerScanIncomplete
		}
		// Only the systems that Iris is released for have a report of their own, so a host keeps
		// four at most, whatever its doctors send.
		if slices.Contains([]string{"darwin", "linux", "windows"}, r.Platform) {
			report["platform"] = r.Platform
		}
		// A doctor from before ADR 007 names no host. Its report goes to "unknown", so it
		// can never replace a real host's.
		host := r.Host
		if host == "" {
			host = "unknown"
		}
		var stored string
		if err := t.row("SELECT COALESCE((SELECT report FROM HostReport WHERE host=?),'{}')", host).Scan(&stored); err != nil {
			return nil, err
		}
		// A report replaces its own system's, and one that names no system, which may be from any. A
		// row that can't be read is replaced whole.
		earlier, _ := hostReports(stored)
		if others := slices.DeleteFunc(earlier, func(other map[string]any) bool {
			return other["platform"] == nil || other["platform"] == report["platform"]
		}); len(others) > 0 {
			report["others"] = others
		}
		raw, err := json.Marshal(report)
		if err != nil {
			return nil, err
		}
		if _, err = t.exec("INSERT INTO HostReport VALUES(?,?) ON CONFLICT(host) DO UPDATE SET report=excluded.report", host, string(raw)); err != nil {
			return nil, err
		}
		return map[string]any{}, t.event("", "", "changed", "")
	case "ui_events":
		var high int64
		err := t.row("SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name='Event'),0)").Scan(&high)
		return map[string]any{"cursor": high, "kind": "changed"}, err
	}
	return nil, fail("not_found", "unknown operator operation")
}

// hostReports are the reports in a row of HostReport, in the order of their platforms. Windows and WSL on
// one computer can share its host name, so a host has one for each of its systems (#987). The row itself
// is the newest and has the others in "others": a hub that knows of a single report reads that one. A
// report without clients has an empty list, because an older hub stored null for it.
func hostReports(raw string) ([]map[string]any, error) {
	row := struct {
		Newest map[string]any   `json:",embed"`
		Others []map[string]any `json:"others"`
	}{Newest: map[string]any{}}
	if err := jsonv2.Unmarshal([]byte(raw), &row); err != nil {
		return nil, err
	}
	reports := append(row.Others, row.Newest)
	for _, report := range reports {
		if report == nil {
			return nil, errors.New("a stored doctor report is null")
		}
		if report["clients"] == nil {
			report["clients"] = []any{}
		}
	}
	slices.SortFunc(reports, func(one, other map[string]any) int {
		return strings.Compare(fmt.Sprint(one["platform"]), fmt.Sprint(other["platform"]))
	})
	return reports, nil
}

// doctorHostsSQL lists every host with a report or with a session that the hub remembers, and when the
// hub last heard from any session there, live or ended: a report says nothing about the time after its
// doctor. A hook moves only hook_seen_ms and a watch only watch_seen_ms. A person's Execution is on no
// computer.
const doctorHostsSQL = `SELECT host,report,(SELECT NULLIF(MAX(MAX(last_seen_ms,hook_seen_ms,watch_seen_ms)),0) FROM Execution WHERE host_id=known.host AND client<>'human')
 FROM (SELECT host,report FROM HostReport UNION ALL SELECT DISTINCT host_id,NULL FROM Execution WHERE client<>'human' AND host_id NOT IN (SELECT host FROM HostReport)) known
 WHERE ?='' OR host=? ORDER BY host`

// overviewAgentsSQL lists the console's agents with their latest Execution and unread mail;
// the caller appends the repository scope. Unread mail is counted once for every recipient from
// the delivery_unacked_recipient partial index maintained by Delivery.acked triggers (#778),
// so historical acknowledged deliveries are never scanned.
// last_sent is the same kind of single grouped read: the newest message this agent sent. The
// silence alert uses that time and hook_seen only. A heartbeat refreshes last_seen and a
// watch monitor refreshes watch_seen; neither is a work signal.
const overviewAgentIdentitySQL = `SELECT a.id,a.name,a.client,a.host,a.repository_id,a.worktree,COALESCE(e.branch,''),COALESCE(e.state,'offline'),COALESCE(e.last_seen_ms,0),COALESCE(e.hook_seen_ms,0),COALESCE(e.watch_seen_ms,0),`
const overviewLatestExecutionSQL = ` LEFT JOIN Execution e ON e.id=(SELECT id FROM Execution WHERE agent_id=a.id ORDER BY rowid DESC LIMIT 1)`
const overviewAgentFilterSQL = `a.client<>'human' AND a.retired_ms IS NULL AND `
const overviewAgentsSQL = overviewAgentIdentitySQL + `COALESCE(sent.last_sent_ms,0),COALESCE(u.n,0),a.label,a.tone FROM Agent a` + overviewLatestExecutionSQL +
	` LEFT JOIN (SELECT se.agent_id agent_id,MAX(m.created_ms) last_sent_ms FROM Message m JOIN Execution se ON se.id=m.sender_execution_id GROUP BY se.agent_id) sent ON sent.agent_id=a.id LEFT JOIN (SELECT recipient_agent_id agent_id,COUNT(*) n FROM Delivery WHERE acked=0 GROUP BY recipient_agent_id) u ON u.agent_id=a.id WHERE ` + overviewAgentFilterSQL

// overviewCompactAgentsSQL returns only active agents and agents with unread mail so the console
// reload skips inactive mailboxes and computes last_sent only for returned rows (#778).
const overviewCompactAgentsSQL = `WITH unread AS (SELECT recipient_agent_id agent_id,COUNT(*) n FROM Delivery WHERE acked=0 GROUP BY recipient_agent_id) ` +
	overviewAgentIdentitySQL +
	`COALESCE((SELECT MAX(m.created_ms) FROM Execution se JOIN Message m ON m.sender_execution_id=se.id WHERE se.agent_id=a.id),0),COALESCE(u.n,0),a.label,a.tone FROM Agent a` +
	overviewLatestExecutionSQL +
	` LEFT JOIN unread u ON u.agent_id=a.id WHERE ` + overviewAgentFilterSQL

const overviewHumanUnreadSQL = `SELECT COUNT(*) FROM Delivery d JOIN Agent a ON a.id=d.recipient_agent_id WHERE a.client='human' AND d.acked=0 AND `

// Members select the roster from live grants. Each admitted agent reads its
// own executions and unread deliveries through their indexes.
const overviewMemberSourceSQL = `ConsoleRepositoryAccess grants CROSS JOIN Agent a ON a.repository_id=grants.repository_id`
const overviewMemberGrantsSQL = `grants.account_id=? AND grants.mode IN ('ro','rw')`
const overviewMemberAgentsSQL = overviewAgentIdentitySQL +
	`COALESCE((SELECT MAX(m.created_ms) FROM Execution se CROSS JOIN Message m ON m.sender_execution_id=se.id WHERE se.agent_id=a.id),0),` +
	`(SELECT COUNT(*) FROM Delivery d WHERE d.recipient_agent_id=a.id AND d.acked=0),a.label,a.tone FROM ` +
	overviewMemberSourceSQL + overviewLatestExecutionSQL + ` WHERE ` + overviewAgentFilterSQL + overviewMemberGrantsSQL
const overviewMemberHumanUnreadSQL = `SELECT COUNT(*) FROM ` + overviewMemberSourceSQL +
	` CROSS JOIN Delivery d ON d.recipient_agent_id=a.id WHERE a.client='human' AND d.acked=0 AND ` + overviewMemberGrantsSQL

func (t *transaction) overviewRepositories(compact bool) ([]map[string]any, error) {
	repos := []map[string]any{}
	byID := map[string]int{}
	accountID := ""
	if t.console != nil {
		accountID = t.console.ID
	}
	repositoryScope, repositoryArgs := t.repositoryVisibleSQL("r.id")
	args := slices.Concat([]any{accountID}, repositoryArgs)
	rows, err := t.rows("SELECT r.id,r.name,r.auto_claim_scope,COALESCE((SELECT mode FROM ConsoleRepositoryAccess WHERE account_id=? AND repository_id=r.id),'') FROM Repository r WHERE "+repositoryScope+" AND "+notResources("r.id")+" ORDER BY r.id", args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, name, scope, access string
		rows.Scan(&id, &name, &scope, &access)
		// The console lists a host's context of sessions outside git apart from the projects
		// (ADR 034, decision 8). A host's context has no claim.auto_scope in force.
		repo := map[string]any{"id": id, "name": name, "kind": "repository", "claim_auto_scope": scope}
		if !compact {
			repo["aliases"] = []string{}
		}
		// This describes the current console controls; each mutation still checks
		// authority in its own transaction. Legacy link sessions have no account.
		if t.console != nil {
			if t.console.Role == "operator" {
				access = "rw"
			}
			repo["console_access"] = access
		}
		byID[id] = len(repos)
		repos = append(repos, repo)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}

	aliasCount := make([]int, len(repos))
	remotePlace := make([]string, len(repos))
	localPlace := make([]string, len(repos))
	aliasScope, aliasArgs := t.repositoryVisibleSQL("repository_id")
	rows, err = t.rows("SELECT repository_id,alias FROM RepositoryAlias WHERE "+aliasScope+" AND "+notResources("repository_id")+" ORDER BY repository_id,alias", aliasArgs...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var repoID, raw string
		rows.Scan(&repoID, &raw)
		i := byID[repoID]
		repo := repos[i]
		cleaned := cleanRepositoryAlias(raw)
		if rest, ok := strings.CutPrefix(cleaned, outsidePrefix); ok {
			repo["kind"] = "outside"
			repo["host"] = rest
			delete(repo, "claim_auto_scope")
		}
		if !compact {
			repo["aliases"] = append(repo["aliases"].([]string), cleaned)
			continue
		}
		aliasCount[i]++
		if remotePlace[i] == "" {
			if rest, ok := strings.CutPrefix(cleaned, "remote:"); ok {
				remotePlace[i] = rest
			}
		}
		if localPlace[i] == "" {
			if rest, ok := strings.CutPrefix(cleaned, "local:"); ok {
				localPlace[i] = rest
			}
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if compact {
		for i, repo := range repos {
			repo["alias_count"] = aliasCount[i]
			if place := cmp.Or(remotePlace[i], localPlace[i]); place != "" {
				repo["place"] = place
			}
		}
	}
	return repos, nil
}

// repoAliases returns one visible repository's aliases for lazy loading in the console (#778).
// Hidden and unknown repositories both return not_found.
func (t *transaction) repoAliases(r Request) (map[string]any, error) {
	if err := t.consoleReadRepository(r.RepositoryID); err != nil {
		return nil, err
	}
	rows, err := t.rows("SELECT alias FROM RepositoryAlias WHERE repository_id=? ORDER BY alias", r.RepositoryID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	aliases := []string{}
	for rows.Next() {
		var a string
		rows.Scan(&a)
		aliases = append(aliases, cleanRepositoryAlias(a))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"repository_id": r.RepositoryID, "aliases": aliases}, nil
}

func (t *transaction) overview() (map[string]any, error) {
	return t.overviewView(false)
}

func (t *transaction) overviewView(compact bool) (map[string]any, error) {
	out := map[string]any{}
	compactView := compact && t.connector == nil
	loadRepositories := func() ([]map[string]any, error) { return t.overviewRepositories(compactView) }
	if t.connector != nil {
		loadRepositories = func() ([]map[string]any, error) { return t.connectorRepositories(out, false) }
	}
	repos, err := loadRepositories()
	if err != nil {
		return nil, err
	}
	agents := []map[string]any{}
	claims := []map[string]any{}
	for _, repo := range repos {
		id := repo["id"].(string)
		var cs []map[string]any
		if t.connector != nil {
			cs, err = t.connectorFleetClaims(id, connectorFleetLimit-len(claims)+1)
		} else {
			cs, err = t.claims(id)
		}
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			c["repository_id"] = id
			claims = append(claims, c)
		}
		if t.connectorTruncated(out, len(claims), connectorFleetLimit) {
			claims = claims[:connectorFleetLimit]
			break
		}
	}
	agentScope, agentArgs := t.repositoryVisibleSQL("a.repository_id")
	query := overviewAgentsSQL + agentScope + " ORDER BY a.name"
	queryArgs := agentArgs
	member := t.console != nil && t.console.Role != "operator"
	switch {
	case t.connector != nil:
		query = connectorFleetAgentsSQL(agentScope)
		queryArgs = slices.Concat(t.connectorLiveArgs(), agentArgs, []any{connectorFleetLimit + 1})
	case member:
		query = overviewMemberAgentsSQL
		if compactView {
			query += ` AND (e.state='active' OR EXISTS(SELECT 1 FROM Delivery d WHERE d.recipient_agent_id=a.id AND d.acked=0))`
		}
		query += " ORDER BY a.name"
	case compactView:
		query = overviewCompactAgentsSQL + agentScope + " AND (e.state='active' OR COALESCE(u.n,0)>0) ORDER BY a.name"
	}
	rows, err := t.rows(query, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer func(rows *queryRows) { _ = rows.Close() }(rows)
	nameLabel := map[string]string{}
	agentsCut := false
	for rows.Next() {
		if agentsCut = t.connectorTruncated(out, len(agents)+1, connectorFleetLimit); agentsCut {
			break
		}
		var id, name, client, host, repo, worktree, branch, state, label, tone string
		var seen, hookSeen, watchSeen, lastSent int64
		var unread int
		rows.Scan(&id, &name, &client, &host, &repo, &worktree, &branch, &state, &seen, &hookSeen, &watchSeen, &lastSent, &unread, &label, &tone)
		agent := map[string]any{
			"id":            id,
			"name":          name,
			"client":        client,
			"host":          host,
			"repository_id": repo,
			"worktree":      worktree,
			"branch":        branch,
			"state":         state,
			"last_seen":     timestamp(sql.NullInt64{Int64: seen, Valid: seen > 0}),
			"hook_seen":     timestamp(sql.NullInt64{Int64: hookSeen, Valid: hookSeen > 0}),
			"watch_seen":    timestamp(sql.NullInt64{Int64: watchSeen, Valid: watchSeen > 0}),
			"last_sent":     timestamp(sql.NullInt64{Int64: lastSent, Valid: lastSent > 0}),
			"unread":        unread,
		}
		putText(agent, "label", label)
		putText(agent, "tone", tone)
		nameLabel[name] = label
		agents = append(agents, agent)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if agentsCut || compactView {
		var total int
		if err = t.row(connectorAgentCountSQL+agentScope, agentArgs...).Scan(&total); err != nil {
			return nil, err
		}
		out["agent_count"] = total
		if compactView {
			out["hidden_agents"] = total - len(agents)
		}
	}
	if compactView && len(claims) > 0 {
		var missing []any
		for _, c := range claims {
			holder := c["holder"].(string)
			if _, ok := nameLabel[holder]; !ok {
				nameLabel[holder] = ""
				missing = append(missing, holder)
			}
		}
		if len(missing) > 0 {
			placeholders := strings.TrimRight(strings.Repeat("?,", len(missing)), ",")
			lRows, err := t.rows("SELECT a.name,a.label FROM Agent a WHERE a.retired_ms IS NULL AND a.label<>'' AND a.name IN ("+placeholders+") AND "+agentScope, append(missing, agentArgs...)...)
			if err != nil {
				return nil, err
			}
			for lRows.Next() {
				var name, label string
				lRows.Scan(&name, &label)
				nameLabel[name] = label
			}
			err = lRows.Err()
			_ = lRows.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	for _, c := range claims {
		// Global claim fence counters reveal claim volume in hidden repositories.
		// Only operators (and operator connectors with iris.operate) keep them, for revoking claims.
		if t.hideClaimFence() {
			delete(c, "fence")
		}
		if label := nameLabel[c["holder"].(string)]; label != "" {
			c["holder_label"] = label
		}
	}
	var unread int
	humanUnreadSQL := overviewHumanUnreadSQL + agentScope
	if member {
		humanUnreadSQL = overviewMemberHumanUnreadSQL
	}
	if err = t.row(humanUnreadSQL, agentArgs...).Scan(&unread); err != nil {
		return nil, err
	}
	out["repositories"], out["agents"], out["claims"], out["human_unread"] = repos, agents, claims, unread
	if t.connector == nil && (t.console == nil || t.console.Role == "operator") {
		if out["resources"], err = t.listResources("", true); err != nil {
			return nil, err
		}
	}
	// The person's newest unread mail. A cross-repository envelope keeps the
	// sender's hub name and omits the label and tone (ADR 044).
	humanScope, humanArgs := t.repositoryVisibleSQL("human.repository_id")
	mail, err := t.newestPersonMail(humanScope, humanArgs)
	if err != nil {
		return nil, err
	}
	if mail != nil {
		out["newest_mail"] = mail
	}
	// Recent visible messages, sender identity and tone only. The watch frame
	// says that something arrived; this list says who, without the body.
	recentLimit := recentVisibleMailLimit
	if t.connector != nil {
		recentLimit++
	}
	recent, err := t.recentVisibleMail(recentLimit)
	if err != nil {
		return nil, err
	}
	if t.connectorTruncated(out, len(recent), recentVisibleMailLimit) {
		recent = recent[:recentVisibleMailLimit]
	}
	// A message's row number also counts the mail between two rows that the caller may not see. Only
	// an operator keeps it, for a page still open from before visible_mail (ADR 048).
	if t.connector != nil || (t.console != nil && t.console.Role != "operator") {
		for _, mail := range recent {
			delete(mail, "seq")
		}
	}
	if len(recent) > 0 {
		out["recent_mail"] = recent
	}
	// The account's own count of arrivals, which its watch sends too. What it rose by since the last
	// overview is how many of the first messages above are new.
	if t.console != nil && t.connector == nil {
		var visible int64
		if err = t.row("SELECT visible_mail FROM ConsoleRevision WHERE account_id=?", t.console.ID).Scan(&visible); err != nil {
			return nil, err
		}
		out["visible_mail"] = visible
		// An older hub leaves this out, so it also tells the console that there is a list of votes.
		if out["open_votes"], err = t.openVotes(); err != nil {
			return nil, err
		}
	}
	byID := map[string]map[string]any{}
	for _, mail := range recent {
		byID[mail["id"].(string)] = mail
	}
	if err = t.markPeople(byID); err != nil {
		return nil, err
	}
	return out, t.overviewToYou(out)
}

// recentVisibleMailLimit is how many newest visible messages an overview
// carries. A burst larger than this between two refetches keeps only the newest.
const recentVisibleMailLimit = 32

const recentOperatorWindowSQL = `SELECT id,rowid AS seq FROM Message ORDER BY rowid DESC LIMIT ?`

// Each granted repository supplies at most one window from its arrival index.
// The newest N distinct messages of the union must occur in those windows.
const recentMemberWindowSQL = `SELECT DISTINCT json_extract(repo_window.value,'$[0]') AS id,json_extract(repo_window.value,'$[1]') AS seq
 FROM ConsoleRepositoryAccess grants
 CROSS JOIN json_each((
  SELECT json_group_array(json_array(message_id,arrival_seq))
  FROM (SELECT recent_scope.message_id,recent_scope.arrival_seq FROM MessageScope recent_scope
   WHERE recent_scope.repository_id=grants.repository_id ORDER BY recent_scope.arrival_seq DESC LIMIT ?)
 )) repo_window
 WHERE grants.account_id=? AND grants.mode IN ('ro','rw')
 ORDER BY seq DESC LIMIT ?`

// Pick the newest visible IDs before fetching their senders. An operator keeps
// the rowid in the response. A member's sequence is only used to order the
// window. The human mailbox's ID is omitted because it has no tone key.
func recentVisibleMailQuery(senderScope, window string) string {
	return `SELECT m.id,m.thread_id,chosen.seq,` + mailAgentLabel + `,CASE WHEN a.client<>'human' AND ` + senderScope + ` THEN a.id ELSE '' END,CASE WHEN ` + senderScope + ` THEN a.label ELSE '' END,CASE WHEN ` + senderScope + ` THEN a.tone ELSE '' END FROM (` + window + `) chosen CROSS JOIN Message m ON m.id=chosen.id CROSS JOIN Execution e ON e.id=m.sender_execution_id CROSS JOIN Agent a ON a.id=e.agent_id`
}

func (t *transaction) recentVisibleMail(limit int) ([]map[string]any, error) {
	senderScope, senderArgs := t.repositoryVisibleSQL("a.repository_id")
	window, windowArgs := recentOperatorWindowSQL, []any{limit}
	if t.console != nil && t.console.Role != "operator" {
		window, windowArgs = recentMemberWindowSQL, []any{limit, t.console.ID, limit}
	}
	args := slices.Concat(senderArgs, senderArgs, senderArgs, windowArgs)
	rows, err := t.rows(recentVisibleMailQuery(senderScope, window), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []map[string]any
	for rows.Next() {
		var id, threadID, sender, senderID, label, tone string
		var seq int64
		rows.Scan(&id, &threadID, &seq, &sender, &senderID, &label, &tone)
		mail := map[string]any{"id": id, "thread_id": threadID, "seq": seq, "sender": sender}
		putText(mail, "sender_id", senderID)
		putText(mail, "label", label)
		putText(mail, "tone", tone)
		out = append(out, mail)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b map[string]any) int {
		return cmp.Compare(b["seq"].(int64), a["seq"].(int64))
	})
	return out, nil
}

// newestPersonMailSQL is one unacked delivery to a human agent in a repository
// the account may read. The caller appends that scope, then the order and limit.
// The newest is the last stored, as in newestToYouSQL: the clock can step back,
// and the console compares the two message IDs. CROSS JOIN makes SQLite start at the
// people's mailboxes and read only their mail. Left to choose, it read every delivery
// of the hub (#778).
const newestPersonMailSQL = `SELECT m.id,m.thread_id,` + mailAgentLabel + `,CASE WHEN a.repository_id=human.repository_id THEN a.label ELSE '' END,CASE WHEN a.repository_id=human.repository_id THEN a.tone ELSE '' END FROM Agent human CROSS JOIN Delivery d ON d.recipient_agent_id=human.id CROSS JOIN Message m ON m.id=d.message_id CROSS JOIN Execution e ON e.id=m.sender_execution_id CROSS JOIN Agent a ON a.id=e.agent_id WHERE human.client='human' AND NOT EXISTS (SELECT 1 FROM Ack WHERE Ack.delivery_id=d.id) AND `

func (t *transaction) newestPersonMail(scope string, args []any) (map[string]any, error) {
	var id, threadID, sender, label, tone string
	err := t.row(newestPersonMailSQL+scope+" ORDER BY m.rowid DESC, d.rowid DESC LIMIT 1", args...).Scan(&id, &threadID, &sender, &label, &tone)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	mail := map[string]any{"id": id, "thread_id": threadID, "sender": sender}
	putText(mail, "label", label)
	putText(mail, "tone", tone)
	return mail, nil
}

// visibleIn is the condition for a message, under alias, to show in repository repo
// (ADR 004): its sender's repository is repo, or one of its recipients is in repo.
// After A→B and then B→C, C's view shows B→C only. The caller has already
// selected the sending repository.
func visibleIn(alias, repo string) (string, []any) {
	return "(" + alias + ".repository_id=? OR EXISTS (SELECT 1 FROM Delivery dv JOIN Agent av ON av.id=dv.recipient_agent_id WHERE dv.message_id=" + alias + ".id AND av.repository_id=?))", []any{repo, repo}
}

type threadRelevanceCursor struct {
	Version int      `json:"v"`
	Scope   [32]byte `json:"s"`
	Score   float64  `json:"r"`
	At      int64    `json:"a"`
	ID      string   `json:"i"`
}

func (t *transaction) threads(r Request) (map[string]any, error) {
	if r.Sort != "" && r.Sort != "newest" && r.Sort != "relevance" {
		return nil, fail("bad_request", "invalid thread sort")
	}
	// FTS5's BM25 uses corpus-wide statistics, even when SQL filters its results.
	canRank := t.console == nil || t.console.Role == "operator"
	if !canRank {
		r.Sort = "newest"
	}
	if err := t.validateConsoleThreadFilters(r); err != nil {
		return nil, err
	}
	if (r.ToYou || r.Unread) && t.console == nil {
		return nil, fail("forbidden", "a console account session is required")
	}
	humanScope, humanArgs := t.repositoryVisibleSQL("a.repository_id")
	match := literalMatch(r.Q)
	limit := boundedLimit(r.Limit, 50, 100)
	var out []map[string]any
	var nextCursor string
	if r.Sort == "relevance" && match != "" {
		var err error
		visible, visibleArgs := t.visibleIn("m", r.RepositoryID)
		out, nextCursor, err = t.threadsByRelevance(r, match, visible, visibleArgs, limit)
		if err != nil {
			return nil, err
		}
	} else {
		source, args := t.scopedMessageFrom("m", r.RepositoryID)
		q := `SELECT m.thread_id,COUNT(*),MAX(m.created_ms) FROM ` + source + ` WHERE 1=1`
		if match != "" {
			search, searchArgs := t.consoleMatchIn("ms", r.RepositoryID)
			q += " AND m.thread_id IN (SELECT ms.thread_id FROM Message ms WHERE ms.rowid IN (SELECT rowid FROM MessageSearch WHERE MessageSearch MATCH ?) AND " + search + ")"
			args = append(append(args, match), searchArgs...)
		}
		if r.Agent != "" {
			participant, participantArgs := t.consoleThreadParticipant(r.RepositoryID, r.Agent)
			q += " AND " + participant
			args = append(args, participantArgs...)
		}
		if r.ToYou {
			q += threadsToYouSQL
			args = append(args, t.console.ID, r.RepositoryID, r.RepositoryID)
		}
		if r.Unread {
			unread, unreadArgs := t.threadsUnreadSQL(r)
			q += unread
			args = append(args, unreadArgs...)
		}
		q += " GROUP BY m.thread_id"
		if r.Before != "" {
			// A thread cursor continues after that thread in the list's own order: by its last
			// message visible in this view, then by thread id, so threads that share the
			// cursor's millisecond are neither skipped nor repeated (gap review A15). A cursor
			// that names no thread is a millisecond timestamp, as before.
			cursorSource, cursorArgs := t.scopedMessageFrom("mc", r.RepositoryID, r.Before)
			cursor := " FROM " + cursorSource + " WHERE mc.thread_id=?"
			at := "COALESCE((SELECT MAX(mc.created_ms)" + cursor + "),CAST(? AS INTEGER))"
			q += " HAVING MAX(m.created_ms)<" + at + " OR (MAX(m.created_ms)=" + at + " AND m.thread_id<? AND EXISTS(SELECT 1" + cursor + "))"
			for range 2 {
				args = append(append(args, cursorArgs...), r.Before, r.Before)
			}
			args = append(args, r.Before)
			args = append(append(args, cursorArgs...), r.Before)
		}
		// One more than the page is read, to tell whether another page follows.
		q += " ORDER BY MAX(m.created_ms) DESC,m.thread_id DESC LIMIT ?"
		args = append(args, limit+1)
		rows, err := t.rows(q, args...)
		if err != nil {
			return nil, matchError(err)
		}
		defer func(rows *queryRows) { _ = rows.Close() }(rows)
		out = []map[string]any{}
		for rows.Next() {
			var id string
			var count, at int64
			rows.Scan(&id, &count, &at)
			out = append(out, map[string]any{"id": id, "count": count, "last_at": timestamp(sql.NullInt64{Int64: at, Valid: true}), "unread": int64(0)})
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, matchError(err)
		}
		if len(out) > limit {
			out = out[:limit]
			nextCursor = out[limit-1]["id"].(string)
		}
	}
	page := map[string]any{}
	if nextCursor != "" {
		page["next"] = nextCursor
	}
	page["threads"] = out
	if len(out) > 0 {
		// Unread counts this view's human inbox only for the selected page: in a thread
		// that crosses repositories, another repository's unread mail is not this view's
		// to clear.
		marks := strings.Repeat(",?", len(out))[1:]
		ids := make([]string, 0, len(out))
		byID := make(map[string]map[string]any, len(out))
		for _, th := range out {
			id := th["id"].(string)
			ids = append(ids, id)
			byID[id] = th
		}
		unreadSource, unreadArgs := t.scopedMessageFrom("m", r.RepositoryID, ids...)
		for _, id := range ids {
			unreadArgs = append(unreadArgs, id)
		}
		unreadArgs = append(unreadArgs, r.RepositoryID, r.RepositoryID)
		unreadArgs = append(unreadArgs, humanArgs...)
		rows, err := t.rows(`SELECT m.thread_id,COUNT(*) FROM `+unreadSource+` JOIN Delivery d ON d.message_id=m.id JOIN Agent a ON a.id=d.recipient_agent_id WHERE m.thread_id IN (`+marks+`) AND a.client='human' AND (?='' OR a.repository_id=?) AND NOT EXISTS (SELECT 1 FROM Ack WHERE Ack.delivery_id=d.id) AND `+humanScope+` GROUP BY m.thread_id`, unreadArgs...)
		if err != nil {
			return nil, err
		}
		defer func(rows *queryRows) { _ = rows.Close() }(rows)
		for rows.Next() {
			var id string
			var unread int64
			rows.Scan(&id, &unread)
			byID[id]["unread"] = unread
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		if match != "" {
			if err = t.threadMatches(byID, match, r.RepositoryID, canRank); err != nil {
				return nil, err
			}
		}
	}
	recipientScope, recipientArgs := t.repositoryVisibleSQL("ar.repository_id")
	for _, th := range out {
		id := th["id"].(string)
		from, fromArgs := t.scopedMessageFrom("m", r.RepositoryID, id)
		var subject, origin, sender, accountID, username, displayName, correspondence, connector string
		// A thread is titled by its earliest message visible here, because its first message
		// may belong to another repository's view, or have been removed by forget. The message can
		// be visible because of its recipients alone, and then its repository is not named.
		originScope, originArgs := t.repositoryVisibleSQL("m.repository_id")
		if err := t.row(`SELECT m.subject,CASE WHEN `+originScope+` THEN m.repository_id ELSE '' END,`+mailAgentLabel+`,COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'')
 FROM `+from+` JOIN Execution e ON e.id=m.sender_execution_id JOIN Agent a ON a.id=e.agent_id
 WHERE m.thread_id=? ORDER BY m.created_ms,m.rowid LIMIT 1`, append(append(originArgs, fromArgs...), id)...).
			Scan(&subject, &origin, &sender, &accountID, &username, &displayName, &correspondence, &connector); err != nil {
			return nil, err
		}
		th["subject"] = subject
		th["sender"] = sender
		messageAttribution(accountID, username, displayName, correspondence, connector, th)
		names := []string{}
		participantLabels := map[string]string{}
		// Participants of the messages visible here only, not of the whole thread.
		// The label is the Agent's current one, and only when this account may read that Agent's repository.
		labelScope, labelArgs := t.repositoryVisibleSQL("a.repository_id")
		participantArgs := append([]any{}, labelArgs...)
		participantArgs = append(append(participantArgs, fromArgs...), id)
		participantArgs = append(append(participantArgs, fromArgs...), id)
		participantArgs = append(participantArgs, recipientArgs...)
		rows, err := t.rows(`SELECT DISTINCT `+mailAgentLabel+`,CASE WHEN `+labelScope+` THEN a.label ELSE '' END FROM Agent a WHERE a.id IN (SELECT e.agent_id FROM `+from+` JOIN Execution e ON e.id=m.sender_execution_id WHERE m.thread_id=? UNION SELECT d.recipient_agent_id FROM `+from+` JOIN Delivery d ON d.message_id=m.id JOIN Agent ar ON ar.id=d.recipient_agent_id WHERE m.thread_id=? AND `+recipientScope+`) ORDER BY 1,a.label,a.id LIMIT ?`, append(participantArgs, t.connectorListLimit(connectorThreadPeopleLimit))...)
		if err != nil {
			return nil, err
		}
		defer func(rows *queryRows) { _ = rows.Close() }(rows)
		for rows.Next() {
			if t.connectorTruncated(th, len(names)+1, connectorThreadPeopleLimit) {
				break
			}
			var name, label string
			rows.Scan(&name, &label)
			names = append(names, name)
			if label != "" {
				participantLabels[name] = label
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		th["participants"] = names
		if len(participantLabels) > 0 {
			th["participant_labels"] = participantLabels
		}
		if err = t.threadAuthors(th, r.RepositoryID); err != nil {
			return nil, err
		}
		if t.connector == nil {
			putText(th, "repository_id", origin)
			if err = t.threadLastMessage(th, r.RepositoryID); err != nil {
				return nil, err
			}
		}
	}
	return page, t.markThreadPeople(out, r)
}

// threadLastMessage adds who wrote the thread's last message among those visible here. It is the one
// whose time the row gives as last_at.
func (t *transaction) threadLastMessage(thread map[string]any, repo string) error {
	id := thread["id"].(string)
	from, fromArgs := t.scopedMessageFrom("m", repo, id)
	labels, args := t.repositoryVisibleSQL("a.repository_id")
	var sender, label, accountID, username, displayName, correspondence, connector string
	if err := t.row(`SELECT `+mailAgentLabel+`,CASE WHEN `+labels+` THEN a.label ELSE '' END,COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'')
 FROM `+from+` JOIN Execution e ON e.id=m.sender_execution_id JOIN Agent a ON a.id=e.agent_id
 WHERE m.thread_id=? ORDER BY m.created_ms DESC,m.rowid DESC LIMIT 1`, append(append(args, fromArgs...), id)...).
		Scan(&sender, &label, &accountID, &username, &displayName, &correspondence, &connector); err != nil {
		return err
	}
	last := map[string]any{"sender": sender}
	putText(last, "label", label)
	messageAttribution(accountID, username, displayName, correspondence, connector, last)
	thread["last_message"] = last
	return nil
}

func (t *transaction) threadsByRelevance(r Request, match, visible string, visibleArgs []any, limit int) ([]map[string]any, string, error) {
	accountID := ""
	if t.console != nil {
		accountID = t.console.ID
	}
	scope := []string{"ui-threads-relevance", accountID, r.RepositoryID, r.Agent, r.Q}
	if r.ToYou {
		scope = append(scope, "to-you")
	}
	if r.Unread {
		scope = append(scope, "unread")
	}
	rawScope, _ := json.Marshal(scope)
	cursor := threadRelevanceCursor{Version: 1, Scope: sha256.Sum256(rawScope)}
	if r.Before != "" {
		raw, err := base64.RawURLEncoding.DecodeString(r.Before)
		var decoded threadRelevanceCursor
		if err != nil || json.Unmarshal(raw, &decoded) != nil || decoded.Version != cursor.Version || decoded.Scope != cursor.Scope || decoded.ID == "" {
			return nil, "", fail("bad_request", "invalid thread search cursor or changed scope")
		}
		cursor = decoded
	}

	search, searchArgs := t.consoleMatchIn("ms", r.RepositoryID)
	q := `WITH scored AS MATERIALIZED (SELECT ms.thread_id,bm25(MessageSearch,2.0,1.0) AS score FROM MessageSearch JOIN Message ms ON ms.rowid=MessageSearch.rowid WHERE MessageSearch MATCH ? AND ` + search + `),` +
		` matched AS (SELECT thread_id,MIN(score) AS score FROM scored GROUP BY thread_id)` +
		` SELECT m.thread_id,COUNT(*),MAX(m.created_ms),matched.score FROM Message m JOIN matched ON matched.thread_id=m.thread_id WHERE ` + visible
	args := append(append([]any{match}, searchArgs...), visibleArgs...)
	if r.Agent != "" {
		participant, participantArgs := t.consoleThreadParticipant(r.RepositoryID, r.Agent)
		q += " AND " + participant
		args = append(args, participantArgs...)
	}
	if r.ToYou {
		q += threadsToYouSQL
		args = append(args, t.console.ID, r.RepositoryID, r.RepositoryID)
	}
	if r.Unread {
		unread, unreadArgs := t.threadsUnreadSQL(r)
		q += unread
		args = append(args, unreadArgs...)
	}
	q += " GROUP BY m.thread_id,matched.score"
	if r.Before != "" {
		q += " HAVING matched.score>? OR (matched.score=? AND (MAX(m.created_ms)<? OR (MAX(m.created_ms)=? AND m.thread_id<?)))"
		args = append(args, cursor.Score, cursor.Score, cursor.At, cursor.At, cursor.ID)
	}
	q += " ORDER BY matched.score ASC,MAX(m.created_ms) DESC,m.thread_id DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := t.rows(q, args...)
	if err != nil {
		return nil, "", matchError(err)
	}
	defer func() { _ = rows.Close() }()

	out := []map[string]any{}
	nextCursor := ""
	for rows.Next() {
		if len(out) == limit {
			raw, _ := json.Marshal(cursor)
			nextCursor = base64.RawURLEncoding.EncodeToString(raw)
			break
		}
		var id string
		var count, at int64
		var score float64
		rows.Scan(&id, &count, &at, &score)
		out = append(out, map[string]any{"id": id, "count": count, "last_at": timestamp(sql.NullInt64{Int64: at, Valid: true}), "unread": int64(0)})
		cursor.Score, cursor.At, cursor.ID = score, at, id
	}
	if err := rows.Err(); err != nil {
		return nil, "", matchError(err)
	}
	return out, nextCursor, nil
}

// threadHit is a message that a search found in a thread.
type threadHit struct {
	message, created int64
	score            float64
	id               string
}

// before is whether h stands for its thread rather than other: the better rank, then the newer
// message, then the ID.
func (h threadHit) before(other threadHit) bool {
	return cmp.Or(cmp.Compare(h.score, other.score), cmp.Compare(other.created, h.created), cmp.Compare(other.id, h.id)) < 0
}

const threadHitsFrom = ` FROM MessageSearch CROSS JOIN Message ms ON ms.rowid=MessageSearch.rowid`

// threadHitsSQL reads the hits in the threads of a page. It must not become one search for each
// thread (#989): one that starts at the hits reads all of them for each row of the page, and one that
// starts at a thread's messages ranks the word again for each message, which took over a second for a
// long thread. CROSS JOIN keeps SQLite from choosing the second.
func threadHitsSQL(score, visible string) string {
	return `SELECT ms.thread_id,ms.rowid,ms.created_ms,ms.id,` + score + threadHitsFrom +
		` WHERE MessageSearch MATCH ? AND ms.thread_id IN (SELECT value FROM json_each(?)) AND ` + visible
}

// threadExcerptsSQL goes over the hits once more and makes the excerpts of the chosen messages. The
// plus keeps SQLite from looking up each message by itself. With several words, every such lookup
// would first search the whole index for a message that has all of them.
const threadExcerptsSQL = `SELECT ms.thread_id,ms.id,` + mailAgentLabel + `,ms.created_ms,snippet(MessageSearch,-1,'','','…',16),COALESCE(ms.sender_account_id,''),COALESCE(ms.sender_username,''),COALESCE(ms.sender_display_name,''),COALESCE(ms.sender_correspondence_locale,''),COALESCE(ms.sender_connector,'')` +
	threadHitsFrom + ` JOIN Execution e ON e.id=ms.sender_execution_id JOIN Agent a ON a.id=e.agent_id` +
	` WHERE MessageSearch MATCH ? AND +MessageSearch.rowid IN (SELECT value FROM json_each(?))`

// threadMatches adds to each thread, by its id, the best message for match that is visible here. It
// keeps one hit for each thread while it reads them, because a common word has thousands.
func (t *transaction) threadMatches(threads map[string]map[string]any, match, repo string, canRank bool) error {
	visible, visibleArgs := t.consoleMatchIn("ms", repo)
	score := "0"
	if canRank {
		score = "bm25(MessageSearch,2.0,1.0)"
	}
	ids, _ := json.Marshal(slices.Collect(maps.Keys(threads)))
	rows, err := t.rows(threadHitsSQL(score, visible), append([]any{match, string(ids)}, visibleArgs...)...)
	if err != nil {
		return matchError(err)
	}
	best := map[string]threadHit{}
	for rows.Next() {
		var threadID string
		var hit threadHit
		rows.Scan(&threadID, &hit.message, &hit.created, &hit.id, &hit.score)
		if known, found := best[threadID]; !found || hit.before(known) {
			best[threadID] = hit
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return matchError(err)
	}
	var chosen []int64
	for _, hit := range best {
		chosen = append(chosen, hit.message)
	}
	messages, _ := json.Marshal(chosen)
	rows, err = t.rows(threadExcerptsSQL, match, string(messages))
	if err != nil {
		return matchError(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var threadID, messageID, sender, snippet, accountID, username, displayName, correspondence, connector string
		var created int64
		rows.Scan(&threadID, &messageID, &sender, &created, &snippet, &accountID, &username, &displayName, &correspondence, &connector)
		if len(snippet) > consoleMessageSnippetLimit {
			const ellipsis = "…"
			snippet = snippet[:runeStart(snippet, consoleMessageSnippetLimit-len(ellipsis))] + ellipsis
		}
		hit := map[string]any{
			"message_id": messageID,
			"sender":     sender,
			"created_at": timestamp(sql.NullInt64{Int64: created, Valid: true}),
			"snippet":    snippet,
		}
		messageAttribution(accountID, username, displayName, correspondence, connector, hit)
		threads[threadID]["match"] = hit
	}
	return matchError(rows.Err())
}
func (t *transaction) thread(r Request) (map[string]any, error) {
	id := r.Key
	source, sourceArgs := t.scopedMessageFrom("m", r.RepositoryID, id)
	originScope, originArgs := t.repositoryVisibleSQL("m.repository_id")
	senderScope, senderArgs := t.repositoryVisibleSQL("a.repository_id")
	messageArgs := append(append([]any{}, senderArgs...), senderArgs...)
	messageArgs = append(messageArgs, originArgs...)
	filter := " WHERE m.thread_id=?"
	prefix := ""
	out := map[string]any{"id": id}
	offset := max(r.ConnectorThreadOffset, 0)
	if t.connector != nil {
		total, err := t.connectorThreadCount(id, source, sourceArgs)
		if err != nil {
			return nil, err
		}
		out["message_count"] = total
		prefix = connectorThreadPageSQL(source)
		pageArgs := append(sourceArgs, id, connectorThreadMessages, offset, connectorThreadBytes)
		messageArgs = append(pageArgs, messageArgs...)
		// CROSS JOIN keeps the page as the outer loop, so only its rowids fetch bodies.
		source = "page CROSS JOIN Message m ON m.rowid=page.rowid"
		filter = ""
	} else {
		messageArgs = append(append(messageArgs, sourceArgs...), id)
	}
	rows, err := t.rows(prefix+`SELECT m.id,`+mailAgentLabel+`,CASE WHEN `+senderScope+` THEN `+mailAddress+` ELSE '' END,CASE WHEN `+senderScope+` THEN a.label ELSE '' END,m.subject,m.body,m.created_ms,m.reply_to,CASE WHEN `+originScope+` THEN m.repository_id ELSE '' END,COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,''),m.rowid FROM `+source+` JOIN Execution e ON e.id=m.sender_execution_id JOIN Agent a ON a.id=e.agent_id`+filter+` ORDER BY m.created_ms,m.rowid`, messageArgs...)
	if err != nil {
		return nil, err
	}
	defer func(rows *queryRows) { _ = rows.Close() }(rows)
	messages := []map[string]any{}
	// Display order follows the hub clock. The acknowledgement watermark follows
	// insertion order, so a clock step back cannot hide a visible row behind an
	// earlier one.
	var highWaterRowID int64
	var highWaterID string
	for rows.Next() {
		var mid, sender, senderID, senderLabel, subject, body, repo, accountID, username, displayName, correspondence, connector string
		var at, rowID int64
		var reply sql.NullString
		rows.Scan(&mid, &sender, &senderID, &senderLabel, &subject, &body, &at, &reply, &repo, &accountID, &username, &displayName, &correspondence, &connector, &rowID)
		if rowID > highWaterRowID {
			highWaterRowID = rowID
			highWaterID = mid
		}
		// The sender's repository, so a thread that crosses repositories shows where each message came from.
		message := map[string]any{"id": mid, "thread_id": id, "sender": sender, "subject": subject, "body": body, "created_at": timestamp(sql.NullInt64{Int64: at, Valid: true}), "reply_to": reply.String}
		putText(message, "sender_label", senderLabel)
		if t.connector == nil {
			// Where a member's console sends a reply. An assistant's page keeps its room for the text.
			putText(message, "sender_id", senderID)
		}
		if repo != "" {
			message["repository_id"] = repo
			if sender == "human" {
				message["reply_address"] = "human:" + repo
			}
		}
		messageAttribution(accountID, username, displayName, correspondence, connector, message)
		messages = append(messages, message)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if t.connector != nil {
		if end := offset + len(messages); end < out["message_count"].(int) {
			out["next_offset"] = end
		}
	} else if len(messages) == 0 {
		return nil, fail("not_found", "unknown thread")
	} else {
		out["high_water_message_id"] = highWaterID
	}
	recipientScope, recipientArgs := t.recipientVisibleSQL()
	for _, m := range messages {
		recipients := []map[string]any{}
		recipientLabelScope, recipientLabelArgs := t.repositoryVisibleSQL("a.repository_id")
		recipientQueryArgs := append([]any{}, recipientLabelArgs...)
		recipientQueryArgs = append(recipientQueryArgs, m["id"])
		recipientQueryArgs = append(recipientQueryArgs, recipientArgs...)
		// Sends already limit a message to 100 recipients, so this is a complete list.
		rows, err = t.rows(`SELECT `+mailAgentLabel+`,`+mailAddress+`,CASE WHEN `+recipientLabelScope+` THEN a.label ELSE '' END,d.state,`+duplicateOfLabel+` FROM DeliveryState d JOIN Agent a ON a.id=d.recipient_agent_id JOIN Agent r ON r.id=d.reader_agent_id WHERE d.message_id=? AND `+recipientScope+` ORDER BY a.name`, recipientQueryArgs...)
		if err != nil {
			return nil, err
		}
		defer func(rows *queryRows) { _ = rows.Close() }(rows)
		for rows.Next() {
			var name, address, label, state, duplicateOf string
			rows.Scan(&name, &address, &label, &state, &duplicateOf)
			recipient := map[string]any{"name": name, "state": state}
			if t.connector == nil {
				putText(recipient, "id", address)
			}
			putText(recipient, "label", label)
			putText(recipient, "duplicate_of", duplicateOf)
			recipients = append(recipients, recipient)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		m["recipients"] = recipients
	}
	out["messages"] = messages
	byID := map[string]map[string]any{}
	for _, m := range messages {
		byID[m["id"].(string)] = m
	}
	visible, args := t.visibleIn("m", r.RepositoryID)
	if err = t.showVote(out, id, visible, args); err != nil {
		return nil, err
	}
	return out, t.markPeople(byID)
}

const readBatchSize = 200

// readThread releases the writer between batches, and a writer that already waits goes
// before the next one. A console action records acceptance once, with the first commit
// (even for an already read thread), so it can stand for a call that stops later. Each
// batch publishes its own changes, so no final transaction is needed.
func (s *Store) readThread(ctx context.Context, r Request) (map[string]any, error) {
	principal, authorized := ctx.Value(authorizationKey{}).(Principal)
	var total int
	cursor := readCursor{created: math.MinInt64}
	var lastCreated sql.NullInt64
	for {
		err := s.transact(ctx, func(t *transaction) error {
			if authorized {
				if err := t.authorize(principal, "ui_read", r); err != nil {
					return err
				}
			}
			first := cursor.row == 0
			if first {
				if err := t.expire(); err != nil {
					return err
				}
				// Pin the end of the index walk too. MAX seeks the last
				// thread entry, without counting or loading the thread.
				if err := t.row("SELECT MAX(created_ms) FROM Message WHERE thread_id=?", r.Key).Scan(&lastCreated); err != nil {
					return err
				}
				if !lastCreated.Valid {
					return fail("not_found", "unknown thread")
				}
				if r.LastMessageID == "" {
					return fail("bad_request", "reload the console to acknowledge this thread")
				}
			}
			n, err := t.readBatch(r, &cursor, lastCreated.Int64, first)
			if err != nil {
				return err
			}
			total += n
			if first && t.console != nil {
				return t.consoleAction(t.console.ID, "", "ui_read")
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if cursor.row == 0 {
			return map[string]any{"read": total}, nil
		}
	}
}

// The next message in message_thread order, independent of the insertion
// order watermark. A message may straddle batches: seek inclusively and the
// committed Acks exclude the recipients already handled.
type readCursor struct {
	created, row int64
}

// readUnread is an unread delivery to an operator mailbox, of a message no later than the
// watermark: the mailbox of the view's repository, or any in the whole-hub view.
const readUnread = `m.rowid<=?3 AND d.message_id=m.id
 AND NOT EXISTS (SELECT 1 FROM Ack WHERE delivery_id=d.id)
 AND EXISTS (SELECT 1 FROM Agent a WHERE a.id=d.recipient_agent_id AND a.client='human' AND (?1='' OR a.repository_id=?1))`

// Keep even messages with no unread human delivery in the walk, so a sparse
// thread, stale watermark or retry yields the writer too. The watermark
// therefore filters the join. Separate seeks avoid scanning an
// entire tied millisecond again on each page. The extra row is the next seek.
const readCandidates = `SELECT m.created_ms,m.rowid,d.rowid FROM Message m INDEXED BY message_thread
 LEFT JOIN Delivery d ON ` + readUnread + `
 WHERE m.thread_id=?2 AND `

const readBatchSQL = readCandidates + `m.created_ms=?4 AND m.rowid>=?5
 UNION ALL ` + readCandidates + `m.created_ms>?4 AND m.created_ms<=?6 ORDER BY 1,2 LIMIT ?7`

// readShownSQL takes only the messages a console says it showed. The watermark cannot tell:
// a merge can bring mail of its source repository below it that was not on the screen. The +
// makes SQLite seek the IDs instead of walking the thread. The next batch needs no cursor,
// because it no longer finds what this one acknowledged.
const readShownSQL = `SELECT m.created_ms,m.rowid,d.rowid FROM Message m JOIN Delivery d ON ` + readUnread + `
 WHERE +m.thread_id=?2 AND m.id IN (SELECT value FROM json_each(?4)) LIMIT ?5`

func (t *transaction) readBatch(r Request, cursor *readCursor, lastCreated int64, first bool) (int, error) {
	// The same visible message must still exist in every batch. In particular
	// an intervening forget cannot let a new message reuse a deleted rowid.
	visible, args := t.visibleIn("m", r.RepositoryID)
	var highWater int64
	if err := t.row("SELECT m.rowid FROM Message m WHERE m.id=? AND m.thread_id=? AND "+visible,
		append([]any{r.LastMessageID, r.Key}, args...)...).Scan(&highWater); err != nil {
		return 0, missing(err, "unknown message in thread")
	}
	query, args := readBatchSQL, []any{r.RepositoryID, r.Key, highWater, cursor.created, cursor.row, lastCreated, readBatchSize + 1}
	if r.MessageIDs != nil {
		ids, err := shownIDs(r)
		if err != nil {
			return 0, err
		}
		query, args = readShownSQL, []any{r.RepositoryID, r.Key, highWater, ids, readBatchSize + 1}
	}
	if first {
		if err := t.chargeConnectorWrite("mark-read", connectorMarkReadLimit); err != nil {
			return 0, err
		}
	}
	rows, err := t.rows(query, args...)
	if err != nil {
		return 0, err
	}
	*cursor = readCursor{}
	var deliveries []int64
	for i := 0; rows.Next(); i++ {
		var message readCursor
		var delivery sql.NullInt64
		rows.Scan(&message.created, &message.row, &delivery)
		if i == readBatchSize {
			*cursor = message
		} else if delivery.Valid {
			deliveries = append(deliveries, delivery.Int64)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil || len(deliveries) == 0 {
		return 0, err
	}
	return len(deliveries), t.ackHumanDeliveries(deliveries)
}

// Resolve the same operator as operatorSender for each destination, including
// the first surviving mailbox after a merge. Even a whole-hub read with a
// different repository per delivery takes a fixed number of statements.
const readRepositories = `WITH repos(repo) AS (
 SELECT DISTINCT a.repository_id FROM Delivery d JOIN Agent a ON a.id=d.recipient_agent_id
 WHERE d.rowid IN (SELECT value FROM json_each(?1))) `

func (t *transaction) ackHumanDeliveries(deliveries []int64) error {
	raw, _ := json.Marshal(deliveries) // integer rowids always encode
	ids := string(raw)
	if _, err := t.exec(readRepositories+`INSERT OR IGNORE INTO Agent(id,name,repository_id,host,client,worktree,slot)
 SELECT 'human_'||repo,'human_'||repo,repo,'operator','human','',1 FROM repos
 WHERE NOT EXISTS (SELECT 1 FROM Agent WHERE repository_id=repo AND host='operator' AND client='human' AND worktree='')`, ids); err != nil {
		return err
	}
	if _, err := t.exec(readRepositories+`INSERT OR IGNORE INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,deadline_tick_ms,state,client_pid,client_pid_start_ms,single_session)
 SELECT 'operator_'||repo,(SELECT id FROM Agent WHERE repository_id=repo AND host='operator' AND client='human' AND worktree='' ORDER BY slot,id LIMIT 1),
 repo,'operator','human','operator_'||repo,1,'','',?2,0,'ended',0,0,0 FROM repos`, ids, t.s.epoch); err != nil {
		return err
	}
	// Reading counts as the first attempt unless the delivery already has one.
	if _, err := t.exec(`UPDATE Delivery SET execution_id=(SELECT 'operator_'||repository_id FROM Agent WHERE id=Delivery.recipient_agent_id),
 attempt=max(attempt,1),attention=0 WHERE rowid IN (SELECT value FROM json_each(?))`, ids); err != nil {
		return err
	}
	if _, err := t.exec(`INSERT INTO Ack(delivery_id,execution_id,attempt,acked_ms)
 SELECT id,execution_id,attempt,? FROM Delivery WHERE rowid IN (SELECT value FROM json_each(?))`, t.s.clock.Now().UnixMilli(), ids); err != nil {
		return err
	}
	return t.event("", "", "changed", "")
}
