DROP TRIGGER retention_sender_retired;
DROP TRIGGER retention_execution_insert;
DROP TRIGGER retention_agent_insert;
DROP TRIGGER retention_agent_move;
DROP TRIGGER retention_execution_move;
DROP TRIGGER retention_message_insert;
DROP TRIGGER retention_message_move;
DROP TRIGGER retention_delivery_insert;
DROP TRIGGER retention_delivery_move;
DROP VIEW RetentionEmptyRepository;
DROP INDEX agent_live_slot;
DROP INDEX agent_repository;
DROP INDEX retention_message_origin;
DROP INDEX retention_message_sender;
DROP INDEX retention_delivery_recipient;
DROP TRIGGER console_revision_agent_update;
CREATE TRIGGER console_revision_agent_update AFTER UPDATE ON Agent BEGIN
 INSERT INTO ConsoleRepositoryChange SELECT OLD.repository_id UNION SELECT NEW.repository_id;
END;
DROP TRIGGER console_revision_repository_update;
CREATE TRIGGER console_revision_repository_update AFTER UPDATE ON Repository BEGIN
 INSERT INTO ConsoleRepositoryChange SELECT OLD.id UNION SELECT NEW.id;
END;
ALTER TABLE Repository DROP COLUMN empty_since_ms;
ALTER TABLE Agent DROP COLUMN retired_ms;
ALTER TABLE Agent DROP COLUMN latest_terminal_state;
ALTER TABLE Agent DROP COLUMN latest_terminal_ms;
CREATE UNIQUE INDEX legacy_agent_slot ON Agent(repository_id,host,client,worktree,slot);
