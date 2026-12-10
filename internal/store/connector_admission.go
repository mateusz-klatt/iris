package store

import "crypto/sha256"

type connectorAccessCandidate struct {
	digest    [sha256.Size]byte
	grantID   string
	resource  string
	expiresMS int64
}

// ConnectorTokenCandidate returns the grant ID of a bearer eligible to queue
// for authentication, or an empty string. SQLite still authorizes every
// admitted request, including requests that race a grant change.
func (s *Store) ConnectorTokenCandidate(token, resource string) string {
	digest := sha256.Sum256([]byte(token))
	s.connectorAccessMu.RLock()
	candidate, ok := s.connectorAccessByDigest[digest]
	s.connectorAccessMu.RUnlock()
	if ok && candidate.resource == resource && candidate.expiresMS > max(s.clock.Now().UnixMilli(), s.connectorFloor.Load()) {
		return candidate.grantID
	}
	return ""
}

// RetainConnectorAccess forgets every admission entry for another resource. The hub calls it
// when it enables connectors: tokens of a former public URL can never be accepted again, and
// new tokens are issued only for the configured resource, so they need no memory.
func (s *Store) RetainConnectorAccess(resource string) {
	s.connectorAccessMu.Lock()
	defer s.connectorAccessMu.Unlock()
	for digest, candidate := range s.connectorAccessByDigest {
		if candidate.resource != resource {
			delete(s.connectorAccessByDigest, digest)
			delete(s.connectorAccessByGrant, candidate.grantID)
		}
	}
}

// loadConnectorAccess seeds admission after migration and any restore revocation.
func (t *transaction) loadConnectorAccess() error {
	rows, err := t.rows(`SELECT g.id,g.access_digest,g.resource,g.access_expires_ms FROM ConnectorGrant g
 JOIN ConsoleAccount a ON a.id=g.account_id WHERE g.access_expires_ms>? AND `+connectorAccountEligibleSQL, t.connectorNow())
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var grant string
		var digest []byte
		var candidate connectorAccessCandidate
		rows.Scan(&grant, &digest, &candidate.resource, &candidate.expiresMS)
		copy(candidate.digest[:], digest)
		t.setConnectorAccess(grant, &candidate)
	}
	return rows.Err()
}

func (t *transaction) setConnectorAccess(grant string, candidate *connectorAccessCandidate) {
	if t.connectorAccessChanges == nil {
		t.connectorAccessChanges = make(map[string]*connectorAccessCandidate)
	}
	t.connectorAccessChanges[grant] = candidate
}

// applyConnectorAccess runs after COMMIT, with the writer still held so two
// rotations or revocations cannot publish their admission changes out of order.
func (s *Store) applyConnectorAccess(changes map[string]*connectorAccessCandidate) {
	if len(changes) == 0 {
		return
	}
	s.connectorAccessMu.Lock()
	defer s.connectorAccessMu.Unlock()
	for grant, candidate := range changes {
		if previous, ok := s.connectorAccessByGrant[grant]; ok {
			delete(s.connectorAccessByDigest, previous)
			delete(s.connectorAccessByGrant, grant)
		}
		if candidate != nil {
			candidate.grantID = grant
			s.connectorAccessByDigest[candidate.digest] = *candidate
			s.connectorAccessByGrant[grant] = candidate.digest
		}
	}
}
