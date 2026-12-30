package store

import (
	"database/sql"
	"errors"
)

// refuseStaleProcessSession enforces the monotonic same-process guard (ADR 036, decision 2):
// before any generation-zero creation for a top-level hook registration with positive
// single-session process identity, refuse an incoming session that already ran on that exact
// process before a currently active top-level Execution.
func (t *transaction) refuseStaleProcessSession(r Request) error {
	if r.Source != "hook" || r.ParentSessionID != "" || !r.SingleSession || r.ClientPID <= 0 || r.ClientPIDStartMS <= 0 {
		return nil
	}
	var stale bool
	if err := t.row(`SELECT EXISTS(
 SELECT 1 FROM Execution cur
 WHERE cur.host_id=? AND cur.client=? AND cur.state='active'
  AND cur.client_pid=? AND cur.client_pid_start_ms=?
  AND cur.parent_id IS NULL AND cur.session_id<>?
  AND EXISTS (
   SELECT 1 FROM Execution old
   WHERE old.host_id=cur.host_id AND old.client=cur.client AND old.session_id=?
    AND old.client_pid=cur.client_pid AND old.client_pid_start_ms=cur.client_pid_start_ms
    AND old.rowid<cur.rowid
  ))`, r.Host, r.Client, r.ClientPID, r.ClientPIDStartMS, r.SessionID, r.SessionID).Scan(&stale); err != nil {
		return err
	}
	if stale {
		return supersededProcessRefusal()
	}
	return nil
}

func supersededProcessRefusal() error {
	return &Error{Code: "lost", Message: "a newer session is active on this client process", Details: map[string]any{"reason": "superseded_process"}}
}

// refuseSupersededAntigravityChild recognizes a delayed hook from an ended
// family only when the old child and root were seen on this exact process
// and a later, hook-attested root now owns it. A missing parent alone is
// insufficient: newly seen children and expired families keep normal admission.
func (t *transaction) refuseSupersededAntigravityChild(r Request, writableCheckout bool) error {
	if !writableCheckout || r.Client != "antigravity" || r.Source != "hook" || r.ParentSessionID == "" ||
		!r.SingleSession || r.ClientPID <= 0 || r.ClientPIDStartMS <= 0 {
		return nil
	}
	visible, scopeArgs := t.scope.sql("newer.repository_id", true)
	args := []any{r.Host, r.SessionID, r.ClientPID, r.ClientPIDStartMS, r.Worktree,
		max(r.EndedThrough, r.RetryGeneration), r.Generation, r.Generation, r.ParentSessionID}
	var repo string
	err := t.row(`SELECT child.repository_id
 FROM Execution child
 JOIN Execution root ON root.id=child.parent_id
 WHERE child.id=(
  SELECT id FROM Execution WHERE host_id=? AND client='antigravity' AND session_id=?
  ORDER BY generation DESC LIMIT 1
 )
 AND child.state='ended' AND child.single_session=1 AND child.hook_seen_ms>0
 AND child.client_pid=? AND child.client_pid_start_ms=? AND child.worktree=?
 AND child.generation>=? AND (?=0 OR child.generation=?)
 AND root.session_id=? AND root.host_id=child.host_id AND root.client=child.client
 AND root.repository_id=child.repository_id AND root.parent_id IS NULL
 AND root.state='ended' AND root.single_session=1 AND root.hook_seen_ms>0
 AND root.client_pid=child.client_pid AND root.client_pid_start_ms=child.client_pid_start_ms
 AND EXISTS (
  SELECT 1 FROM Execution newer
  WHERE newer.host_id=child.host_id AND newer.client=child.client
   AND newer.client_pid=child.client_pid AND newer.client_pid_start_ms=child.client_pid_start_ms
   AND newer.parent_id IS NULL AND newer.state='active' AND newer.single_session=1
   AND newer.hook_seen_ms>0 AND newer.session_id<>root.session_id AND newer.rowid>child.rowid
   AND `+visible+`
 )`, append(args, scopeArgs...)...).Scan(&repo)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	resolved, ambiguous, err := t.resolveRepository(r)
	if err != nil || ambiguous || resolved != repo {
		return err
	}
	return supersededProcessRefusal()
}

func eligibleProcessSupersession(r Request) bool {
	return r.SupersedeProcess && r.Source == "hook" && r.ParentSessionID == "" &&
		r.Generation == 0 && r.RetryGeneration == 0 &&
		r.SingleSession && r.ClientPID > 0 && r.ClientPIDStartMS > 0
}

