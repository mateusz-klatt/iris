package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
)

const shellReadFreshMS = 5000

// shellReadOutcome is how the read path ended: a hit, or the first check that
// sent the call to the writer. A check that passes returns shellReadHit.
type shellReadOutcome int

const (
	shellReadHit shellReadOutcome = iota
	// shellReadRequest is a request that the read path never answers: a first
	// registration, retry or succession, a scope or staged proof, an Execution
	// named by ID, a source other than a hook, or a credential in the remote URL.
	shellReadRequest
	// shellReadCredential is a credential without a bound host, or a refusal of
	// the credential or of its rights to the session's repository.
	shellReadCredential
	// shellReadNoSession is no active session in a repository under that name.
	shellReadNoSession
	// shellReadIdentity is another generation, process or single-session flag.
	shellReadIdentity
	// shellReadLease is a session to recover, or at most half of its lease left.
	shellReadLease
	// shellReadStale is a hook, session or renewal stamp outside the window.
	shellReadStale
	// shellReadCheckout is a checkout that is not writable, not known yet, or
	// known with another identity, root or alias.
	shellReadCheckout
	// shellReadOtherCheckout is a known checkout that is not the session's own.
	shellReadOtherCheckout
	// shellReadShared is another active session in the same checkout.
	shellReadShared
	// shellReadClaim is a claim whose branch or boot epoch the writer may change.
	shellReadClaim
	// shellReadBaseline is no stored snapshot, or one of a reduced scope.
	shellReadBaseline
	// shellReadStatus is a Git status that changed, which is the writer's work.
	shellReadStatus
	// shellReadPath is an unchanged status with a path that Iris cannot use.
	shellReadPath
	// shellReadExpiry is expiry work due anywhere in the hub.
	shellReadExpiry
	// shellReadError is a snapshot that failed or that the caller abandoned.
	shellReadError
)

var shellReadNames = [...]string{
	shellReadHit:           "hit",
	shellReadRequest:       "request",
	shellReadCredential:    "credential",
	shellReadNoSession:     "no_session",
	shellReadIdentity:      "identity",
	shellReadLease:         "lease",
	shellReadStale:         "stale",
	shellReadCheckout:      "checkout",
	shellReadOtherCheckout: "other_checkout",
	shellReadShared:        "shared",
	shellReadClaim:         "claim",
	shellReadBaseline:      "baseline",
	shellReadStatus:        "status",
	shellReadPath:          "path",
	shellReadExpiry:        "expiry",
	shellReadError:         "read_error",
}

// readUnchangedShell coalesces only the ordinary hook, session and lease
// timestamps of a proven no-op. Anything that cannot be proved in a single
// read snapshot goes to the ordinary writer, including authorization failures.
// Each call is counted once, as a hit or under the reason for the miss.
func (s *Store) readUnchangedShell(ctx context.Context, r Request) (map[string]any, bool) {
	out, outcome := s.probeUnchangedShell(ctx, r)
	s.shellReads.add(outcome)
	return out, outcome == shellReadHit
}

func (s *Store) probeUnchangedShell(ctx context.Context, r Request) (map[string]any, shellReadOutcome) {
	principal, ok := ctx.Value(authorizationKey{}).(Principal)
	if !ok || principal.Kind != HostPrincipal {
		return nil, shellReadCredential
	}
	if !shellReadCandidate(r) {
		return nil, shellReadRequest
	}
	r, stripped := r.withoutRemoteCredentials()
	if stripped {
		return nil, shellReadRequest
	}
	var out map[string]any
	var outcome shellReadOutcome
	// An unsuccessful probe leaves the transport's credential diagnostics to
	// the writer. On a hit, authorization proved a bound host and no mismatch.
	err := s.readTransact(WithMachineUse(ctx, nil), func(t *transaction) (err error) {
		out, outcome, err = t.unchangedShell(principal, r)
		return err
	})
	// A refusal keeps the reason of the check that refused. Every other error
	// says only that the snapshot could not be read.
	var refused *Error
	if err != nil && (outcome == shellReadHit || !errors.As(err, &refused)) {
		outcome = shellReadError
	}
	return out, outcome
}

func shellReadCandidate(r Request) bool {
	return shellSession("reconcile", r) && r.Source == "hook" && r.Generation > 0 && r.OmitSessionLists &&
		r.Cwd != "" && r.Worktree != "" && (r.Kind == "before" || r.Kind == "after") &&
		r.Scope == nil && !r.StagedVerified && len(r.StagedChanged) == 0 && !r.SupersedeProcess &&
		r.RetryGeneration == 0 && r.EndedThrough == 0 && r.PriorGeneration == 0 &&
		r.PriorExecutionID == "" && r.PriorShimPredecessorID == ""
}

