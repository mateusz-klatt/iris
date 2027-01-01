package store

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
)

// A noteCaller belongs to the transaction that verified the credential.
// The session or grant also supplies t.console, and the grant t.connector.
type noteCaller struct {
	kind                     PrincipalKind
	host, member, credential string
}

type noteAccess struct {
	owner                noteOwner
	author               noteAuthor
	canRecord, canManage bool
	generation, rateKey  string
	sharing              string
	sharingReview        bool
}

// Check the credential before interpreting the request. Host and connector
// credentials can never act as a browser, even for an operator's account.
func (t *transaction) noteCredential(p Principal, operation string) (noteCaller, error) {
	c := noteCaller{kind: p.Kind}
	switch p.Kind {
	case ConsolePrincipal:
		account, err := t.connectorPerson(p)
		if err != nil {
			return noteCaller{}, err
		}
		t.console = &account
		return c, nil
	case OwnerPrincipal:
		return noteCaller{}, hostBindingRequired()
	case HostPrincipal:
		if len(p.SessionDigest) != 0 {
			return noteCaller{}, fail("forbidden", "mixed machine and console credentials")
		}
		binding, err := t.activeTokenBinding(p.CredentialDigest)
		if err != nil {
			return noteCaller{}, err
		}
		if binding.host == "" {
			return noteCaller{}, hostBindingRequired()
		}
		// Revoked token names can be reused. Keep a separate, stable reference
		// for each credential without copying the authentication digest.
		ref := sha256.Sum256(append([]byte("iris:note:host:"), p.CredentialDigest...))
		c.host, c.member, c.credential = binding.host, binding.member, hex.EncodeToString(ref[:])
	case ConnectorPrincipal:
		if len(p.SessionDigest) != 0 || len(p.CredentialDigest) != sha256.Size || p.ConnectorResource == "" {
			return noteCaller{}, fail("unauthorized", "a connector access token is required")
		}
		grant, err := t.connectorAccess(p.CredentialDigest, p.ConnectorResource)
		if err != nil {
			return noteCaller{}, err
		}
		if !scopeHas(grant.scopes, ConnectorScopeRead) || !scopeHas(grant.scopes, "iris.handoffs.read") ||
			operation == "handoffs/record" && !scopeHas(grant.scopes, "iris.handoffs.update") {
			return noteCaller{}, fail("insufficient_scope", "the connector's scopes do not allow this")
		}
		t.connector, t.console = &grant, &grant.account
	default:
		return noteCaller{}, fail("unauthorized", "a note credential is required")
	}
	switch operation {
	case "handoffs/list", "handoffs/read", "handoffs/record":
		return c, nil
	default:
		return noteCaller{}, fail("forbidden", "a console account session is required")
	}
}

// Look up only a non-human Execution on this host. A session on another
// computer is indistinguishable from an unknown one, including after expiry.
func (t *transaction) localNoteAccess(c noteCaller, r NoteRequest) (noteAccess, error) {
	e, err := scanExecution(t.row(executionSelect+"WHERE e.id=? AND e.host_id=? AND e.client<>'human'", r.ExecutionID, c.host))
	if errors.Is(err, sql.ErrNoRows) {
		return noteAccess{}, bindingRefusal("execution_unavailable", "Execution unavailable to this credential. Run iris doctor and check the session binding.")
	}
	if err != nil {
		return noteAccess{}, err
	}
	if e.Generation != r.Generation || !e.isLive(t.s.epoch, t.s.clock.Tick()) {
		return noteAccess{}, fail("lost", "Execution lease or generation is lost; reattach the session")
	}
	if e.Outside {
		return noteAccess{}, fail("outside_git", "handoffs require a session in a repository")
	}
	return noteAccess{
		owner: noteOwner{id: e.Repo}, rateKey: "execution:" + e.ID,
		author: noteAuthor{kind: "agent", id: c.credential, display: e.Name, agentID: e.AgentID, executionID: e.ID, client: e.Client},
	}, nil
}

