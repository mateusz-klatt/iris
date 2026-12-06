-- An agent's console label and tone (ADR 043). Both stay empty until set.
-- person_mail counts deliveries to a person's agent so the console can
-- notice mail without reading it. Migration 035 is a parallel change.
ALTER TABLE Agent ADD COLUMN label TEXT NOT NULL DEFAULT '';
ALTER TABLE Agent ADD COLUMN tone TEXT NOT NULL DEFAULT '' CHECK(tone IN ('','chime','low','high','soft','click','double','rising','falling','knock','pulse','bell','sparkle'));

DROP TRIGGER console_revision_agent_update;
CREATE TRIGGER console_revision_agent_update AFTER UPDATE OF repository_id,slot,name,retired_ms,label,tone ON Agent BEGIN
 INSERT INTO ConsoleRepositoryChange SELECT OLD.repository_id UNION SELECT NEW.repository_id;
END;

ALTER TABLE ConsoleRevision ADD COLUMN person_mail INTEGER NOT NULL DEFAULT 0;
DROP TRIGGER IF EXISTS console_person_mail_insert;
CREATE TRIGGER console_person_mail_insert AFTER INSERT ON Delivery
WHEN (SELECT client FROM Agent WHERE id=NEW.recipient_agent_id)='human'
BEGIN
 UPDATE ConsoleRevision SET person_mail=person_mail+1
 WHERE account_id IN (
  SELECT account.id FROM ConsoleAccount account
  WHERE account.disabled=0 AND (
   account.role='operator'
   OR EXISTS (
    SELECT 1 FROM ConsoleRepositoryAccess g
    WHERE g.account_id=account.id
     AND g.repository_id=(SELECT repository_id FROM Agent WHERE id=NEW.recipient_agent_id)
     AND g.mode IN ('ro','rw'))));
END;
PRAGMA user_version=36;
