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

// shimLineageLink is one exact edge from child c to lost predecessor p.
const shimLineageLink = `p.id=c.prior_execution_id AND p.generation=c.generation-1 AND p.state='lost'
 AND c.creation_source='shim' AND c.creation_proof='shim_succession'
 AND c.host_id=p.host_id AND c.client=p.client AND c.session_id=p.session_id AND c.parent_id IS p.parent_id
 AND c.repository_id=p.repository_id AND c.worktree=p.worktree AND c.agent_id=p.agent_id
 AND c.client_pid>0 AND c.client_pid=p.client_pid AND c.client_pid_start_ms>0 AND c.client_pid_start_ms=p.client_pid_start_ms
 AND c.single_session=p.single_session`

// A lost row can retain its old recovery deadline. State decides whether the
// predecessor is still recovering. The decreasing generation makes the walk finite.
func (t *transaction) successionHookAncestor(child execution, endedThrough int64) (execution, error) {
	refusal := fail("lost", "the shim successor has no matching lost hook ancestor")
	if !isHooklessSuccessionChild(child) || child.RetiredMailbox {
		return execution{}, refusal
	}
	ancestor, err := scanExecution(t.row(`WITH RECURSIVE lineage(id) AS (
 SELECT ? UNION ALL
 SELECT p.id FROM lineage l JOIN Execution c ON c.id=l.id
 JOIN Execution p ON `+shimLineageLink+` WHERE c.hook_seen_ms=0
 ) `+executionSelect+`JOIN lineage l ON l.id=e.id WHERE e.hook_seen_ms>0`, child.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return execution{}, refusal
	}
	if err != nil {
		return execution{}, err
	}
	if ancestor.Generation <= endedThrough {
		return execution{}, endedThroughRefusal("succession requires proof above the ended generation")
	}
	return ancestor, nil
}

// A lost hookless row cannot establish a changed identity or a replacement mailbox.
func sameSuccessionIdentity(a, b execution) bool {
	return a.Host == b.Host && a.Client == b.Client && a.Session == b.Session && a.Parent == b.Parent &&
		a.Repo == b.Repo && a.Worktree == b.Worktree && a.AgentID == b.AgentID && !a.RetiredMailbox && !b.RetiredMailbox &&
		a.PID == b.PID && a.PIDStart == b.PIDStart && a.Single == b.Single
}
