package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"time"
)

const claimInvitationLifetime = 5 * time.Minute

func delegationDigest(secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(digest[:])
}

// claimDelegator checks the calling Execution and its current policy. The link is independent
// of the native subagent lineage, which is used only by the existing claim conflict rules.
func (t *transaction) claimDelegator(r Request) (execution, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return e, err
	}
	scope, err := t.claimScope(e.Repo)
	if err != nil {
		return e, err
	}
	if scope != "worktree" {
		return e, fail("forbidden", "repository has not enabled worktree claim scope")
	}
	return e, nil
}

func (t *transaction) inviteClaimDelegate(r Request) (map[string]any, error) {
	parent, err := t.claimDelegator(r)
	if err != nil {
		return nil, err
	}
	if r.DelegateExecutionID == "" || r.DelegateExecutionID == parent.ID {
		return nil, fail("bad_request", "a distinct delegate Execution is required")
	}
	// The answer must not depend on the target before it consents (#567). Whether the target
	// exists, is live, or shares the repository is checked when it accepts. An unknown target
	// gets an invitation that is never stored, because a link row must name a real Execution,
	// and that invitation fails at acceptance like any invalid one. Only the conflict below
	// differs, and it reports an acceptance of this same parent's earlier invitation.
	invitation, credential := id("ci_"), id("cr_")
	expires := sql.NullInt64{Int64: t.s.clock.Now().Add(claimInvitationLifetime).UnixMilli(), Valid: true}
	var known int
	if err = t.row("SELECT COUNT(*) FROM Execution WHERE id=?", r.DelegateExecutionID).Scan(&known); err != nil {
		return nil, err
	}
	if known == 1 {
		err = t.row(`INSERT INTO ClaimDelegation
			(parent_execution_id,delegate_execution_id,invitation_hash,release_hash,expires_ms)
			VALUES(?,?,?,?,?) ON CONFLICT(parent_execution_id,delegate_execution_id) DO UPDATE
			SET invitation_hash=excluded.invitation_hash, release_hash=excluded.release_hash, expires_ms=excluded.expires_ms
			WHERE ClaimDelegation.accepted=0 RETURNING expires_ms`,
			parent.ID, r.DelegateExecutionID, delegationDigest(invitation), delegationDigest(credential),
			expires.Int64).Scan(&expires)
		if err != nil {
			return nil, absent(err, "conflict", "the delegate already accepted this parent")
		}
	}
	return map[string]any{"invitation": invitation, "release_credential": credential, "expires_at": timestamp(expires)}, nil
}

func (t *transaction) acceptClaimParent(r Request) (map[string]any, error) {
	delegate, err := t.claimDelegator(r)
	if err != nil {
		return nil, err
	}
	var parentID string
	err = t.row(`SELECT parent_execution_id FROM ClaimDelegation
		WHERE delegate_execution_id=? AND invitation_hash=? AND (accepted=1 OR expires_ms>?)`,
		delegate.ID, delegationDigest(r.Token), t.s.clock.Now().UnixMilli()).Scan(&parentID)
	if err != nil {
		return nil, absent(err, "forbidden", "the invitation is invalid for this delegate or expired")
	}
	parent, err := t.live(parentID, 0)
	if err != nil {
		return nil, err
	}
	if delegate.Repo != parent.Repo {
		return nil, fail("forbidden", "the delegate must share the parent's repository")
	}
	err = t.row(`UPDATE ClaimDelegation SET accepted=1
		WHERE parent_execution_id=? AND delegate_execution_id=? AND NOT EXISTS (
			SELECT 1 FROM ClaimDelegation WHERE delegate_execution_id=? AND accepted=1 AND parent_execution_id<>?
		) RETURNING parent_execution_id`, parent.ID, delegate.ID, delegate.ID, parent.ID).Scan(&parentID)
	if err != nil {
		return nil, absent(err, "conflict", "the delegate already accepted another parent")
	}
	return map[string]any{"parent_execution_id": parentID}, nil
}

func (t *transaction) releaseDelegateClaims(r Request) (map[string]any, error) {
	parent, err := t.claimDelegator(r)
	if err != nil {
		return nil, err
	}
	// Each parent generation has its own Execution ID. The live check above and the
	// exact ID below prevent either a superseded parent or its successor using this link.
	// The pre-dispatch expiry sweep bounds delegate liveness, including restart recovery.
	var delegateID string
	err = t.row(`SELECT d.delegate_execution_id FROM ClaimDelegation d JOIN Execution e ON e.id=d.delegate_execution_id
		WHERE d.parent_execution_id=? AND d.delegate_execution_id=? AND d.release_hash=? AND
		d.accepted=1 AND e.state='active' AND e.repository_id=?`,
		parent.ID, r.DelegateExecutionID, delegationDigest(r.Token), parent.Repo).Scan(&delegateID)
	if err != nil {
		return nil, absent(err, "forbidden", "the parent release credential or active delegation is required")
	}
	where := ` WHERE execution_id=? AND revoked_ms IS NULL AND origin='auto'
		AND repository_id IN (SELECT id FROM Repository WHERE auto_claim_scope='worktree')`
	return map[string]any{}, t.revokeClaims(delegateID, where, []any{delegateID})
}
