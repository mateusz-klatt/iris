CREATE TABLE ClaimDelegation (
 parent_execution_id TEXT NOT NULL REFERENCES Execution(id) ON DELETE CASCADE,
 delegate_execution_id TEXT NOT NULL REFERENCES Execution(id) ON DELETE CASCADE,
 invitation_hash TEXT NOT NULL UNIQUE,
 release_hash TEXT NOT NULL,
 expires_ms INTEGER NOT NULL,
 accepted INTEGER NOT NULL DEFAULT 0 CHECK (accepted IN (0,1)),
 CHECK (parent_execution_id <> delegate_execution_id),
 PRIMARY KEY (parent_execution_id, delegate_execution_id)
);
CREATE UNIQUE INDEX claim_delegation_accepted ON ClaimDelegation(delegate_execution_id) WHERE accepted=1;
CREATE INDEX claim_delegation_delegate ON ClaimDelegation(delegate_execution_id);
PRAGMA user_version=32;