// supersedeProcess ends every active top-level single-session Execution of another session on
// the exact same client process together with its active parent_id descendants (ADR 036,
// decisions 1 and 3), returning the superseded top-level root Execution IDs ordered newest
// first by rowid for mailbox reuse under decision 4.
func (t *transaction) supersedeProcess(r Request) ([]string, error) {
	if !eligibleProcessSupersession(r) {
		return nil, nil
	}
	rows, err := t.rows(`SELECT id,repository_id FROM Execution
 WHERE host_id=? AND client=? AND state='active'
  AND client_pid=? AND client_pid_start_ms=?
  AND single_session=1 AND parent_id IS NULL AND session_id<>?
 ORDER BY rowid DESC`, r.Host, r.Client, r.ClientPID, r.ClientPIDStartMS, r.SessionID)
	if err != nil {
		return nil, err
	}
	var roots, repos []string
	for rows.Next() {
		var id, repo string
		rows.Scan(&id, &repo)
		roots = append(roots, id)
		repos = append(repos, repo)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if len(roots) == 0 {
		return nil, nil
	}
	for _, repo := range repos {
		if err := t.scope.requireWrite(repo); err != nil {
			return nil, err
		}
	}
	closure, err := t.activeExecutionClosure(r.Host, r.Client, roots)
	if err != nil {
		return nil, err
	}
	return roots, t.endExecutions(closure)
}

// reusableSupersededAgent picks the newest superseded top-level root by rowid whose non-retired
// Agent shares (repo, worktree) and has no active Execution after supersession (ADR 036,
// decision 4). A descendant's different Agent is never in roots.
func (t *transaction) reusableSupersededAgent(roots []string, repo, worktree string) (string, error) {
	for _, root := range roots {
		var agent string
		err := t.row(`SELECT a.id FROM Execution e JOIN Agent a ON a.id=e.agent_id
 WHERE e.id=? AND e.repository_id=? AND a.worktree=? AND a.retired_ms IS NULL
  AND NOT EXISTS (SELECT 1 FROM Execution x WHERE x.agent_id=a.id AND x.state='active')`,
			root, repo, worktree).Scan(&agent)
		if err == nil {
			return agent, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	return "", nil
}

// activeExecutionClosure returns roots followed by every active descendant on (host, client)
// reachable through parent_id, even across an intermediate child that already ended.
func (t *transaction) activeExecutionClosure(host, client string, roots []string) ([]string, error) {
	inTree := make(map[string]bool, len(roots))
	for _, root := range roots {
		inTree[root] = true
	}
	rows, err := t.rows("SELECT id,parent_id FROM Execution WHERE host_id=? AND client=? AND state='active' AND parent_id IS NOT NULL ORDER BY rowid ASC", host, client)
	if err != nil {
		return nil, err
	}
	type childRow struct{ id, parent string }
	var children []childRow
	for rows.Next() {
		var c childRow
		rows.Scan(&c.id, &c.parent)
		children = append(children, c)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	out := append([]string(nil), roots...)
	for _, c := range children {
		belongs, err := t.descendsFrom(c.parent, inTree)
		if err != nil {
			return nil, err
		}
		inTree[c.id] = belongs
		if belongs {
			out = append(out, c.id)
		}
	}
	return out, nil
}

func (t *transaction) descendsFrom(id string, inTree map[string]bool) (bool, error) {
	if belongs, ok := inTree[id]; ok {
		return belongs, nil
	}
	var parent sql.NullString
	if err := t.row("SELECT parent_id FROM Execution WHERE id=?", id).Scan(&parent); err != nil {
		return false, err
	}
	belongs := false
	if parent.Valid {
		var err error
		if belongs, err = t.descendsFrom(parent.String, inTree); err != nil {
			return false, err
		}
	}
	inTree[id] = belongs
	return belongs, nil
}

// endExecutions marks every selected Execution ended, revokes its claim delegations, records
// agent terminal state, requeues its unacknowledged deliveries, emits one changed event, and
// runs expiry so held claims revoke and waiters wake in the same transaction (ADR 036,
// decision 3).
func (t *transaction) endExecutions(ids []string) error {
	now := t.s.clock.Now().UnixMilli()
	for _, id := range ids {
		if _, err := t.exec("DELETE FROM ClaimDelegation WHERE delegate_execution_id=?", id); err != nil {
			return err
		}
		if _, err := t.exec("UPDATE Execution SET state='ended',recovery_deadline=NULL WHERE id=?", id); err != nil {
			return err
		}
		if err := t.recordAgentTerminalState(id, now); err != nil {
			return err
		}
		if err := t.requeue(id); err != nil {
			return err
		}
	}
	if err := t.event("", "", "changed", ""); err != nil {
		return err
	}
	return t.expire()
}

// sessionEnd atomically ends an active session by (host, client, session_id) or replays a
// matching retained ended generation without allocating any record on exit (ADR 036,
// decision 5).
func (t *transaction) sessionEnd(r Request) (map[string]any, error) {
	if r.Client == "" || r.SessionID == "" || r.Host == "" {
		return nil, fail("bad_request", "client, session_id and host are required")
	}
	if r.Generation < 0 {
		return nil, fail("bad_request", "generation cannot be negative")
	}
	e, err := scanExecution(t.row(executionSelect+"WHERE e.host_id=? AND e.client=? AND e.session_id=? AND e.state='active'", r.Host, r.Client, r.SessionID))
	if err == nil {
		if err := t.scope.requireWrite(e.Repo); err != nil {
			return nil, err
		}
		if r.Generation > 0 && r.Generation != e.Generation {
			return nil, fail("lost", "wrong generation")
		}
		if r.Generation == 0 && e.Recovery.Valid {
			return nil, fail("lost", "recovery requires exact proof")
		}
		if r.Generation == 0 && e.Generation > 1 {
			return nil, fail("lost", "a replacement requires exact proof")
		}
		ids := []string{e.ID}
		if !e.Parent.Valid {
			if ids, err = t.activeExecutionClosure(r.Host, r.Client, ids); err != nil {
				return nil, err
			}
		}
		if err := t.endExecutions(ids); err != nil {
			return nil, err
		}
		return map[string]any{"ended": true, "execution_id": e.ID, "generation": e.Generation}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	wantGen := r.Generation
	if wantGen == 0 {
		wantGen = 1
	}
	var endedID, endedRepo string
	err = t.row(`SELECT id,repository_id FROM Execution WHERE host_id=? AND client=? AND session_id=? AND state='ended' AND generation=? ORDER BY rowid DESC LIMIT 1`,
		r.Host, r.Client, r.SessionID, wantGen).Scan(&endedID, &endedRepo)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]any{"ended": false}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := t.scope.requireWrite(endedRepo); err != nil {
		return nil, err
	}
	return map[string]any{"ended": true, "execution_id": endedID, "generation": wantGen}, nil
}
