-- Mail from one person to another (ADR 046). A message may name console accounts beside or
-- instead of agents. read_ms is when that person marked it read. Nothing here widens who may
-- read the message: every query also checks the account's current access to its repository.
-- IF NOT EXISTS lets a test fixture that rewinds user_version keep the table.
CREATE TABLE IF NOT EXISTS PersonDelivery (
 message_id TEXT NOT NULL REFERENCES Message(id),
 account_id TEXT NOT NULL REFERENCES ConsoleAccount(id),
 read_ms INTEGER,
 PRIMARY KEY(message_id,account_id)
);
-- One account's deliveries, unread first: the overview counts those, and the list of threads to
-- a person holds the read ones too.
CREATE INDEX IF NOT EXISTS person_delivery_account ON PersonDelivery(account_id,read_ms,message_id);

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

-- Someone who can write to a repository is shown who can be named there, so a change of that
-- refreshes their open tabs. It is no mail: only the revision moves. Every change of access
-- updates role and disabled before it removes the grants, so this still sees the old ones; an
-- operator could be named everywhere.
DROP TRIGGER IF EXISTS console_nameable_account;
CREATE TRIGGER console_nameable_account AFTER UPDATE OF role,disabled ON ConsoleAccount BEGIN
 UPDATE ConsoleRevision SET revision=revision+1 WHERE account_id IN (
  SELECT w.account_id FROM ConsoleRepositoryAccess w WHERE w.mode='rw' AND (
   (OLD.role<>NEW.role AND 'operator' IN (OLD.role,NEW.role))
   OR (OLD.disabled<>NEW.disabled AND NEW.role='operator')
   OR w.repository_id IN (SELECT g.repository_id FROM ConsoleRepositoryAccess g WHERE g.account_id=NEW.id)));
END;
DROP TRIGGER IF EXISTS console_nameable_grant;
CREATE TRIGGER console_nameable_grant AFTER INSERT ON ConsoleRepositoryAccess BEGIN
 UPDATE ConsoleRevision SET revision=revision+1 WHERE account_id IN (
  SELECT w.account_id FROM ConsoleRepositoryAccess w WHERE w.mode='rw' AND w.repository_id=NEW.repository_id);
END;
PRAGMA user_version=42;
