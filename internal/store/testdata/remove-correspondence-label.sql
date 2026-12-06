DROP TRIGGER console_authorship_immutable;
CREATE TRIGGER console_authorship_immutable BEFORE UPDATE OF sender_account_id,sender_username,sender_display_name ON Message
 WHEN OLD.sender_account_id IS NOT NEW.sender_account_id OR OLD.sender_username IS NOT NEW.sender_username
 OR OLD.sender_display_name IS NOT NEW.sender_display_name
 BEGIN SELECT RAISE(ABORT,'console authorship is immutable'); END;
ALTER TABLE Message DROP COLUMN sender_correspondence_locale;
