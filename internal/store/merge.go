package store

import (
	"database/sql"
	"fmt"
)

type mergeRepository struct {
	name, root, policy, action, scope string
	contact                           sql.NullString
}

func (t *transaction) mergeRepository(repo string) (mergeRepository, error) {
	var r mergeRepository
	err := t.row("SELECT name,root_commit,case_policy,conflict_action,auto_claim_scope,contact_agent_id FROM Repository WHERE id=? AND "+isProject("id"), repo).Scan(&r.name, &r.root, &r.policy, &r.action, &r.scope, &r.contact)
	return r, missing(err, "repository is unknown")
}

// mergeRepositories repairs only an operator-selected pair. Discovery never
// invokes it, and a dry run uses the same checks and snapshot without any writes.
func (t *transaction) mergeRepositories(r Request) (map[string]any, error) { return t.merge(r, false) }

// mergeOutside moves an owner-selected folder project into its host's context of sessions outside
// git, on a route an older hub does not have (ADR 034, decision 9).
func (t *transaction) mergeOutside(r Request) (map[string]any, error) { return t.merge(r, true) }

func (t *transaction) merge(r Request, outside bool) (map[string]any, error) {
	from, into := r.FromRepository, r.IntoRepository
	if from == "" || into == "" || from == into {
		return nil, fail("bad_request", "from_repository_id and into_repository_id must name distinct repositories")
	}
	source, err := t.mergeRepository(from)
	if err != nil {
		return nil, err
	}
	destination, err := t.mergeRepository(into)
	if err != nil {
		return nil, err
	}
	fromHost, err := t.outsideHost(from)
	if err != nil {
		return nil, err
	}
	intoHost, err := t.outsideHost(into)
	if err != nil {
		return nil, err
	}
	if !outside && (fromHost != "" || intoHost != "") {
		return nil, fail("conflict", "a context of sessions outside git takes part only in iris admin merge --outside, which moves a folder project into it")
	}
	if outside && (intoHost == "" || fromHost != "") {
		return nil, fail("bad_request", "iris admin merge --outside moves a folder project into a host's context of sessions outside git")
	}
	// Repair cannot infer whether combining two histories is appropriate for a
	// member. Both grant modes must be reviewed and removed before any move.
	var grants int
	if err = t.row(`SELECT COUNT(*) FROM ConsoleRepositoryAccess g JOIN ConsoleAccount a ON a.id=g.account_id
 WHERE g.repository_id IN (?,?) AND a.role='member' AND g.mode IN ('ro','rw')`, from, into).Scan(&grants); err != nil {
		return nil, err
	}
	if grants > 0 {
		return nil, fail("conflict", "member repository grants must be reviewed and removed before merging")
	}
	if source.policy != destination.policy || source.action != destination.action || source.scope != destination.scope {
		return nil, fail("conflict", "repository policies differ; choose matching policies before merging")
	}
	if source.contact.Valid && destination.contact.Valid && source.contact.String != destination.contact.String {
		return nil, fail("conflict", "repository contacts differ; clear or choose a contact before merging")
	}
	shared, err := t.mergeNoteCheck(from, into)
	if err != nil {
		return nil, err
	}
	if err = t.mergeClaimCheck(from, into, destination.policy); err != nil {
		return nil, err
	}
	if outside {
		if err = t.folderProject(from, intoHost, source.root); err != nil {
			return nil, err
		}
	}
	agents, changes, fills, err := t.mergeAgentSlots(from, into)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, table := range []string{"Agent", "Execution", "Claim", "Waiter", "Message", "RepositoryAlias"} {
		var countsValue int
		if err = t.row("SELECT COUNT(*) FROM "+table+" WHERE repository_id=?", from).Scan(&countsValue); err != nil {
			return nil, err
		}
		counts[table] = countsValue
	}
	aliases := []string{}
	rows, err := t.rows("SELECT alias FROM RepositoryAlias WHERE repository_id=? ORDER BY alias", from)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var alias string
		rows.Scan(&alias)
		aliases = append(aliases, cleanRepositoryAlias(alias))
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	var coalesced int
	if err = t.row("SELECT COUNT(*) FROM RepositoryAlias a JOIN RepositoryAlias b ON a.alias=b.alias WHERE a.repository_id=? AND b.repository_id=?", from, into).Scan(&coalesced); err != nil {
		return nil, err
	}
	contact := destination.contact
	if !contact.Valid {
		contact = source.contact
	}
	var contactID any
	if contact.Valid {
		contactID = contact.String
	}
	dropped := map[string]any{}
	if outside {
		if dropped, err = t.folderLeftovers(from); err != nil {
			return nil, err
		}
		dropped["aliases"] = aliases
		coalesced = 0
	}
	out := map[string]any{"from_repository_id": from, "into_repository_id": into, "dry_run": r.DryRun,
		"counts": counts, "aliases": aliases, "coalesced_aliases": coalesced, "slot_changes": changes,
		"contact_agent_id": contactID, "removed_repositories": 1, "created_events": 1, "handoff_sharing_stops": shared,
		"from_repository": map[string]any{"id": from, "name": source.name, "root_commit": source.root, "case_policy": source.policy, "conflict_action": source.action, "auto_claim_scope": source.scope},
		"into_repository": map[string]any{"id": into, "name": destination.name, "root_commit": destination.root, "case_policy": destination.policy, "conflict_action": destination.action, "auto_claim_scope": destination.scope}}
	if outside {
		out["outside"], out["dropped"] = true, dropped
	}
	if r.DryRun {
		return out, nil
	}
	if t.s.repositorySearchActive {
		if err = t.retireMergedRepositorySearchIndexes(from, into); err != nil {
			return nil, err
		}
	}
	if outside {
		// A context holds no coordination state, so the folder's waits and shell baselines go
		// rather than move (ADR 034).
		for _, statement := range []string{
			"DELETE FROM Waiter WHERE repository_id=?1 OR execution_id IN (SELECT id FROM Execution WHERE repository_id=?1)",
			"DELETE FROM ShellSnapshot WHERE execution_id IN (SELECT id FROM Execution WHERE repository_id=?1)",
			"DELETE FROM ReducedShellSnapshot WHERE execution_id IN (SELECT id FROM Execution WHERE repository_id=?1)",
		} {
			if _, err = t.exec(statement, from); err != nil {
				return nil, err
			}
		}
	}
	// A colliding source fills only the target values that are still empty.
	// The statement always runs on a collision so a storage fault is visible,
	// and the WHERE keeps an empty source from rewriting the target.
	for _, fill := range fills {
		if _, err = t.exec(`UPDATE Agent SET label=CASE WHEN label='' THEN ?1 ELSE label END, tone=CASE WHEN tone='' THEN ?2 ELSE tone END WHERE id=?3 AND ((label='' AND ?1<>'') OR (tone='' AND ?2<>''))`, fill.label, fill.tone, fill.target); err != nil {
			return nil, err
		}
	}
	for _, a := range agents {
		if _, err = t.exec("UPDATE Agent SET repository_id=?,slot=? WHERE id=?", into, a.slot, a.id); err != nil {
			return nil, err
		}
	}
	for _, table := range []string{"Execution", "Claim", "Waiter", "Message", "Event"} {
		if _, err = t.exec("UPDATE "+table+" SET repository_id=? WHERE repository_id=?", into, from); err != nil {
			return nil, err
		}
	}
	// A context learns no folder's alias (ADR 034).
	if _, err = t.exec("INSERT OR IGNORE INTO RepositoryAlias(alias,repository_id) SELECT alias,? FROM RepositoryAlias WHERE repository_id=? AND NOT ?", into, from, outside); err != nil {
		return nil, err
	}
	if _, err = t.exec("DELETE FROM RepositoryAlias WHERE repository_id=?", from); err != nil {
		return nil, err
	}
	if _, err = t.exec("UPDATE Repository SET contact_agent_id=? WHERE id=?", contact, into); err != nil {
		return nil, err
	}
	// The sessions that move in must not read the destination's handoffs before an operator has shared them
	// again, and an assistant's knowledge of the two scopes is out of date (ADR 057).
	if _, err = t.exec("UPDATE RepositoryNoteScope SET mcp_read=0,mcp_update=0,sharing_review=1,generation=? WHERE repository_id=?", id(""), into); err != nil {
		return nil, err
	}
	if _, err = t.exec("DELETE FROM Repository WHERE id=?", from); err != nil {
		return nil, err
	}
	return out, t.event("", "", "changed", "")
}

