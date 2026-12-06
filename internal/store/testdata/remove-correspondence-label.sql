DROP TRIGGER console_authorship_insert;
DROP TRIGGER console_authorship_immutable;
CREATE TRIGGER console_authorship_insert BEFORE INSERT ON Message
 WHEN NOT ((NEW.sender_account_id IS NULL AND NEW.sender_username IS NULL AND NEW.sender_display_name IS NULL)
 OR (NEW.sender_account_id IS NOT NULL AND NEW.sender_username IS NOT NULL AND NEW.sender_display_name IS NOT NULL))
 BEGIN SELECT RAISE(ABORT,'incomplete console authorship'); END;
CREATE TRIGGER console_authorship_immutable BEFORE UPDATE OF sender_account_id,sender_username,sender_display_name ON Message
 WHEN OLD.sender_account_id IS NOT NEW.sender_account_id OR OLD.sender_username IS NOT NEW.sender_username
 OR OLD.sender_display_name IS NOT NEW.sender_display_name
 BEGIN SELECT RAISE(ABORT,'console authorship is immutable'); END;
ALTER TABLE Message DROP COLUMN sender_correspondence_locale;
