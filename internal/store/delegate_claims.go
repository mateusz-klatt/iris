package store

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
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

// invitationClaim is what an invitation says. The hub seals it with a key held only in memory
// and stores nothing until the delegate accepts (#567).
type invitationClaim struct {
	Parent   string `json:"p"`
	Delegate string `json:"d"`
	Expires  int64  `json:"e"`
	Release  string `json:"r"`
}

func (s *Store) sealInvitation(body string) string {
	mac := hmac.New(sha256.New, s.invitationKey[:])
	mac.Write([]byte(body))
	return "ci_" + body + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// openInvitation returns the claim only from an invitation this process sealed. Its body was
// encoded by inviteClaimDelegate, so decoding a sealed body cannot fail.
func (s *Store) openInvitation(token string) (invitationClaim, bool) {
	var claim invitationClaim
	body, _, _ := strings.Cut(strings.TrimPrefix(token, "ci_"), ".")
	if !hmac.Equal([]byte(token), []byte(s.sealInvitation(body))) {
		return claim, false
	}
	payload, _ := base64.RawURLEncoding.DecodeString(body)
	_ = json.Unmarshal(payload, &claim)
	return claim, true
}

// inviteClaimDelegate reads only the caller's own Execution and writes nothing, so neither its
// answer nor its effect depends on the target before the target consents (#567). Whether the
// target exists, is live and shares the repository is checked when it accepts.
func (t *transaction) inviteClaimDelegate(r Request) (map[string]any, error) {
	parent, err := t.claimDelegator(r)
	if err != nil {
		return nil, err
	}
	if r.DelegateExecutionID == "" || r.DelegateExecutionID == parent.ID {
		return nil, fail("bad_request", "a distinct delegate Execution is required")
	}
	credential := id("cr_")
	claim := invitationClaim{Parent: parent.ID, Delegate: r.DelegateExecutionID,
		Expires: t.s.clock.Now().Add(claimInvitationLifetime).UnixMilli(), Release: delegationDigest(credential)}
	payload, _ := json.Marshal(claim) // strings and an integer always encode
	invitation := t.s.sealInvitation(base64.RawURLEncoding.EncodeToString(payload))
	return map[string]any{"invitation": invitation, "release_credential": credential,
		"expires_at": timestamp(sql.NullInt64{Int64: claim.Expires, Valid: true})}, nil
}

func (t *transaction) acceptClaimParent(r Request) (map[string]any, error) {
	delegate, err := t.claimDelegator(r)
	if err != nil {
		return nil, err
	}
	digest := delegationDigest(r.Token)
	// A retried acceptance finds the link it stored, after the invitation expired or the hub
	// restarted with a new sealing key.
	var parentID string
	err = t.row(`SELECT parent_execution_id FROM ClaimDelegation
		WHERE delegate_execution_id=? AND invitation_hash=? AND accepted=1`, delegate.ID, digest).Scan(&parentID)
	stored := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	claim, sealed := t.s.openInvitation(r.Token)
	if !stored {
		if !sealed || claim.Delegate != delegate.ID || claim.Expires <= t.s.clock.Now().UnixMilli() {
			return nil, fail("forbidden", "the invitation is invalid for this delegate or expired")
		}
		parentID = claim.Parent
	}
	parent, err := t.live(parentID, 0)
	if err != nil {
		return nil, err
	}
	if delegate.Repo != parent.Repo {
		return nil, fail("forbidden", "the delegate must share the parent's repository")
	}
	if stored {
		return map[string]any{"parent_execution_id": parentID}, nil
	}
	// A pending row can only come from a hub that stored invitations before #567.
	err = t.row(`INSERT INTO ClaimDelegation
		(parent_execution_id,delegate_execution_id,invitation_hash,release_hash,expires_ms,accepted)
		SELECT ?,?,?,?,?,1 WHERE NOT EXISTS (
			SELECT 1 FROM ClaimDelegation WHERE delegate_execution_id=? AND accepted=1
		) ON CONFLICT(parent_execution_id,delegate_execution_id) DO UPDATE
		SET invitation_hash=excluded.invitation_hash, release_hash=excluded.release_hash,
			expires_ms=excluded.expires_ms, accepted=1
		RETURNING parent_execution_id`,
		parent.ID, delegate.ID, digest, claim.Release, claim.Expires, delegate.ID).Scan(&parentID)
	if err != nil {
		return nil, absent(err, "conflict", "the delegate already accepted a parent")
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
	// The delegate can hold claims in repositories that a member's token may not write to.
	writable, args := t.scope.sql("repository_id", true)
	where := ` WHERE execution_id=? AND revoked_ms IS NULL AND origin='auto'
		AND repository_id IN (SELECT id FROM Repository WHERE auto_claim_scope='worktree') AND ` + writable
	return map[string]any{}, t.revokeClaims(delegateID, where, append([]any{delegateID}, args...))
}
