package store

import "encoding/json"

// hostScope is the repositories that a member's host token reaches (ADR 051): those that the
// member's grants name now, and the host's own sessions outside git. The value is whether it may
// write there. Nil sets no limit, as for every other credential.
type hostScope map[string]bool

// memberScopeSQL runs for every call of a member's computer. Only the start of an alias has an index.
const memberScopeSQL = `SELECT repository_id,mode='rw' FROM ConsoleRepositoryAccess WHERE account_id=? AND mode IN ('ro','rw')
 AND repository_id NOT IN (SELECT repository_id FROM RepositoryAlias WHERE alias GLOB 'outside:*')
 UNION ALL SELECT repository_id,1 FROM RepositoryAlias WHERE alias=?`

// memberScope is what the member's computer host reaches. Another host's sessions outside git stay
// out of it, whatever the grants say.
func (t *transaction) memberScope(member, host string) (hostScope, error) {
	rows, err := t.rows(memberScopeSQL, member, outsideAlias(host))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	scope := hostScope{}
	for rows.Next() {
		var repo string
		var write bool
		rows.Scan(&repo, &write)
		scope[repo] = write
	}
	return scope, rows.Err()
}

// reads is whether the token may see repo.
func (s hostScope) reads(repo string) bool {
	_, granted := s[repo]
	return s == nil || granted
}

// requireWrite refuses a token that may not write to repo. A repository that doesn't exist, "", gets
// the same answer, so the refusal doesn't tell which one it was.
func (s hostScope) requireWrite(repo string) error {
	if s == nil || s[repo] {
		return nil
	}
	return fail("forbidden", "this host token cannot access this repository")
}

// sql is a query's condition that column names a repository which the token may see or, with write,
// write to.
func (s hostScope) sql(column string, write bool) (string, []any) {
	if s == nil {
		return "1=1", nil
	}
	repos := []string{}
	for repo, writable := range s {
		if writable || !write {
			repos = append(repos, repo)
		}
	}
	list, _ := json.Marshal(repos) // strings always encode
	return column + " IN (SELECT value FROM json_each(?))", []any{string(list)}
}

// mail ends a query on Delivery with the condition that the token may see its message. What counts
// mail and what shows it use the same condition, or a session would wake for mail that its inbox
// doesn't have. It looks at the message of each delivery that the query has found. As a list of the
// visible messages, SQLite would start there and read all mail of the member's repositories.
func (s hostScope) mail() (string, []any) {
	if s == nil {
		return "", nil
	}
	visible, args := s.sql("Message.repository_id", false)
	return " AND EXISTS (SELECT 1 FROM Message WHERE Message.id=Delivery.message_id AND " + visible + ")", args
}

// writableCheckout is whether r's checkout lies in a repository that the token may write to. One that
// matches no repository doesn't. It only reads, so the hub learns nothing from a refused checkout.
func (t *transaction) writableCheckout(r Request) (bool, error) {
	if t.scope == nil {
		return true, nil
	}
	if _, err := t.knownWorktree(&r); err != nil {
		return false, err
	}
	repo, _, err := t.resolveRepository(r)
	return t.scope[repo], err
}

// requireCheckout refuses a checkout outside the repositories that the token may write to.
func (t *transaction) requireCheckout(r Request) error {
	writable, err := t.writableCheckout(r)
	if err != nil || writable {
		return err
	}
	return t.scope.requireWrite("")
}

// requireGroups refuses a call that names such a checkout before the call answers or learns anything
// about any of them. So a repository that the hub doesn't know gets the same answer as one where the
// access has ended, also under a key that was used before.
//
// It can't see what the call itself changes, nor what a saved answer names. So fileRepository,
// checkTouchReplay, repeatRefusal and explicitFenceLive ask again about the repositories that they
// use, and a refusal there undoes the whole call.
//
// The Execution's own worktree belongs to its repository, which was checked. What counts is the
// worktree that the call will act on: a group can name the Execution's path with the worktree ID of
// another checkout. A group without a worktree is malformed, and the call says so itself.
func (t *transaction) requireGroups(e execution, groups ...ClaimGroup) error {
	if t.scope == nil {
		return nil
	}
	for _, g := range groups {
		r := g.checkout(e.Host)
		if _, err := t.knownWorktree(&r); err != nil {
			return err
		}
		if r.Worktree == "" || sameWorktree(r.Worktree, e.Worktree) {
			continue
		}
		if err := t.requireCheckout(r); err != nil {
			return err
		}
	}
	return nil
}

// endHostAccess stops what an account's computers may no longer do, in the transaction that changes
// the account (ADR 051). With all, their tokens and unused codes end too, and nothing brings those
// back. Without it a member's tokens stay, and their sessions and claims end in each repository that
// the member may not write to now.
func (t *transaction) endHostAccess(account string, all bool) error {
	rows, err := t.rows("SELECT host_id FROM HostToken WHERE owner_account_id=? AND revoked_ms IS NULL", account)
	if err != nil {
		return err
	}
	var hosts []string
	for rows.Next() {
		var host string
		rows.Scan(&host)
		hosts = append(hosts, host)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, host := range hosts {
		scope := hostScope{}
		if !all {
			if scope, err = t.memberScope(account, host); err != nil {
				return err
			}
		}
		if err = t.endHostSessions(host, scope); err != nil {
			return err
		}
	}
	if !all {
		return nil
	}
	if _, err = t.exec("UPDATE HostToken SET revoked_ms=? WHERE owner_account_id=? AND revoked_ms IS NULL", t.s.clock.Now().UnixMilli(), account); err != nil {
		return err
	}
	return t.dropEnrollments("owner_account_id=?", account)
}

// endHostSessions ends the host's sessions in the repositories that scope may not write to, and its
// claims there. A session can hold claims in other repositories than its own (ADR 033), and wait for
// a path there. The waits go first, or the end of the claims would wake the host for them.
func (t *transaction) endHostSessions(host string, scope hostScope) error {
	writable, args := scope.sql("repository_id", true)
	args = append([]any{host}, args...)
	if _, err := t.exec("DELETE FROM Waiter WHERE execution_id IN (SELECT id FROM Execution WHERE host_id=?) AND NOT ("+writable+")", args...); err != nil {
		return err
	}
	rows, err := t.rows("UPDATE Execution SET state='lost' WHERE state='active' AND host_id=? AND NOT ("+writable+") RETURNING id", args...)
	if err != nil {
		return err
	}
	var lost []string
	for rows.Next() {
		var ex string
		rows.Scan(&ex)
		lost = append(lost, ex)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	if err = t.settleLost(lost, t.s.clock.Now().UnixMilli()); err != nil {
		return err
	}
	return t.revokeClaims("", " WHERE revoked_ms IS NULL AND execution_id IN (SELECT id FROM Execution WHERE host_id=?) AND NOT ("+writable+")", args)
}

// dropEnrollments deletes the unused enrollment codes that where selects. A code was asked for with a
// password or a role that may be the reason for this change (ADR 051).
func (t *transaction) dropEnrollments(where string, args ...any) error {
	_, err := t.exec("DELETE FROM HostEnrollment WHERE "+where, args...)
	return err
}
