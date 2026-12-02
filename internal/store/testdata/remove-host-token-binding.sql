DROP TABLE HostTokenPolicy;
ALTER TABLE HostToken DROP COLUMN denied_mismatch_ms;
ALTER TABLE HostToken DROP COLUMN observed_mismatch_ms;
ALTER TABLE HostToken DROP COLUMN legacy_use_ms;
ALTER TABLE HostToken DROP COLUMN observation_host_id;
ALTER TABLE HostToken DROP COLUMN host_id;
