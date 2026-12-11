DROP TRIGGER IF EXISTS console_nameable_account;
DROP TRIGGER IF EXISTS console_nameable_grant;
DROP TABLE IF EXISTS PersonDelivery;
ALTER TABLE ConsoleRevision DROP COLUMN mail_to_you;
DROP INDEX IF EXISTS message_sender_created;
DROP TRIGGER IF EXISTS console_visible_mail_message;
DROP TRIGGER IF EXISTS console_visible_mail_delivery;
ALTER TABLE ConsoleRevision DROP COLUMN visible_mail;
