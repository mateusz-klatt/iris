DROP TRIGGER IF EXISTS console_person_mail_insert;
ALTER TABLE ConsoleRevision DROP COLUMN person_mail;
DROP TRIGGER console_revision_agent_update;
CREATE TRIGGER console_revision_agent_update AFTER UPDATE OF repository_id,slot,name,retired_ms ON Agent BEGIN
 INSERT INTO ConsoleRepositoryChange SELECT OLD.repository_id UNION SELECT NEW.repository_id;
END;
ALTER TABLE Agent DROP COLUMN tone;
ALTER TABLE Agent DROP COLUMN label;
