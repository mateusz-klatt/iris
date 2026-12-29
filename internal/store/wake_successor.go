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
	ancestor, err := t.successionHookAncestor(e, int64(proof.EndedThrough))
	if err != nil {
		return nil, err
	}
	if err := t.checkProcessSuperseded(ancestor); err != nil {
		return nil, err
	}
	reply := bound(e)
	reply["match"] = "wake_successor"
	return reply, nil
}

// successionHookAncestor walks back over exact shim links until a lost row
// with hook evidence. Each step must decrease the generation by exactly one.
func (t *transaction) successionHookAncestor(child execution, endedThrough int64) (execution, error) {
	for {
		prior, err := t.lostShimPredecessor(child, endedThrough)
		if err != nil {
			return execution{}, err
		}
		if prior.HookSeenMS > 0 {
			return prior, nil
		}
		child = prior
	}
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
	if prev.State != "lost" || prev.Recovery.Valid || prev.Generation != child.Generation-1 || !sameSuccessionIdentity(prev, child) {
		return execution{}, refusal
	}
	return prev, nil
}

// A lost hookless row cannot establish a changed identity or a replacement mailbox.
func sameSuccessionIdentity(a, b execution) bool {
	return a.Host == b.Host && a.Client == b.Client && a.Session == b.Session && a.Parent == b.Parent &&
		a.Repo == b.Repo && a.Worktree == b.Worktree && a.AgentID == b.AgentID && !a.RetiredMailbox && !b.RetiredMailbox &&
		a.PID == b.PID && a.PIDStart == b.PIDStart && a.Single == b.Single
}
