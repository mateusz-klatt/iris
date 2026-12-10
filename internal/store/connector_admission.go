package store

import "crypto/sha256"

type connectorAccessCandidate struct {
	digest    [sha256.Size]byte
	resource  string
	expiresMS int64
}

// ConnectorTokenCandidate excludes unknown, expired and wrong-audience
// bearers before they can compete for a read connection. SQLite still authorizes
// every admitted request, including requests that race a grant change.
func (s *Store) ConnectorTokenCandidate(token, resource string) bool {
	digest := sha256.Sum256([]byte(token))
	s.connectorAccessMu.RLock()
	candidate, ok := s.connectorAccessByDigest[digest]
	s.connectorAccessMu.RUnlock()
	return ok && candidate.resource == resource && candidate.expiresMS > s.clock.Now().UnixMilli()
}

// loadConnectorAccess seeds admission after migration and any restore revocation.
func (t *transaction) loadConnectorAccess() error {
	rows, err := t.rows("SELECT id,access_digest,resource,access_expires_ms FROM ConnectorGrant WHERE access_expires_ms>?", t.s.clock.Now().UnixMilli())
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
			s.connectorAccessByDigest[candidate.digest] = *candidate
			s.connectorAccessByGrant[grant] = candidate.digest
		}
	}
}
