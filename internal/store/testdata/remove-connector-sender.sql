DROP TRIGGER IF EXISTS connector_authorship_insert;
DROP TRIGGER IF EXISTS connector_authorship_immutable;
ALTER TABLE Message DROP COLUMN sender_connector;
