-- The remote MCP connector's OAuth records (ADR 045). A connector acts as the
-- console account that approved it. Client secrets, tokens and codes are random
-- and stored only as SHA-256 digests. Revoking a grant deletes it with its codes
-- and refresh tokens, so a revoked credential is simply unknown. IF NOT EXISTS
-- lets a test fixture that rewinds the version below 38 reopen without dropping
-- these tables first.
CREATE TABLE IF NOT EXISTS ConnectorClient (
 id TEXT NOT NULL PRIMARY KEY,
 name TEXT NOT NULL,
 secret_digest BLOB NOT NULL CHECK(length(secret_digest)=32),
 auth_method TEXT NOT NULL CHECK(auth_method IN ('client_secret_basic','client_secret_post')),
 -- A JSON array of the exact registered redirect URIs.
 redirect_uris TEXT NOT NULL,
 created_ms INTEGER NOT NULL
);

-- access_digest is the grant's one current access token. A refresh replaces it.
CREATE TABLE IF NOT EXISTS ConnectorGrant (
 id TEXT NOT NULL PRIMARY KEY,
 client_id TEXT NOT NULL REFERENCES ConnectorClient(id),
 account_id TEXT NOT NULL REFERENCES ConsoleAccount(id),
 scopes TEXT NOT NULL,
 resource TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 access_digest BLOB UNIQUE CHECK(access_digest IS NULL OR length(access_digest)=32),
 access_scopes TEXT NOT NULL DEFAULT '',
 access_expires_ms INTEGER
);
CREATE INDEX IF NOT EXISTS connector_grant_account ON ConnectorGrant(account_id);
CREATE INDEX IF NOT EXISTS connector_grant_client ON ConnectorGrant(client_id);

-- The authorization endpoint stores nothing: it signs the request with this key
-- and the console sends the signed value back. The hub writes the one row when it
-- starts, and a restore replaces it.
CREATE TABLE IF NOT EXISTS ConnectorKey (
 id INTEGER NOT NULL PRIMARY KEY CHECK(id=1),
 key BLOB NOT NULL CHECK(length(key)=32)
);

-- The nonce of each signed request a person decided, until the request expires,
-- so one request cannot be decided twice.
CREATE TABLE IF NOT EXISTS ConnectorRequestUsed (
 nonce BLOB NOT NULL PRIMARY KEY CHECK(length(nonce)=16),
 expires_ms INTEGER NOT NULL
);

-- A code stays after its first use until it expires, so a second use is seen.
CREATE TABLE IF NOT EXISTS ConnectorCode (
 digest BLOB NOT NULL PRIMARY KEY CHECK(length(digest)=32),
 grant_id TEXT NOT NULL REFERENCES ConnectorGrant(id),
 redirect_uri TEXT NOT NULL,
 code_challenge TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 expires_ms INTEGER NOT NULL CHECK(expires_ms>created_ms),
 used_ms INTEGER
);
CREATE INDEX IF NOT EXISTS connector_code_grant ON ConnectorCode(grant_id);

-- A spent refresh token stays until it expires, so its reuse is seen.
CREATE TABLE IF NOT EXISTS ConnectorRefresh (
 digest BLOB NOT NULL PRIMARY KEY CHECK(length(digest)=32),
 grant_id TEXT NOT NULL REFERENCES ConnectorGrant(id),
 created_ms INTEGER NOT NULL,
 expires_ms INTEGER NOT NULL CHECK(expires_ms>created_ms),
 spent_ms INTEGER
);
CREATE INDEX IF NOT EXISTS connector_refresh_grant ON ConnectorRefresh(grant_id);
PRAGMA user_version=38;
