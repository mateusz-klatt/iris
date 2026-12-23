-- A host token can belong to a console account (ADR 051). It then reaches only what the account may
-- reach, while one without an owner keeps the whole hub. The reference has no ON DELETE rule, so
-- nothing can turn the first kind into the second.
ALTER TABLE HostToken ADD COLUMN owner_account_id TEXT REFERENCES ConsoleAccount(id);
ALTER TABLE HostToken ADD COLUMN label TEXT;
CREATE INDEX host_token_owner ON HostToken(owner_account_id) WHERE owner_account_id IS NOT NULL;
-- A code that a person enters on a computer to give it such a token. Only its digest is stored.
CREATE TABLE HostEnrollment (
 id TEXT NOT NULL UNIQUE,
 digest BLOB NOT NULL PRIMARY KEY CHECK(length(digest)=32),
 owner_account_id TEXT NOT NULL REFERENCES ConsoleAccount(id),
 host_id TEXT NOT NULL,
 token_name TEXT NOT NULL,
 label TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 expires_ms INTEGER NOT NULL,
 used_ms INTEGER
);
CREATE INDEX host_enrollment_owner ON HostEnrollment(owner_account_id);
CREATE INDEX host_enrollment_expiry ON HostEnrollment(expires_ms);
PRAGMA user_version=46;
