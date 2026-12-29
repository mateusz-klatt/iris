package store

import (
	"database/sql"
	"errors"
	"strconv"
)

func normalizeCreationSource(source string) string {
	switch source {
	case "hook", "shim", "watch", "mcp":
		return source
	default:
		return "legacy"
	}
}

func nullableString(s sql.NullString) any {
	if !s.Valid {
		return nil
	}
	return s.String
}

func isHooklessSuccessionChild(e execution) bool {
	return e.CreationSource.String == "shim" && e.CreationProof.String == "shim_succession" && e.HookSeenMS == 0
}

func isClaudeMCPFallback(e execution) bool {
	return e.Client == "claude" && e.CreationSource.String == "mcp" && e.HookSeenMS == 0 &&
		e.Heartbeat && e.Single && !e.Parent.Valid &&
		e.PID > 0 && e.PIDStart > 0 &&
		e.Session == "mcp-"+strconv.FormatInt(e.PID, 10)+"-"+strconv.FormatInt(e.PIDStart, 10)
}

func allowHooklessHeartbeat(e execution, r Request) error {
	if isHooklessSuccessionChild(e) && (r.Source != "shim" || !r.SuccessionProof) {
		return fail("lost", "hookless succession child requires shim succession_proof opt-in")
	}
	return nil
}

func creationProvenance(previous execution, r Request) (priorID any, source, proof string) {
	source = normalizeCreationSource(r.Source)
	if previous.ID == "" {
		return nil, source, "initial"
	}
	proof = "absent"
	if r.RetryGeneration > 0 {
		proof = "stale_retry"
	}
	return previous.ID, source, proof
}

func (t *transaction) checkSuccessionProcess(target execution, r Request) error {
	if r.ClientPID != 0 || r.ClientPIDStartMS != 0 || target.Single {
		if r.ClientPID <= 0 || r.ClientPIDStartMS <= 0 || target.PID != r.ClientPID || target.PIDStart != r.ClientPIDStartMS {
			return fail("lost", "succession requires the exact client process")
		}
	}
	return nil
}

// checkProcessSuperseded refuses a session whose client process has since run another one: a newer
// row with a hook at least as recent. The row alone is not enough, because a session resumed within
// its lease keeps its old one. Nor is the hook, which can arrive late or after a clock step.
func (t *transaction) checkProcessSuperseded(prev execution) error {
	if (prev.Single || (!prev.Parent.Valid && prev.Client == "claude")) && prev.PID > 0 && prev.PIDStart > 0 {
		var superseded int
		if err := t.row(`SELECT COUNT(*) FROM Execution WHERE host_id=? AND client=? AND client_pid=? AND client_pid_start_ms=?
			AND hook_seen_ms>0 AND hook_seen_ms>=? AND session_id<>? AND rowid>(SELECT rowid FROM Execution WHERE id=?)
			AND (client<>'antigravity' OR parent_id IS NULL)`,
			prev.Host, prev.Client, prev.PID, prev.PIDStart, prev.HookSeenMS, prev.Session, prev.ID).Scan(&superseded); err != nil {
			return err
		}
		if superseded > 0 {
			return fail("lost", "a newer hook session superseded this client process session")
		}
	}
	return nil
}

// successionPredecessor checks the exact lost row. A shim record must name
// its own predecessor and supply the positive process tuple for every hop.
func (t *transaction) successionPredecessor(prev execution, r Request) (execution, error) {
	if prev.State != "lost" || (prev.HookSeenMS <= 0 && r.PriorShimPredecessorID == "") {
		return execution{}, fail("lost", "succession requires the newest lost Execution and exact proof")
	}
	if prev.Generation <= r.EndedThrough {
		return execution{}, endedThroughRefusal("succession requires proof above the ended generation")
	}
	if r.PriorShimPredecessorID == "" {
		return prev, nil
	}
	if !isHooklessSuccessionChild(prev) || prev.PriorExecutionID.String != r.PriorShimPredecessorID ||
		r.ClientPID <= 0 || r.ClientPIDStartMS <= 0 || prev.PID != r.ClientPID || prev.PIDStart != r.ClientPIDStartMS {
		return execution{}, fail("lost", "hookless succession requires the same client process and exact shim record")
	}
	return t.successionHookAncestor(prev, r.EndedThrough)
}

