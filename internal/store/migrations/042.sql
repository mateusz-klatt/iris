-- Mail from one person to another (ADR 046). A message may name console accounts beside or
-- instead of agents. read_ms is when that person marked it read. Nothing here widens who may
-- read the message: every query also checks the account's current access to its repository.
-- IF NOT EXISTS lets a test fixture that rewinds user_version keep the table.
CREATE TABLE IF NOT EXISTS PersonDelivery (
 message_id TEXT NOT NULL REFERENCES Message(id),
 account_id TEXT NOT NULL REFERENCES ConsoleAccount(id),
 thread_id TEXT NOT NULL,
 read_ms INTEGER,
 PRIMARY KEY(message_id,account_id)
);
-- One account's deliveries, unread first: the overview counts those, and the list of threads to
-- a person holds the read ones too.
CREATE INDEX IF NOT EXISTS person_delivery_account ON PersonDelivery(account_id,read_ms,message_id);
-- One account's deliveries in one thread, in the order they were stored, so that a reader with
-- little mail in a long thread does not walk it. A message never changes thread, so the copy of
-- its thread_id cannot go stale.
CREATE INDEX IF NOT EXISTS person_delivery_thread ON PersonDelivery(account_id,thread_id);

-- mail_to_you counts arrivals for one account, apart from person_mail, which counts mail to a
-- repository's shared human address. Regaining access moves neither counter, so old mail is
-- not announced twice.
ALTER TABLE ConsoleRevision ADD COLUMN mail_to_you INTEGER NOT NULL DEFAULT 0;
DROP TRIGGER IF EXISTS console_person_delivery_insert;
CREATE TRIGGER console_person_delivery_insert AFTER INSERT ON PersonDelivery BEGIN
 UPDATE ConsoleRevision SET mail_to_you=mail_to_you+1,revision=revision+1 WHERE account_id=NEW.account_id;
END;
-- A read mark concerns only its own person's open tabs.
DROP TRIGGER IF EXISTS console_person_delivery_read;
CREATE TRIGGER console_person_delivery_read AFTER UPDATE OF read_ms ON PersonDelivery BEGIN
 UPDATE ConsoleRevision SET revision=revision+1 WHERE account_id=NEW.account_id;
END;
PRAGMA user_version=42;
