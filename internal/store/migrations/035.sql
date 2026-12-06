-- ADR 014 amendment (#556): freeze the account's correspondence language on
-- the message, the same way username and display name are frozen. Older rows
-- and messages with no preference stay NULL. The value is a label, not authority.
-- A locale requires an account, and an attributed message stores NULL rather than ''.
ALTER TABLE Message ADD COLUMN sender_correspondence_locale TEXT;
DROP TRIGGER IF EXISTS console_authorship_insert;
CREATE TRIGGER console_authorship_insert BEFORE INSERT ON Message
 WHEN NOT ((NEW.sender_account_id IS NULL AND NEW.sender_username IS NULL AND NEW.sender_display_name IS NULL AND NEW.sender_correspondence_locale IS NULL)
 OR (NEW.sender_account_id IS NOT NULL AND NEW.sender_username IS NOT NULL AND NEW.sender_display_name IS NOT NULL AND (NEW.sender_correspondence_locale IS NULL OR NEW.sender_correspondence_locale<>'')))
 BEGIN SELECT RAISE(ABORT,'incomplete console authorship'); END;
DROP TRIGGER IF EXISTS console_authorship_immutable;
CREATE TRIGGER console_authorship_immutable BEFORE UPDATE OF sender_account_id,sender_username,sender_display_name,sender_correspondence_locale ON Message
 WHEN OLD.sender_account_id IS NOT NEW.sender_account_id OR OLD.sender_username IS NOT NEW.sender_username
 OR OLD.sender_display_name IS NOT NEW.sender_display_name
 OR OLD.sender_correspondence_locale IS NOT NEW.sender_correspondence_locale
 BEGIN SELECT RAISE(ABORT,'console authorship is immutable'); END;
PRAGMA user_version=35;