// verifyHookRepair proves the chain before a registering hook can replace the
// lost shim predecessor's local record. Run it before a hook can change the
// active row's process identity or mark hook reachability.
func (t *transaction) verifyHookRepair(child execution, r Request) (int64, error) {
	if child.Generation-1 != r.PriorGeneration || child.PriorExecutionID.String != r.PriorExecutionID ||
		r.RetryGeneration != r.PriorGeneration {
		return 0, fail("lost", "hook retry does not match the shim predecessor")
	}
	prev, err := scanExecution(t.row(executionSelect+"WHERE e.id=?", r.PriorExecutionID))
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fail("lost", "the shim predecessor is missing")
	}
	if err != nil {
		return 0, err
	}
	if prev.Generation != r.PriorGeneration || !sameSuccessionIdentity(prev, child) {
		return 0, fail("lost", "hook retry does not match the shim lineage")
	}
	ancestor, err := t.successionPredecessor(prev, r)
	if err != nil {
		return 0, err
	}
	if err := t.checkProcessSuperseded(ancestor); err != nil {
		return 0, err
	}
	return ancestor.Generation, nil
}

// succeed creates one new generation from exact local proof of a lost Execution,
// or replays an already-committed live G+1 child Execution derived from that exact predecessor
// without renewing its lease, granting claims, marking hook reachability, or emitting events.
func (t *transaction) succeed(r Request) (map[string]any, error) {
	if r.Client == "" || r.SessionID == "" || r.Host == "" || r.PriorGeneration <= 0 || r.PriorExecutionID == "" {
		return nil, fail("bad_request", "client, session_id, host, prior_generation and prior_execution_id are required")
	}
	if r.EndedThrough < 0 {
		return nil, fail("bad_request", "ended_through cannot be negative")
	}
	if r.Source != "shim" {
		return nil, fail("bad_request", "succession source must be shim")
	}
	latest, err := scanExecution(t.row(executionSelect+"WHERE e.host_id=? AND e.client=? AND e.session_id=? ORDER BY e.generation DESC LIMIT 1", r.Host, r.Client, r.SessionID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		if err := t.scope.requireWrite(latest.Repo); err != nil {
			return nil, err
		}
		if latest.Generation == r.PriorGeneration+1 {
			return t.replaySuccession(latest, r)
		}
	}
	// Run the shared expiry sweep and stall credit only when not replaying an existing child.
	if err := t.expire(); err != nil {
		return nil, err
	}
	latest, err = scanExecution(t.row(executionSelect+"WHERE e.host_id=? AND e.client=? AND e.session_id=? ORDER BY e.generation DESC LIMIT 1", r.Host, r.Client, r.SessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fail("lost", "succession requires retained session history")
	}
	if err != nil {
		return nil, err
	}
	if latest.Generation != r.PriorGeneration || latest.ID != r.PriorExecutionID {
		return nil, fail("lost", "succession requires the newest lost Execution and exact proof")
	}
	ancestor, err := t.successionPredecessor(latest, r)
	if err != nil {
		return nil, err
	}
	if err := t.checkSuccessionProcess(latest, r); err != nil {
		return nil, err
	}
	if err := t.checkProcessSuperseded(ancestor); err != nil {
		return nil, err
	}
	var busy int
	if err := t.row("SELECT COUNT(*) FROM Execution WHERE agent_id=? AND state='active'", latest.AgentID).Scan(&busy); err != nil {
		return nil, err
	}
	if busy > 0 {
		return nil, fail("lost", "the session mailbox already has an active Execution")
	}
	agent := latest.AgentID
	if latest.RetiredMailbox {
		agent, err = t.slotAgent(latest.Repo, latest.Host, latest.Client, latest.Worktree, true)
		if err != nil {
			return nil, err
		}
	}
	ex := id("ex_")
	tick := t.s.clock.Tick()
	_, err = t.exec(`INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,deadline_tick_ms,lease_renewed_tick_ms,state,parent_id,client_pid,client_pid_start_ms,single_session,heartbeat_mode,prior_execution_id,creation_source,creation_proof) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,'active',?,?,?,?,?,?,?,?)`,
		ex, agent, latest.Repo, latest.Host, latest.Client, latest.Session, latest.Generation+1, latest.Worktree, latest.Branch, t.s.epoch, tick+60000, tick, latest.Parent, latest.PID, latest.PIDStart, latest.Single, true, latest.ID, "shim", "shim_succession")
	if err != nil {
		return nil, err
	}
	t.insertedExecution = ex
	current, err := scanExecution(t.row(executionSelect+"WHERE e.id=?", ex))
	if err != nil {
		return nil, err
	}
	t.generationChanged(latest, current, r)
	t.generationChange.Proof = "shim_succession"
	return t.successionResponse(current, 60000, r, ancestor)
}

func (t *transaction) replaySuccession(latest execution, r Request) (map[string]any, error) {
	prev, err := scanExecution(t.row(executionSelect+"WHERE e.host_id=? AND e.client=? AND e.session_id=? AND e.id=? AND e.generation=?", r.Host, r.Client, r.SessionID, r.PriorExecutionID, r.PriorGeneration))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fail("lost", "succession requires the newest lost Execution and exact proof")
	}
	if err != nil {
		return nil, err
	}
	ancestor, err := t.successionPredecessor(prev, r)
	if err != nil {
		return nil, err
	}
	if !latest.PriorExecutionID.Valid || latest.PriorExecutionID.String != prev.ID {
		return nil, fail("lost", "child Execution does not descend from this predecessor")
	}
	shimChild := latest.CreationSource.String == "shim" && latest.CreationProof.String == "shim_succession"
	hookChild := latest.CreationSource.String == "hook" && latest.HookSeenMS > 0
	if !shimChild && !hookChild {
		return nil, fail("lost", "child Execution was not created by eligible succession or hook registration")
	}
	// The exact predecessor id and shim-succession provenance above identify the replacement.
	// An ordinary hook child may still win a race only when it shares the predecessor's mailbox.
	replaced := prev.RetiredMailbox && !latest.RetiredMailbox && shimChild
	if latest.Repo != prev.Repo || (latest.AgentID != prev.AgentID && !replaced) {
		return nil, fail("lost", "child Execution changed mailbox or repository")
	}
	if err := t.checkSuccessionProcess(prev, r); err != nil {
		return nil, err
	}
	if err := t.checkSuccessionProcess(latest, r); err != nil {
		return nil, err
	}
	if r.PriorShimPredecessorID != "" && !sameSuccessionIdentity(prev, latest) {
		return nil, fail("lost", "the child changed identity after hookless succession")
	}
	if err := t.checkProcessSuperseded(ancestor); err != nil {
		return nil, err
	}
	remaining := latest.Deadline - t.s.clock.Tick()
	if latest.State != "active" || latest.Epoch != t.s.epoch || latest.Recovery.Valid || remaining <= 0 {
		return nil, fail("lost", "child Execution is no longer live; reattach the session")
	}
	t.replayed = true
	return t.successionResponse(latest, remaining, r, ancestor)
}

func (t *transaction) successionResponse(child execution, lease int64, r Request, ancestor execution) (map[string]any, error) {
	reply, err := t.sessionResponse(child, lease, true, r.OmitSessionLists)
	if err == nil && r.PriorShimPredecessorID != "" {
		reply["hook_ancestor_generation"] = ancestor.Generation
	}
	return reply, err
}
