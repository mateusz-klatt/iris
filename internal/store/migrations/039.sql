-- ADR 045 uses SHA-256 digests for generated client secrets. An Argon2id
-- record cannot be converted, so upgrading revokes its grants and requires
-- the owner to register the client again.
DROP TABLE ConnectorRequest;
DELETE FROM ConnectorCode;
DELETE FROM ConnectorRefresh;
DELETE FROM ConnectorGrant;
DROP TABLE ConnectorClient;

CREATE TABLE ConnectorClient (
 id TEXT NOT NULL PRIMARY KEY,
 name TEXT NOT NULL,
 secret_digest BLOB NOT NULL CHECK(length(secret_digest)=32),
 auth_method TEXT NOT NULL CHECK(auth_method IN ('client_secret_basic','client_secret_post')),
 redirect_uris TEXT NOT NULL,
 created_ms INTEGER NOT NULL
);

-- IF NOT EXISTS permits test fixtures to rewind user_version while keeping
-- tables and indexes outside the feature they are testing.
CREATE TABLE IF NOT EXISTS ConnectorKey (
 id INTEGER NOT NULL PRIMARY KEY CHECK(id=1),
 key BLOB NOT NULL CHECK(length(key)=32)
);
CREATE TABLE IF NOT EXISTS ConnectorRequestUsed (
 nonce BLOB NOT NULL PRIMARY KEY CHECK(length(nonce)=16),
 expires_ms INTEGER NOT NULL
);

-- A refresh replaces the current access token. Its predecessor remains
-- addressable for revocation only, until its original expiry.
CREATE TABLE IF NOT EXISTS ConnectorAccessHistory (
 digest BLOB NOT NULL PRIMARY KEY CHECK(length(digest)=32),
 grant_id TEXT NOT NULL REFERENCES ConnectorGrant(id) ON DELETE CASCADE,
 expires_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS connector_access_history_grant ON ConnectorAccessHistory(grant_id);
CREATE INDEX IF NOT EXISTS connector_access_history_expiry ON ConnectorAccessHistory(expires_ms);
CREATE INDEX IF NOT EXISTS connector_request_used_expiry ON ConnectorRequestUsed(expires_ms);
CREATE INDEX IF NOT EXISTS connector_code_expiry ON ConnectorCode(expires_ms);
CREATE INDEX IF NOT EXISTS connector_refresh_expiry ON ConnectorRefresh(expires_ms);
CREATE INDEX IF NOT EXISTS connector_refresh_unspent_grant ON ConnectorRefresh(grant_id,expires_ms) WHERE spent_ms IS NULL;
PRAGMA user_version=39;