// The form and feature checks have passed. First decide what the actor can
// do in the project, then whether its scope is closed, then what MCP may do.
func (t *transaction) noteAccess(c noteCaller, operation string, r NoteRequest) (noteAccess, error) {
	var a noteAccess
	var err error
	accountID := c.member
	if c.kind == HostPrincipal {
		a, err = t.localNoteAccess(c, r)
		if err != nil {
			return noteAccess{}, err
		}
	} else {
		accountID = t.console.ID
		// As elsewhere, people who haven't chosen a name go by their username.
		a.author = noteAuthor{kind: "person", id: accountID, display: cmp.Or(t.console.DisplayName, t.console.Username)}
		if strings.HasPrefix(operation, "preferences/") {
			a.owner = noteOwner{id: accountID, preferences: true}
			a.canRecord, a.canManage = true, true
			a.generation, err = t.noteScopeGeneration(a.owner, operation == "preferences/purge" || operation == "preferences/purge/preview")
			if err != nil {
				return noteAccess{}, err
			}
			return a, nil
		}
		a.owner.id = r.RepositoryID
		if c.kind == ConnectorPrincipal {
			a.author.kind, a.author.connector = "assistant", t.connector.clientName
			a.rateKey = "grant:" + t.connector.grant
		}
	}

	// Look up just this grant. Excluding every outside alias also excludes
	// the shared resources record (ADR 056) and the host's own outside context,
	// where ordinary machine operations would otherwise allow a member to write.
	// A repository that has ended is unknown here too, as everywhere else.
	var mode string
	var read, update bool
	err = t.row(`SELECT COALESCE(g.mode,''),n.mcp_read,n.mcp_update,n.sharing_review
 FROM RepositoryNoteScope n LEFT JOIN ConsoleRepositoryAccess g ON g.repository_id=n.repository_id AND g.account_id=?
 WHERE n.repository_id=? AND n.pending<>'retire'
 AND NOT EXISTS(SELECT 1 FROM RepositoryAlias o WHERE o.repository_id=n.repository_id AND o.alias GLOB 'outside:*')`,
		accountID, a.owner.id).Scan(&mode, &read, &update, &a.sharingReview)
	if err != nil {
		return noteAccess{}, missing(err, "unknown repository")
	}
	if c.kind == HostPrincipal {
		if c.member != "" && mode != "rw" {
			return noteAccess{}, fail("forbidden", "this host token cannot access this repository")
		}
		a.canRecord = true
	} else {
		operator := t.console.Role == "operator"
		if !operator && mode != "ro" && mode != "rw" {
			return noteAccess{}, fail("not_found", "unknown repository")
		}
		a.canManage = operator && c.kind == ConsolePrincipal
		a.canRecord = operator || mode == "rw"
		switch operation {
		case "handoffs/list", "handoffs/read", "handoffs/history":
		case "handoffs/record":
			if !a.canRecord {
				return noteAccess{}, fail("forbidden", "a writable repository grant is required")
			}
		default: // Every other operation is an operator's, a new one too.
			if !a.canManage {
				return noteAccess{}, fail("forbidden", "only console operators may do this")
			}
		}
	}
	generation, err := t.noteScopeGeneration(a.owner, operation == "handoffs/purge" || operation == "handoffs/purge/preview")
	if err != nil {
		return noteAccess{}, err
	}
	if c.kind == ConsolePrincipal {
		switch {
		case update:
			a.sharing = "update"
		case read:
			a.sharing = "read"
		default:
			a.sharing = "off"
		}
	} else {
		if !read || operation == "handoffs/record" && !update {
			return noteAccess{}, fail("forbidden", "handoff sharing does not allow this")
		}
		a.canRecord = a.canRecord && update && (c.kind == HostPrincipal || scopeHas(t.connector.scopes, "iris.handoffs.update"))
	}
	if a.canRecord {
		a.generation = generation
	}
	return a, nil
}
