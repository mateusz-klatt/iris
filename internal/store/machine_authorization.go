package store

import (
	"crypto/sha256"
	"database/sql"
	"errors"

	"github.com/mateusz-klatt/iris/internal/config"
)

// ValidHostID reports whether host can be enrolled for a host-bound credential. The rule lives
// in config, which the clients share (#548); restore-check calls it here (#584).
func ValidHostID(host string) bool { return config.ValidHostID(host) }

func bindingRefusal(reason, message string) error {
	return &Error{Code: "unauthorized", Message: message, Details: map[string]any{"reason": reason}}
}

const invalidMachineToken = "invalid or revoked bearer token"
const invalidHostID = "A valid host ID is required."
const humanMachineActor = "A machine credential cannot act for a human session."

func hostBindingRequired() error {
	return bindingRefusal("host_binding_required", "A host-bound token is required. Run iris doctor and use the host's owner-issued token.")
}

func hostMismatch() error {
	return bindingRefusal("host_mismatch", "This credential cannot act for this host. Run iris doctor and use the host's owner-issued token.")
}

// memberOperations are the operations that keep to a member's repositories, by the checks below and in
// their own code (ADR 051). A member's token gets no other one. So a new operation stays closed to it
// until its author has decided what a member's computer may see and change there.
var memberOperations = map[string]bool{
	"status": true, "hooks_seen": true, "ui_doctor_put": true,
	"sessions": true, "sessions_outside": true, "sessions_end": true, "succeed": true, "bind": true, "heartbeat": true, "end": true,
	"check": true, "reconcile": true, "reconcile_scoped": true, "touch": true, "touch_files": true,
	"claim": true, "claim_files": true, "claim_batch": true, "claim_resource": true, "release": true,
	"delegate_invite": true, "delegate_accept": true, "delegate_release": true,
	"messages": true, "vote_open": true, "vote_cast": true, "votes": true, "inbox": true, "inbox_receipt": true, "ack": true, "receipts": true,
	"read_body": true, "read_message_body": true, "history": true, "thread": true,
	"events": true, "validate": true, "monitor_cursor": true, "agents": true, "agents_page": true, "claims": true, "agent_presence": true,
}

func (t *transaction) authorizeMachine(p Principal, operation string, r Request) error {
	if len(p.SessionDigest) != 0 {
		return fail("forbidden", "mixed machine and console credentials")
	}
	var needsHost, selectsClient bool
	var actor string
	switch operation {
	case "forget", "merge", "merge_outside", "contact", "unalias", "policy":
		if p.Kind != OwnerPrincipal {
			return fail("forbidden", "only the owner may manage repositories")
		}
		return nil
	case "status":
	case "sessions", "sessions_outside", "sessions_end", "succeed":
		needsHost, selectsClient = true, true
	case "bind":
		needsHost, selectsClient, actor = true, true, r.Execution
	case "check", "hooks_seen", "ui_doctor_put":
		needsHost = true
	case "reconcile", "reconcile_scoped":
		needsHost = shellSession(operation, r)
		selectsClient, actor = needsHost, r.ExecutionID
	case "heartbeat", "end", "touch", "touch_files", "claim", "claim_files", "claim_batch", "claim_resource", "release",
		"delegate_invite", "delegate_accept", "delegate_release", "messages", "vote_open", "vote_cast", "votes", "inbox", "inbox_receipt", "ack",
		"receipts", "read_body", "read_message_body", "history", "thread", "events", "validate", "monitor_cursor", "agents", "agents_page", "claims", "agent_presence":
		actor = r.ExecutionID
	default:
		return fail("forbidden", "machine credentials do not authorize this operation")
	}

	var credential hostTokenBinding
	if p.Kind == HostPrincipal {
		var err error
		credential, err = t.activeTokenBinding(p.CredentialDigest)
		if err != nil {
			return err
		}
		t.boundHost = credential.host
		if credential.member != "" {
			if !memberOperations[operation] {
				return fail("forbidden", "a member's host token does not authorize this operation")
			}
			if t.scope, err = t.memberScope(credential.member, credential.host); err != nil {
				return err
			}
		}
	} else if t.s.hostTokensEnforced && operation != "status" {
		return hostBindingRequired()
	}
	use := machineUseFrom(t.ctx)
	if use != nil && operation != "status" {
		*use = MachineUse{kind: p.Kind, digest: p.CredentialDigest, binding: credential, at: t.s.clock.Now().UnixMilli()}
	}

	if needsHost {
		if r.MalformedHostEncoding || !config.ValidHostID(r.Host) {
			if t.boundHost != "" {
				return fail("bad_request", invalidHostID)
			}
		} else if t.boundHost != "" && r.Host != t.boundHost {
			if use != nil {
				use.mismatch = true
			}
			return hostMismatch()
		} else {
			use.observeHost(r.Host)
		}
	}
	// An unbound fleet directory ignores its named Execution, as before ADR 040:
	// it neither checks that one nor refuses it, so compatibility keeps 0.9.9.
	if operation == "agents" && r.All && t.boundHost == "" {
		actor = ""
	}
	if selectsClient && r.Client == "human" {
		return fail("forbidden", humanMachineActor)
	}
	if actor != "" {
		return t.authorizeMachineActor(actor)
	}
	if operation == "messages" {
		return fail("bad_request", "execution id is required")
	}
	switch operation {
	case "agents", "agents_page", "claims":
		if r.RepositoryID != "" && !t.scope.reads(r.RepositoryID) {
			return fail("not_found", "unknown repository")
		}
	}
	return nil
}

