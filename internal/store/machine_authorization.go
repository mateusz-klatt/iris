package store

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidHostID reports whether host can be enrolled for a host-bound credential.
func ValidHostID(host string) bool { return validHostID(host) }

func validHostID(host string) bool {
	if len(host) == 0 || len(host) > 255 || !utf8.ValidString(host) {
		return false
	}
	for _, r := range host {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '/' || r == '\\' || r == ':' {
			return false
		}
	}
	// Reserved names use ASCII case matching. Other valid UTF-8 is exact.
	if len(host) == utf8.RuneCountInString(host) {
		switch strings.ToLower(host) {
		case "operator", "unknown":
			return false
		}
	}
	return true
}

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
	case "sessions", "sessions_outside", "succeed":
		needsHost, selectsClient = true, true
	case "bind":
		needsHost, selectsClient, actor = true, true, r.Execution
	case "check", "hooks_seen", "ui_doctor_put":
		needsHost = true
	case "reconcile", "reconcile_scoped":
		needsHost = shellSession(operation, r)
		selectsClient, actor = needsHost, r.ExecutionID
	case "heartbeat", "end", "touch", "touch_files", "claim", "claim_files", "claim_batch", "release",
		"delegate_invite", "delegate_accept", "delegate_release", "messages", "inbox", "inbox_receipt", "ack",
		"receipts", "read_body", "read_message_body", "history", "thread", "events", "validate", "monitor_cursor", "agents", "claims", "agent_presence":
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
	} else if t.s.hostTokensEnforced && operation != "status" {
		return hostBindingRequired()
	}
	use := machineUseFrom(t.ctx)
	if use != nil && operation != "status" {
		*use = MachineUse{kind: p.Kind, digest: p.CredentialDigest, binding: credential, at: t.s.clock.Now().UnixMilli()}
	}

	if needsHost {
		if r.MalformedHostEncoding || !validHostID(r.Host) {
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
}

func (t *transaction) activeTokenBinding(digest []byte) (hostTokenBinding, error) {
	if len(digest) != sha256.Size {
		return hostTokenBinding{}, fail("unauthorized", invalidMachineToken)
	}
	var host, observation sql.NullString
	var name string
	if err := t.row("SELECT name,host_id,observation_host_id FROM HostToken WHERE digest=? AND revoked_ms IS NULL", digest).Scan(&name, &host, &observation); err != nil {
		return hostTokenBinding{}, absent(err, "unauthorized", invalidMachineToken)
	}
	if (host.Valid && !validHostID(host.String)) || (!host.Valid && t.s.hostTokensEnforced) {
		return hostTokenBinding{}, fail("unauthorized", invalidMachineToken)
	}
	return hostTokenBinding{name: name, host: host.String, observationHost: observation.String}, nil
}

func (t *transaction) authorizeMachineActor(id string) error {
	var exists bool
	if t.boundHost != "" {
		if err := t.row("SELECT EXISTS(SELECT 1 FROM Execution WHERE id=? AND host_id=? AND client<>'human')", id, t.boundHost).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return bindingRefusal("execution_unavailable", "Execution unavailable to this credential. Run iris doctor and check the session binding.")
		}
		return nil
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
