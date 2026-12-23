DROP TABLE HostEnrollment;
DROP INDEX host_token_owner;
ALTER TABLE HostToken DROP COLUMN label;
ALTER TABLE HostToken DROP COLUMN owner_account_id;
