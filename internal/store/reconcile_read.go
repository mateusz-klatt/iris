package store

import (
	"context"
	"encoding/json"
	"maps"
)

const shellReadFreshMS = 5000

// readUnchangedShell coalesces only the ordinary hook, session and lease
// timestamps of a proven no-op. Anything that cannot be proved in a single
// read snapshot goes to the ordinary writer, including authorization failures.
func (s *Store) readUnchangedShell(ctx context.Context, r Request) (map[string]any, bool) {
	principal, ok := ctx.Value(authorizationKey{}).(Principal)
	if !ok || principal.Kind != HostPrincipal || !shellReadCandidate(r) {
		return nil, false
	}
	r, stripped := r.withoutRemoteCredentials()
	if stripped {
		return nil, false
	}
	var out map[string]any
	// An unsuccessful probe leaves the transport's credential diagnostics to
	// the writer. On a hit, authorization proved a bound host and no mismatch.
	err := s.readTransact(WithMachineUse(ctx, nil), func(t *transaction) (err error) {
		out, err = t.unchangedShell(principal, r)
		return err
	})
	return out, err == nil && out != nil
}

func shellReadCandidate(r Request) bool {
	return shellSession("reconcile", r) && r.Source == "hook" && r.Generation > 0 && r.OmitSessionLists &&
		r.Cwd != "" && r.Worktree != "" && (r.Kind == "before" || r.Kind == "after") &&
		r.Scope == nil && !r.StagedVerified && len(r.StagedChanged) == 0 && !r.SupersedeProcess &&
		r.RetryGeneration == 0 && r.EndedThrough == 0 && r.PriorGeneration == 0 &&
		r.PriorExecutionID == "" && r.PriorShimPredecessorID == ""
}

func (t *transaction) unchangedShell(p Principal, r Request) (map[string]any, error) {
	if err := t.authorize(p, "reconcile", r); err != nil || t.boundHost == "" {
		return nil, err
	}
	e, err := scanExecution(t.row(executionSelect+"WHERE e.host_id=? AND e.client=? AND e.session_id=? AND e.state='active'", r.Host, r.Client, r.SessionID))
	if err != nil {
		return nil, err
	}
	if err := t.scope.requireWrite(e.Repo); err != nil {
		return nil, err
	}
	if e.Outside || e.Generation != r.Generation || e.Branch != r.Branch ||
		e.PID != r.ClientPID || e.PIDStart != r.ClientPIDStartMS || e.Single != r.SingleSession {
		return nil, nil
	}
	now, tick := t.s.clock.Now().UnixMilli(), t.s.clock.Tick()
	remaining, err := t.shellReadLease(e, now, tick)
	if err != nil || remaining == 0 {
		return nil, err
	}
	if unchanged, err := t.unchangedShellCheckout(e, r); err != nil || !unchanged {
		return nil, err
	}
	baseline, scope, found, err := t.shellBaseline(e.ID)
	if err != nil || !found || scope != "" || !maps.Equal(baseline, r.Status) {
		return nil, err
	}
	// Old baselines can contain unusable paths. The writer reports them and
	// replaces that baseline with its usable subset.
	for path := range r.Status {
		if _, err := cleanPath(path, false); err != nil {
			return nil, nil
		}
	}
	if due, err := t.shellExpiryDue(now, tick); err != nil || due {
		return nil, err
	}
	return t.unchangedShellReply(e, r, remaining)
}

func (t *transaction) shellReadLease(e execution, now, tick int64) (int64, error) {
	minimum := int64(450000)
	if e.Heartbeat {
		minimum = 30000
	}
	remaining := e.Deadline - tick
	if !e.isLive(t.s.epoch, tick) || remaining <= minimum || !freshShellStamp(e.HookSeenMS, now) {
		return 0, nil
	}
	var lastSeen, renewed int64
	if err := t.row("SELECT last_seen_ms,lease_renewed_tick_ms FROM Execution WHERE id=?", e.ID).Scan(&lastSeen, &renewed); err != nil {
		return 0, err
	}
	if !freshShellStamp(lastSeen, now) || !freshShellStamp(renewed, tick) {
		return 0, nil
	}
	return remaining, nil
}

func freshShellStamp(stamp, now int64) bool {
	return stamp > 0 && stamp <= now && now-stamp < shellReadFreshMS
}

