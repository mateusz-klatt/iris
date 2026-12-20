package store

import (
	"database/sql"
	"errors"
)

// sameProcessStartMS is how far apart two start times of one client process may be. On Linux the
// start is computed from the boot time in whole seconds, which can move with the wall clock.
const sameProcessStartMS = 2000

// lostPlace is the Execution whose repository, worktree, key and branch a registering hook gets
// back, or nil when the request's own checkout decides (ADR 049). A loss alone doesn't move a
// session: the same client process that registers it again from another checkout, or from outside
// git, returns to the place of the newest Execution that a hook has seen, unless the session has
// since ended (including an ended hookless succession child).
func (t *transaction) lostPlace(previous execution, r Request, outside bool) (*execution, error) {
	if r.Source != "hook" || previous.State != "lost" {
		return nil, nil
	}
	lost, err := scanExecution(t.row(executionSelect+"WHERE e.host_id=? AND e.client=? AND e.session_id=? AND e.hook_seen_ms>0 ORDER BY e.generation DESC LIMIT 1", r.Host, r.Client, r.SessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if lost.State != "lost" || lost.Outside || !runsOneSession(lost) || !sameProcess(lost, r) {
		return nil, nil
	}
	if lost.WorktreeKey == "" {
		if lost.WorktreeKey, err = t.earlierWorktreeKey(lost); err != nil {
			return nil, err
		}
	}
	if !outside {
		same, err := t.sameCheckout(lost, r)
		if err != nil || same {
			return nil, err
		}
	}
	return &lost, nil
}

// runsOneSession is whether e's client process runs one top-level session, and e is it. Cursor's
// hooks mark the IDE as single-session too, which can hold several chats.
func runsOneSession(e execution) bool {
	return !e.Parent.Valid && (e.Client == "claude" || e.Single && e.Client != "cursor")
}

// sameProcess is whether r comes from the client process that e names, both of them known.
func sameProcess(e execution, r Request) bool {
	if r.ClientPID <= 0 || r.ClientPIDStartMS <= 0 || e.PIDStart <= 0 || e.PID != r.ClientPID {
		return false
	}
	apart := r.ClientPIDStartMS - e.PIDStart
	return -sameProcessStartMS <= apart && apart <= sameProcessStartMS
}

// sameCheckout is whether r names the checkout e stood in, by its path or its key. The path alone
// is enough: a checkout cloned again in the same folder has another key, which the session has to
// get by registering as usual.
func (t *transaction) sameCheckout(e execution, r Request) (bool, error) {
	if sameWorktree(r.Worktree, e.Worktree) {
		return true, nil
	}
	var same bool
	err := t.row("SELECT EXISTS(SELECT 1 FROM WorktreeIdentity WHERE host_id=? AND worktree_id=? AND worktree_key=?)", r.Host, r.WorktreeID, e.WorktreeKey).Scan(&same)
	return same, err
}

// earlierWorktreeKey is the key of e's worktree from the session's newest earlier Execution there
// that has one, or "". Hookless succession copies the worktree but not its key (ADR 035).
func (t *transaction) earlierWorktreeKey(e execution) (string, error) {
	rows, err := t.rows("SELECT worktree,worktree_key FROM Execution WHERE host_id=? AND client=? AND session_id=? AND repository_id=? AND generation<? AND worktree_key IS NOT NULL ORDER BY generation DESC", e.Host, e.Client, e.Session, e.Repo, e.Generation)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var worktree, key string
		rows.Scan(&worktree, &key)
		if sameWorktree(worktree, e.Worktree) {
			return key, nil
		}
	}
	return "", rows.Err()
}
