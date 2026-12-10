-- Consent stays expired after its spent nonce is pruned, even after clock rollback.
CREATE TABLE IF NOT EXISTS ConnectorRequestExpiry (
 id INTEGER NOT NULL PRIMARY KEY CHECK(id=1),
 floor_ms INTEGER NOT NULL
);
-- The floor starts at the latest time a retained credential proves: when it was issued or
-- spent. An access token lives 15 minutes and a signed request 5.
INSERT OR IGNORE INTO ConnectorRequestExpiry(id,floor_ms)
 SELECT 1,COALESCE(MAX(proven_ms),0) FROM (
 SELECT created_ms AS proven_ms FROM ConnectorGrant
 UNION ALL SELECT access_expires_ms-900000 FROM ConnectorGrant
 UNION ALL SELECT expires_ms-900000 FROM ConnectorAccessHistory
 UNION ALL SELECT created_ms FROM ConnectorCode
 UNION ALL SELECT used_ms FROM ConnectorCode
 UNION ALL SELECT created_ms FROM ConnectorRefresh
 UNION ALL SELECT spent_ms FROM ConnectorRefresh
 UNION ALL SELECT expires_ms-300000 FROM ConnectorRequestUsed);
-- Earlier hubs may already have pruned a nonce without recording a floor.
-- Invalidate their signed requests. Registered clients and issued grants survive.
DELETE FROM ConnectorKey;
CREATE INDEX IF NOT EXISTS connector_refresh_grant_spent ON ConnectorRefresh(grant_id,spent_ms) WHERE spent_ms IS NOT NULL;
CREATE INDEX IF NOT EXISTS connector_grant_expiry ON ConnectorGrant(COALESCE(access_expires_ms,0));
PRAGMA user_version=40;