// mergeNoteCheck refuses a pair whose handoffs somebody has to deal with first. A merge never moves a
// handoff: an operator deletes those of the source, and a purge on either side has to end. It also says
// whether agents and assistants use the handoffs of the destination now, because the merge stops that.
func (t *transaction) mergeNoteCheck(from, into string) (shared bool, err error) {
	var handoffs, pending int
	if err = t.row(`SELECT (SELECT COUNT(*) FROM ScopedNote WHERE repository_id=?1),
 (SELECT COUNT(*) FROM RepositoryNoteScope WHERE repository_id IN (?1,?2) AND pending<>''),
 mcp_read FROM RepositoryNoteScope WHERE repository_id=?2`, from, into).Scan(&handoffs, &pending, &shared); err != nil {
		return false, err
	}
	if pending > 0 {
		return false, fail("conflict", "handoffs of these repositories are being deleted; try again in a moment")
	}
	if handoffs > 0 {
		return false, &Error{"conflict", fmt.Sprintf("the source repository still has handoffs (%d); delete them in the console before merging", handoffs), map[string]any{"handoffs": handoffs}}
	}
	return shared, nil
}

// Liveness matches expire (including pending stall-credit eligibility) without changing the
// stored sessions, claims or mail. Recovering claims still block until their persisted recovery
// deadline.
func (t *transaction) mergeClaimCheck(from, into, policy string) error {
	now, tick := t.s.clock.Now().UnixMilli(), t.s.clock.Tick()
	liveExec := `e.recovery_deadline IS NULL AND e.boot_epoch=? AND e.deadline_tick_ms>?`
	args := []any{from, into, now, now, t.s.epoch, tick}
	if prev, stalled := t.stallCreditGap(tick); stalled {
		liveExec = `(` + liveExec + `) OR (` + stallCreditWhereSQL("e.") + `)`
		args = append(args, t.stallCreditArgs(prev, tick)...)
	}
	rows, err := t.rows(`SELECT c.fence,c.execution_id,c.repository_id,c.kind,c.path FROM Claim c JOIN Execution e ON e.id=c.execution_id
 WHERE c.repository_id IN (?,?) AND c.revoked_ms IS NULL AND e.state='active'
 AND (c.expires_ms IS NULL OR c.expires_ms>?)
 AND ((e.recovery_deadline IS NOT NULL AND e.recovery_deadline>?)
 OR (`+liveExec+`)) ORDER BY c.fence`, args...)
	if err != nil {
		return err
	}
	claims := []claim{}
	for rows.Next() {
		var c claim
		rows.Scan(&c.Fence, &c.Execution, &c.Repo, &c.Kind, &c.Path)
		c.Key = pathKey(c.Path, policy)
		claims = append(claims, c)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for i, a := range claims {
		for _, b := range claims[i+1:] {
			if a.Repo == b.Repo || !overlaps(a.Key, a.Kind, b.Key, b.Kind) {
				continue
			}
			related, err := t.related(a.Execution, b.Execution)
			if err != nil {
				return err
			}
			if !related {
				return &Error{"conflict", "live claims overlap; release or resolve them before merging", map[string]any{"fences": []int64{a.Fence, b.Fence}, "paths": []string{a.Path, b.Path}}}
			}
		}
	}
	return nil
}

type mergeAgent struct {
	id, name, host, client, worktree, label, tone string
	slot                                          int
	retired                                       bool
}

type presenceFill struct {
	target, label, tone string
}

type slotOccupant struct {
	id, label, tone string
}

func (t *transaction) mergeAgentSlots(from, into string) ([]mergeAgent, []map[string]any, []presenceFill, error) {
	rows, err := t.rows("SELECT id,name,host,client,worktree,slot,repository_id,retired_ms IS NOT NULL,label,tone FROM Agent WHERE repository_id IN (?,?) ORDER BY host,client,worktree,slot,id", from, into)
	if err != nil {
		return nil, nil, nil, err
	}
	type slotKey struct {
		host, client, worktree string
		slot                   int
	}
	key := func(a mergeAgent) slotKey { return slotKey{a.host, a.client, a.worktree, a.slot} }
	occupied := map[slotKey]slotOccupant{}
	agents := []mergeAgent{}
	for rows.Next() {
		var a mergeAgent
		var repo string
		rows.Scan(&a.id, &a.name, &a.host, &a.client, &a.worktree, &a.slot, &repo, &a.retired, &a.label, &a.tone)
		if repo == from {
			agents = append(agents, a)
		} else if !a.retired {
			occupied[key(a)] = slotOccupant{a.id, a.label, a.tone}
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, nil, nil, err
	}
	// Reserve source slots that already fit before relocating colliding slots.
	collisions := map[string]bool{}
	for _, a := range agents {
		if a.retired {
			continue
		}
		if _, taken := occupied[key(a)]; taken {
			collisions[a.id] = true
		} else {
			occupied[key(a)] = slotOccupant{a.id, a.label, a.tone}
		}
	}
	changes := []map[string]any{}
	fills := []presenceFill{}
	for i := range agents {
		a := &agents[i]
		if !collisions[a.id] {
			continue
		}
		target := occupied[key(*a)]
		fills = append(fills, presenceFill{target.id, a.label, a.tone})
		prior := a.slot
		a.slot = 1
		for {
			if _, taken := occupied[key(*a)]; !taken {
				break
			}
			a.slot++
		}
		occupied[key(*a)] = slotOccupant{a.id, a.label, a.tone}
		changes = append(changes, map[string]any{"agent_id": a.id, "name": a.name, "from_slot": prior, "into_slot": a.slot})
	}
	return agents, changes, fills, nil
}
