-- ADR 040: existing credentials are unbound until an owner issues a replacement.
ALTER TABLE HostToken ADD COLUMN host_id TEXT;
ALTER TABLE HostToken ADD COLUMN observation_host_id TEXT;
ALTER TABLE HostToken ADD COLUMN legacy_use_ms INTEGER;
ALTER TABLE HostToken ADD COLUMN observed_mismatch_ms INTEGER;
ALTER TABLE HostToken ADD COLUMN denied_mismatch_ms INTEGER;

CREATE TABLE HostTokenPolicy (
 id INTEGER PRIMARY KEY CHECK(id=1),
 mode TEXT NOT NULL CHECK(mode IN ('compatibility','enforced')),
 owner_legacy_use_ms INTEGER
);
INSERT INTO HostTokenPolicy(id,mode) VALUES(1,'compatibility');
PRAGMA user_version=34;
