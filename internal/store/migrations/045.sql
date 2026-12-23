-- ADR 050: a signed-in person may register a connector client that only their own account can
-- use. NULL is a client shared across the hub, which only the hub's owner registers. The reference
-- has no ON DELETE action, so deleting an account can never turn its clients into shared ones.
-- An older hub does not read this column and would let any account approve a personal client, so a
-- rollback past this version starts from the backup made before the upgrade.
ALTER TABLE ConnectorClient ADD COLUMN owner_account_id TEXT REFERENCES ConsoleAccount(id);
CREATE INDEX IF NOT EXISTS connector_client_owner
 ON ConnectorClient(owner_account_id) WHERE owner_account_id IS NOT NULL;
PRAGMA user_version=45;