// activeTokenHost looks up the current binding by digest. An empty host is a
// legacy credential admitted in compatibility mode.
func (t *transaction) activeTokenHost(digest []byte) (string, error) {
	binding, err := t.activeTokenBinding(digest)
	return binding.host, err
}

type hostTokenBinding struct {
	name, host, observationHost string
	// member is the account that owns the token, when its repository grants limit the token.
	member string
}

// activeTokenBinding answers only for a token that works now: an account's token stops with the
// account, and is always bound to a host (ADR 051).
func (t *transaction) activeTokenBinding(digest []byte) (hostTokenBinding, error) {
	if len(digest) != sha256.Size {
		return hostTokenBinding{}, fail("unauthorized", invalidMachineToken)
	}
	var host, observation sql.NullString
	var name, owner, role string
	if err := t.row(`SELECT h.name,h.host_id,h.observation_host_id,COALESCE(h.owner_account_id,''),COALESCE(a.role,'')
 FROM HostToken h LEFT JOIN ConsoleAccount a ON a.id=h.owner_account_id AND a.disabled=0
 WHERE h.digest=? AND h.revoked_ms IS NULL`, digest).Scan(&name, &host, &observation, &owner, &role); err != nil {
		return hostTokenBinding{}, absent(err, "unauthorized", invalidMachineToken)
	}
	if (host.Valid && !config.ValidHostID(host.String)) || (!host.Valid && (t.s.hostTokensEnforced || owner != "")) {
		return hostTokenBinding{}, fail("unauthorized", invalidMachineToken)
	}
	binding := hostTokenBinding{name: name, host: host.String, observationHost: observation.String}
	if owner != "" && role != "operator" {
		if role != "member" {
			return hostTokenBinding{}, fail("unauthorized", invalidMachineToken)
		}
		binding.member = owner
	}
	return binding, nil
}

func (t *transaction) authorizeMachineActor(id string) error {
	if t.boundHost != "" {
		var repo, state string
		err := t.row("SELECT repository_id,state FROM Execution WHERE id=? AND host_id=? AND client<>'human'", id, t.boundHost).Scan(&repo, &state)
		if errors.Is(err, sql.ErrNoRows) {
			return bindingRefusal("execution_unavailable", "Execution unavailable to this credential. Run iris doctor and check the session binding.")
		}
		// One that is no longer active is refused as lost later, so its client registers again.
		if err != nil || state != "active" {
			return err
		}
		return t.scope.requireWrite(repo)
	}
	var host, client string
	if err := t.row("SELECT host_id,client FROM Execution WHERE id=?", id).Scan(&host, &client); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	if client == "human" {
		return fail("forbidden", humanMachineActor)
	}
	machineUseFrom(t.ctx).observeHost(host)
	return nil
}
