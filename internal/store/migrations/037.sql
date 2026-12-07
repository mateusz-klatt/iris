-- visible_mail counts messages a console account can see, once each, so the
-- watch can notice arrival without reading the message. It starts at 0:
-- mail already stored is not announced. The account can see a message when
-- it may read the sender's repository or a recipient's repository, the same
-- envelope search and permalinks use. Operators see every repository.
-- A delivery into a second granted repository does not count the message again.
ALTER TABLE ConsoleRevision ADD COLUMN visible_mail INTEGER NOT NULL DEFAULT 0;

DROP TRIGGER IF EXISTS console_visible_mail_message;
CREATE TRIGGER console_visible_mail_message AFTER INSERT ON Message
BEGIN
 UPDATE ConsoleRevision SET visible_mail=visible_mail+1
 WHERE account_id IN (
  SELECT account.id FROM ConsoleAccount account
  WHERE account.disabled=0 AND (
   account.role='operator'
   OR EXISTS (
    SELECT 1 FROM ConsoleRepositoryAccess g
    WHERE g.account_id=account.id
     AND g.repository_id=NEW.repository_id
     AND g.mode IN ('ro','rw'))));
END;

DROP TRIGGER IF EXISTS console_visible_mail_delivery;
CREATE TRIGGER console_visible_mail_delivery AFTER INSERT ON Delivery
BEGIN
 UPDATE ConsoleRevision SET visible_mail=visible_mail+1
 WHERE account_id IN (
  SELECT account.id FROM ConsoleAccount account
  WHERE account.disabled=0
   AND account.role<>'operator'
   AND NOT EXISTS (
    SELECT 1 FROM ConsoleRepositoryAccess g
    WHERE g.account_id=account.id
     AND g.repository_id=(SELECT repository_id FROM Message WHERE id=NEW.message_id)
     AND g.mode IN ('ro','rw'))
   AND EXISTS (
    SELECT 1 FROM ConsoleRepositoryAccess g
    WHERE g.account_id=account.id
     AND g.repository_id=(SELECT repository_id FROM Agent WHERE id=NEW.recipient_agent_id)
     AND g.mode IN ('ro','rw'))
   AND NOT EXISTS (
    SELECT 1 FROM Delivery earlier
    JOIN Agent ar ON ar.id=earlier.recipient_agent_id
    JOIN ConsoleRepositoryAccess g ON g.account_id=account.id
     AND g.repository_id=ar.repository_id
     AND g.mode IN ('ro','rw')
    WHERE earlier.message_id=NEW.message_id AND earlier.rowid<NEW.rowid));
END;

-- last_sent is MAX(created_ms) for one sender execution. The sender index
-- alone still reads each message row, body included. This index answers that
-- aggregate without those rows.
DROP INDEX IF EXISTS message_sender_created;
CREATE INDEX message_sender_created ON Message(sender_execution_id, created_ms);
PRAGMA user_version=37;
