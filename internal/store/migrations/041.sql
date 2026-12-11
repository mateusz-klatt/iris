-- ADR 045 slice 4: freeze the name of the assistant a person sent a message through, as 017
-- freezes the person. NULL means that the message did not come through a connector. The name is
-- a label, not authority. It needs a person, and is stored as NULL rather than ''.
ALTER TABLE Message ADD COLUMN sender_connector TEXT;
CREATE TRIGGER connector_authorship_insert BEFORE INSERT ON Message
 WHEN NEW.sender_connector IS NOT NULL AND (NEW.sender_account_id IS NULL OR NEW.sender_connector='')
 BEGIN SELECT RAISE(ABORT,'incomplete connector authorship'); END;
CREATE TRIGGER connector_authorship_immutable BEFORE UPDATE OF sender_connector ON Message
 WHEN OLD.sender_connector IS NOT NEW.sender_connector
 BEGIN SELECT RAISE(ABORT,'connector authorship is immutable'); END;
PRAGMA user_version=41;
