package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

type stoppedNoteAccessReview struct {
	Rights      []StoppedNoteRight
	Fingerprint string
}

// Personal notes only use the selected account's console rights. Handoffs
// also depend on global operators, their hosts, fleet hosts, and the grants
// of people who can reach the project. Include the ownership of a selected
// alias even when a different repository also holds it.
const stoppedNoteAccessSQL = `WITH
 reviewed_repos(id) AS (SELECT value FROM json_each(?1) WHERE type='text'),
 reviewed_people(id) AS (SELECT value FROM json_each(?2) WHERE type='text'),
 project_grants AS (
  SELECT account_id,repository_id,mode FROM ConsoleRepositoryAccess
  WHERE repository_id IN reviewed_repos
 ),
 project_operators(id) AS (
  SELECT id FROM ConsoleAccount WHERE role='operator' AND EXISTS(SELECT 1 FROM reviewed_repos)
 ),
 project_people(id) AS (
  SELECT id FROM project_operators UNION SELECT account_id FROM project_grants
 ),
 project_hosts(id) AS (
  SELECT id FROM project_operators UNION SELECT account_id FROM project_grants WHERE mode='rw'
 ),
 reviewed_aliases(alias) AS (
  SELECT alias FROM RepositoryAlias WHERE repository_id IN reviewed_repos
 ),
 rights(kind,id,related,access,metadata,credential,alias,name) AS (
  SELECT 'repository',r.id,'','handoff',json_array(hex(r.root_commit),s.mcp_read,s.mcp_update,s.sharing_review),NULL,'',''
   FROM Repository r JOIN RepositoryNoteScope s ON s.repository_id=r.id WHERE r.id IN reviewed_repos
  UNION ALL
  SELECT 'alias',a.repository_id,'','',json_array(hex(a.alias),hex(r.root_commit),s.pending,
   EXISTS(SELECT 1 FROM RepositoryAlias o WHERE o.repository_id=r.id AND o.alias GLOB 'outside:*')),NULL,a.alias,''
   FROM RepositoryAlias a JOIN Repository r ON r.id=a.repository_id
   JOIN RepositoryNoteScope s ON s.repository_id=r.id WHERE a.alias IN reviewed_aliases
  UNION ALL
  SELECT 'repository_grant',account_id,repository_id,mode,'',NULL,'','' FROM project_grants
  UNION ALL
  SELECT 'account',id,'',CASE WHEN disabled THEN role||' (disabled)' ELSE role END,
   json_array(auth_version,edit_revision),NULL,'',username FROM ConsoleAccount
   WHERE id IN project_people OR id IN reviewed_people
  UNION ALL
  SELECT 'host_token','',coalesce(owner_account_id,''),CASE WHEN revoked_ms IS NULL THEN 'bound' ELSE 'revoked' END,
   json_array(hex(host_id),created_ms,revoked_ms),digest,'',name FROM HostToken
   WHERE host_id IS NOT NULL AND host_id<>'' AND EXISTS(SELECT 1 FROM reviewed_repos)
   AND (owner_account_id IS NULL OR owner_account_id IN project_hosts)
  UNION ALL
  SELECT 'connector_grant',g.id,g.account_id,
   CASE WHEN instr(' '||g.scopes||' ',' iris.handoffs.update ')>0 THEN 'handoff update consent' ELSE 'handoff read consent' END,
   json_array(g.client_id,c.owner_account_id,hex(g.resource),g.scopes,g.access_scopes,g.access_expires_ms,g.access_digest IS NOT NULL),NULL,'',''
   FROM ConnectorGrant g JOIN ConnectorClient c ON c.id=g.client_id WHERE g.account_id IN project_people
   AND (instr(' '||g.scopes||' ',' iris.handoffs.read ')>0 OR instr(' '||g.access_scopes||' ',' iris.handoffs.read ')>0)
 )
 SELECT kind,id,related,access,metadata,credential,alias,name FROM rights
 ORDER BY kind,id,related,access,metadata,credential`

func (t *transaction) stoppedNoteAccess(repositoryIDs, accountIDs []string) (stoppedNoteAccessReview, error) {
	repos, _ := json.Marshal(repositoryIDs) // String slices always marshal.
	accounts, _ := json.Marshal(accountIDs)
	rows, err := t.rows(stoppedNoteAccessSQL, string(repos), string(accounts))
	if err != nil {
		return stoppedNoteAccessReview{}, err
	}
	defer func() { _ = rows.Close() }()

	digest := sha256.New()
	// Require a new preview from versions that did not show aliases.
	_, _ = digest.Write([]byte("iris:stopped-note-access:v2\n"))
	var review stoppedNoteAccessReview
	for rows.Next() {
		var right StoppedNoteRight
		var related, metadata, alias string
		var credential []byte
		rows.Scan(&right.Kind, &right.ID, &related, &right.Access, &metadata, &credential, &alias, &right.Name)
		if right.Kind == "host_token" {
			// A name can be reused even within the same millisecond. Use
			// the opaque note-author identity, never the token digest.
			ref := sha256.Sum256(append([]byte("iris:note:host:"), credential...))
			right.ID = hex.EncodeToString(ref[:])
		}
		// Quoting preserves field boundaries and exact values, including
		// any untrusted repository alias or connector resource.
		_, _ = fmt.Fprintf(digest, "%q %q %q %q %q %q\n", right.Kind, right.ID, related, right.Access, metadata, right.Name)
		if right.Kind == "alias" {
			right.Access = stoppedNoteAliasLabel(alias)
		}
		if right.Access != "" {
			if related != "" {
				right.Access += " " + related
			}
			review.Rights = append(review.Rights, right)
		}
	}
	if err := rows.Err(); err != nil {
		return stoppedNoteAccessReview{}, err
	}
	review.Fingerprint = hex.EncodeToString(digest.Sum(nil))
	return review, nil
}

// The owner can read an ordinary network remote after credential redaction.
// Other aliases can contain private paths or arbitrary text. Give each a
// stable reference so the same alias is recognizable across repositories.
func stoppedNoteAliasLabel(alias string) string {
	kind, _, _ := strings.Cut(alias, ":")
	switch kind {
	case "remote":
		visible := strings.TrimPrefix(shownAlias(alias, 0, false), "remote:")
		if !strings.Contains(visible, "://") {
			// Stored remote aliases usually have the form host[:port]/path.
			// The synthetic scheme must not hide a port in that spelling.
			candidate := "https://" + visible
			if u, err := url.Parse(candidate); err == nil && remoteAlias(candidate) != "" && !strings.ContainsAny(u.Path, "?#") {
				return "remote:" + u.Host + u.EscapedPath()
			}
		}
		if remote := remoteAlias(visible); remote != "" && !strings.ContainsAny(remote, "?#") {
			return remote
		}
	case "local", "gitdir", "checkout", "clone", "root", "isolated", "outside":
	default:
		kind = "other"
	}
	ref := sha256.Sum256(append([]byte("iris:stopped-note-alias:v1\x00"), alias...))
	return fmt.Sprintf("%s ref %x", kind, ref)
}
