package store

import (
	"database/sql"
	"slices"
	"time"
)

const connectorAgentClaimsLimit = 100

// consoleAgent returns one readable non-human, non-retired agent's status and
// up to 100 live claims held by it in readable repositories. Agent liveness,
// claim-holder liveness and claim expiry are evaluated at one as_of clock
// snapshot on readDB without running expiry or predicting stall credit. Global
// claim fence counters are withheld (ADR 045), and unreadable cross-repository
// claims are filtered out before the 100-claim cap so they never affect
// truncated. When RepositoryID is set, it restricts both the agent lookup and
// the embedded claims to that repository.
func (t *transaction) consoleAgent(r Request) (map[string]any, error) {
	hasID := r.ConnectorAgentID != ""
	hasName := r.Agent != ""
	if hasID == hasName {
		return nil, fail("bad_request", "provide exactly one of agent_id or name")
	}

	liveArgs := t.connectorLiveArgs()
	now := liveArgs[0].(int64)
	asOf := time.UnixMilli(now).UTC().Format(time.RFC3339Nano)
	visible, visibleArgs := t.repositoryVisibleSQL("a.repository_id")

	where := overviewAgentFilterSQL + visible
	args := slices.Concat(liveArgs, visibleArgs)
	if r.RepositoryID != "" {
		where += " AND a.repository_id=?"
		args = append(args, r.RepositoryID)
	}
	if hasID {
		where += " AND a.id=?"
		args = append(args, r.ConnectorAgentID)
	} else {
		where += " AND a.name=?"
		args = append(args, r.Agent)
	}

	var id, name, client, host, repo, worktree, branch, state, label, tone string
	var seen, hookSeen, watchSeen, lastSent int64
	var unread, live int
	q := overviewAgentIdentitySQL +
		`COALESCE((SELECT MAX(m.created_ms) FROM Execution se JOIN Message m ON m.sender_execution_id=se.id WHERE se.agent_id=a.id),0),` +
		`(SELECT COUNT(*) FROM Delivery d WHERE d.recipient_agent_id=a.id AND NOT EXISTS (SELECT 1 FROM Ack WHERE Ack.delivery_id=d.id)),` +
		`a.label,a.tone,CASE WHEN (` + connectorLiveSQL + `) THEN 1 ELSE 0 END` +
		` FROM Agent a` + overviewLatestExecutionSQL + ` WHERE ` + where
	if err := t.row(q, args...).Scan(&id, &name, &client, &host, &repo, &worktree, &branch, &state, &seen, &hookSeen, &watchSeen, &lastSent, &unread, &label, &tone, &live); err != nil {
		return nil, missing(err, "unknown agent")
	}

	claimVisible, claimVisibleArgs := t.repositoryVisibleSQL("c.repository_id")
	claimWhere := "c.revoked_ms IS NULL AND e.agent_id=? AND " + connectorLiveSQL +
		" AND (c.expires_ms IS NULL OR c.expires_ms>?) AND " + claimVisible
	claimArgs := slices.Concat([]any{id}, liveArgs, []any{now}, claimVisibleArgs)
	if r.RepositoryID != "" {
		claimWhere += " AND c.repository_id=?"
		claimArgs = append(claimArgs, r.RepositoryID)
	}
	claimQ := `SELECT c.fence,c.repository_id,c.kind,c.path,c.origin,c.expires_ms,COALESCE(c.worktree_key,''),COALESCE(c.worktree_path,''),COALESCE(c.branch,''),COALESCE(e.host_id,''),r.auto_claim_scope` +
		` FROM Claim c JOIN Execution e ON e.id=c.execution_id JOIN Repository r ON r.id=c.repository_id` +
		` WHERE ` + claimWhere + ` ORDER BY c.fence ASC LIMIT ?`

	rows, err := t.rows(claimQ, append(claimArgs, connectorAgentClaimsLimit+1)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	claims := []map[string]any{}
	truncated := false
	showFence := !t.hideClaimFence()
	for rows.Next() {
		if len(claims) == connectorAgentClaimsLimit {
			truncated = true
			break
		}
		var fence int64
		var claimRepo, kind, claimPath, origin, worktreeKey, worktreePath, claimBranch, claimHost, repoScope string
		var expiry sql.NullInt64
		rows.Scan(&fence, &claimRepo, &kind, &claimPath, &origin, &expiry, &worktreeKey, &worktreePath, &claimBranch, &claimHost, &repoScope)
		if worktreePath == ambiguousWorktree {
			worktreePath = ""
		}
		effectiveScope := "repository"
		if repoScope == "worktree" && origin == "auto" && worktreeKey != "" {
			effectiveScope = "worktree"
		}
		claim := map[string]any{
			"repository_id":   claimRepo,
			"path":            claimPath,
			"kind":            kind,
			"origin":          origin,
			"effective_scope": effectiveScope,
			"expires_at":      timestamp(expiry),
			"worktree_path":   worktreePath,
			"branch":          claimBranch,
			"host":            claimHost,
		}
		if showFence {
			claim["fence"] = fence
		}
		claims = append(claims, claim)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := map[string]any{
		"as_of":         asOf,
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
		"last_sent":     timestamp(sql.NullInt64{Int64: lastSent, Valid: lastSent > 0}),
		"unread":        unread,
		"claims":        claims,
	}
	putText(out, "label", label)
	putText(out, "tone", tone)
	if truncated {
		out["truncated"] = true
	}
	return out, nil
}
