package store

import (
	"database/sql"
	"errors"
)

func (t *transaction) bindWakeSuccessor(r Request) (map[string]any, error) {
	proof := *r.WakeSuccessor
	if r.Client != "codex" || r.Host == "" || r.SessionID == "" || r.Execution == "" || !r.SuccessionProof ||
		proof.Generation < 2 || proof.PriorExecutionID == "" || proof.EndedThrough < 0 || proof.PID <= 0 || proof.StartMS <= 0 {
		return nil, fail("bad_request", "successor wake requires the exact session, succession record and client process")
	}
	e, err := t.live(r.Execution, int64(proof.Generation))
	if err != nil {
		return nil, err
	}
	if err := t.scope.requireWrite(e.Repo); err != nil {
		return nil, err
	}
	if e.Host != r.Host || e.Client != r.Client || e.Session != r.SessionID || e.Parent.Valid ||
		e.PID != proof.PID || e.PIDStart != proof.StartMS || e.PriorExecutionID.String != proof.PriorExecutionID {
		return nil, fail("lost", "wake proof does not match this session, process or predecessor")
	}
	var newer bool
	if err := t.row(`SELECT EXISTS(SELECT 1 FROM Execution WHERE host_id=? AND client=? AND session_id=? AND generation>?)`,
		e.Host, e.Client, e.Session, e.Generation).Scan(&newer); err != nil {
		return nil, err
	}
	if newer {
		return nil, fail("lost", "wake proof does not name the latest generation")
	}
	if err := t.verifyWakeAncestor(e, int64(proof.EndedThrough)); err != nil {
		return nil, err
	}
	reply := bound(e)
	reply["match"] = "wake_successor"
	return reply, nil
}

func (t *transaction) verifyWakeAncestor(child execution, endedThrough int64) error {
	prior, err := t.lostShimPredecessor(child, endedThrough)
	if err != nil {
		return err
	}
	if prior.HookSeenMS <= 0 {
		return fail("lost", "the predecessor has no hook evidence")
	}
	return t.checkProcessSuperseded(prior)
}

func (t *transaction) lostShimPredecessor(child execution, endedThrough int64) (execution, error) {
	refusal := fail("lost", "the shim successor has no matching lost predecessor")
	if !isHooklessSuccessionChild(child) || !child.PriorExecutionID.Valid || child.PriorExecutionID.String == "" ||
		child.Generation < 2 || child.Generation-1 <= endedThrough || child.PID <= 0 || child.PIDStart <= 0 || child.RetiredMailbox {
		return execution{}, refusal
	}
	prev, err := scanExecution(t.row(executionSelect+"WHERE e.id=?", child.PriorExecutionID.String))
	if errors.Is(err, sql.ErrNoRows) {
		return execution{}, refusal
	}
	if err != nil {
		return execution{}, err
	}
	if prev.State != "lost" || prev.Recovery.Valid || prev.Generation != child.Generation-1 ||
		prev.Host != child.Host || prev.Client != child.Client || prev.Session != child.Session ||
		prev.Repo != child.Repo || prev.Worktree != child.Worktree || prev.Parent != child.Parent ||
		prev.AgentID != child.AgentID || prev.RetiredMailbox || prev.PID != child.PID || prev.PIDStart != child.PIDStart ||
		prev.Single != child.Single {
		return execution{}, refusal
	}
	return prev, nil
}