// unchangedShell answers from the snapshot only with shellReadHit and no error.
func (t *transaction) unchangedShell(p Principal, r Request) (map[string]any, shellReadOutcome, error) {
	if err := t.authorize(p, "reconcile", r); err != nil || t.boundHost == "" {
		return nil, shellReadCredential, err
	}
	e, err := scanExecution(t.row(executionSelect+"WHERE e.host_id=? AND e.client=? AND e.session_id=? AND e.state='active'", r.Host, r.Client, r.SessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, shellReadNoSession, nil
	}
	if err != nil {
		return nil, shellReadError, err
	}
	if err := t.scope.requireWrite(e.Repo); err != nil {
		return nil, shellReadCredential, err
	}
	if e.Outside {
		return nil, shellReadNoSession, nil
	}
	if e.Generation != r.Generation || e.PID != r.ClientPID || e.PIDStart != r.ClientPIDStartMS || e.Single != r.SingleSession {
		return nil, shellReadIdentity, nil
	}
	now, tick := t.s.clock.Now().UnixMilli(), t.s.clock.Tick()
	if outcome, err := t.shellReadLease(e, now, tick); err != nil || outcome != shellReadHit {
		return nil, outcome, err
	}
	if outcome, err := t.unchangedShellCheckout(e, r); err != nil || outcome != shellReadHit {
		return nil, outcome, err
	}
	baseline, scope, found, err := t.shellBaseline(e.ID)
	if err != nil {
		return nil, shellReadError, err
	}
	if !found || scope != "" {
		return nil, shellReadBaseline, nil
	}
	if !maps.Equal(baseline, r.Status) {
		return nil, shellReadStatus, nil
	}
	// Old baselines can contain unusable paths. The writer reports them and
	// replaces that baseline with its usable subset.
	for path := range r.Status {
		if _, err := cleanPath(path, false); err != nil {
			return nil, shellReadPath, nil
		}
	}
	if due, err := t.shellExpiryDue(now, tick); err != nil || due {
		return nil, shellReadExpiry, err
	}
	out, err := t.unchangedShellReply(e, r, e.Deadline-tick)
	return out, shellReadHit, err
}

func (t *transaction) shellReadLease(e execution, now, tick int64) (shellReadOutcome, error) {
	minimum := int64(450000)
	if e.Heartbeat {
		minimum = 30000
	}
	if !e.isLive(t.s.epoch, tick) || e.Deadline-tick <= minimum {
		return shellReadLease, nil
	}
	if !freshShellStamp(e.HookSeenMS, now) {
		return shellReadStale, nil
	}
	var lastSeen, renewed int64
	if err := t.row("SELECT last_seen_ms,lease_renewed_tick_ms FROM Execution WHERE id=?", e.ID).Scan(&lastSeen, &renewed); err != nil {
		return shellReadError, err
	}
	if !freshShellStamp(lastSeen, now) || !freshShellStamp(renewed, tick) {
		return shellReadStale, nil
	}
	return shellReadHit, nil
}

func freshShellStamp(stamp, now int64) bool {
	return stamp > 0 && stamp <= now && now-stamp < shellReadFreshMS
}

func (t *transaction) unchangedShellCheckout(e execution, r Request) (shellReadOutcome, error) {
	writable, err := t.writableCheckout(r)
	if err != nil || !writable {
		return shellReadCheckout, err
	}
	known, err := t.knownWorktree(&r)
	if err != nil || !known {
		return shellReadCheckout, err
	}
	if r.Worktree != e.Worktree {
		return shellReadOtherCheckout, nil
	}
	if r.WorktreeID != "" {
		// Without a row the writer has yet to give this checkout its key.
		var key string
		err := t.row("SELECT worktree_key FROM WorktreeIdentity WHERE host_id=? AND worktree_id=?", e.Host, r.WorktreeID).Scan(&key)
		if errors.Is(err, sql.ErrNoRows) {
			return shellReadCheckout, nil
		}
		if err != nil || key != e.WorktreeKey {
			return shellReadCheckout, err
		}
	}
	if same, err := t.shellAliasesKnown(e, r); err != nil || !same {
		return shellReadCheckout, err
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
	if err == nil && shared {
		return shellReadShared, nil
	}
	if err == nil && claimChange {
		return shellReadClaim, nil
	}
	return shellReadHit, err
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