func (t *transaction) unchangedShellCheckout(e execution, r Request) (bool, error) {
	writable, err := t.writableCheckout(r)
	if err != nil || !writable {
		return false, err
	}
	known, err := t.knownWorktree(&r)
	if err != nil || !known || r.Worktree != e.Worktree {
		return false, err
	}
	if r.WorktreeID != "" {
		var key string
		err := t.row("SELECT worktree_key FROM WorktreeIdentity WHERE host_id=? AND worktree_id=?", e.Host, r.WorktreeID).Scan(&key)
		if err != nil || key != e.WorktreeKey {
			return false, err
		}
	}
	if same, err := t.shellAliasesKnown(e, r); err != nil || !same {
		return false, err
	}
	var shared, claimChange bool
	// The path condition matches observeBranch's handling of a request without
	// a checkout ID, including any affected claim by another Execution.
	err = t.row(`SELECT EXISTS(SELECT 1 FROM Execution WHERE repository_id=?1 AND host_id=?2 AND worktree=?3 AND state='active' AND id<>?4),
 EXISTS(SELECT 1 FROM Claim c JOIN Execution holder ON holder.id=c.execution_id WHERE c.revoked_ms IS NULL AND (
 (c.execution_id=?4 AND c.boot_epoch<>?5)
 OR (c.origin='auto' AND holder.host_id=?2 AND holder.state='active' AND (
 (?6<>'' AND c.worktree_key=?6 AND COALESCE(c.branch,'')<>?7)
 OR (?8='' AND c.worktree_key IS NOT NULL AND c.branch IS NOT NULL
 AND rtrim(replace(c.worktree_path,'\','/'),'/')=rtrim(replace(?3,'\','/'),'/') COLLATE NOCASE)))))`,
		e.Repo, e.Host, e.Worktree, e.ID, t.s.epoch, e.WorktreeKey, r.Branch, r.WorktreeID).Scan(&shared, &claimChange)
	return !shared && !claimChange, err
}

func (t *transaction) shellAliasesKnown(e execution, r Request) (bool, error) {
	var root string
	if err := t.row("SELECT root_commit FROM Repository WHERE id=?", e.Repo).Scan(&root); err != nil {
		return false, err
	}
	if r.RootCommit != "" && r.RootCommit != root {
		return false, nil
	}
	r, aliases := learnedRepositoryAliases(r, t.scope != nil)
	encoded, _ := json.Marshal(aliases) // a slice of strings always encodes
	var stable bool
	err := t.row(`SELECT NOT EXISTS(SELECT 1 FROM json_each(?1) j WHERE NOT EXISTS(
 SELECT 1 FROM RepositoryAlias WHERE alias=j.value AND repository_id=?2))
 AND (?3='' OR NOT EXISTS(SELECT 1 FROM RepositoryAlias WHERE alias=?4 AND repository_id=?2))`,
		string(encoded), e.Repo, r.RootCommit, isolatedAlias(e.Repo)).Scan(&stable)
	return stable, err
}

func (t *transaction) shellExpiryDue(now, tick int64) (bool, error) {
	// Stall credit can only affect executions already due at this tick. Any
	// such execution goes to the writer, which also owns the stall baseline.
	var due bool
	err := t.row(`SELECT EXISTS(SELECT 1 FROM Execution `+expiredExecutionsWhere+`) OR
 EXISTS(`+expiredClaimsSQL+`) OR EXISTS(`+missedReceiptsSQL+`)`, now, t.s.epoch, tick, now, now).Scan(&due)
	return due, err
}

func (t *transaction) unchangedShellReply(e execution, r Request, remaining int64) (map[string]any, error) {
	session, err := t.sessionResponse(e, remaining, r.SuccessionProof, r.OmitSessionLists)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"message": "", "conflicts": []map[string]any{},
		"session": shellSessionReply(r.SuccessionProof, session), "attention": session["attention"]}
	if r.Kind == "after" {
		policy, _, err := t.policy(e.Repo)
		if err != nil {
			return nil, err
		}
		scope, err := t.claimScope(e.Repo)
		if err != nil {
			return nil, err
		}
		out["case_policy"], out["claim_auto_scope"] = policy, scope
		boundOverlaps(out)
		boundClaimed(out, []string{})
	}
	return out, nil
}
