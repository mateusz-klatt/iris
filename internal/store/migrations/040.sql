-- Consent stays expired after its spent nonce is pruned, even after clock rollback.
CREATE TABLE IF NOT EXISTS ConnectorRequestExpiry (
 id INTEGER NOT NULL PRIMARY KEY CHECK(id=1),
 floor_ms INTEGER NOT NULL
);
INSERT OR IGNORE INTO ConnectorRequestExpiry(id,floor_ms) VALUES(1,0);
-- Earlier hubs may already have pruned a nonce without recording a floor.
-- Invalidate their signed requests. Registered clients and issued grants survive.
DELETE FROM ConnectorKey;
CREATE INDEX IF NOT EXISTS connector_refresh_grant_spent ON ConnectorRefresh(grant_id,spent_ms) WHERE spent_ms IS NOT NULL;
CREATE INDEX IF NOT EXISTS connector_grant_expiry ON ConnectorGrant(COALESCE(access_expires_ms,0));
PRAGMA user_version=40;
