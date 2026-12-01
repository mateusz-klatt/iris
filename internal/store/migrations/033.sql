-- ADR 006: keep the latest terminal transition and release slot keys on retirement.
-- Rebuild Agent without changing any of its referenced ids. Defer DROP's foreign-key
-- checks until the replacement is installed, then verify the resulting graph before
-- clearing the deferred violations from the intermediate DROP.
PRAGMA defer_foreign_keys=ON;
PRAGMA legacy_alter_table=ON;
CREATE TABLE AgentNext (
 id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, repository_id TEXT NOT NULL REFERENCES Repository(id),
 host TEXT NOT NULL, client TEXT NOT NULL, worktree TEXT NOT NULL, slot INTEGER NOT NULL,
 latest_terminal_state TEXT CHECK(latest_terminal_state IN ('lost','ended')), latest_terminal_ms INTEGER,
 retired_ms INTEGER
);
INSERT INTO AgentNext(id,name,repository_id,host,client,worktree,slot)
 SELECT id,name,repository_id,host,client,worktree,slot FROM Agent;
DROP TABLE Agent;
ALTER TABLE AgentNext RENAME TO Agent;
PRAGMA legacy_alter_table=OFF;
CREATE TEMP TABLE AgentRetentionFKCheck(violations INTEGER CHECK(violations=0));
INSERT INTO AgentRetentionFKCheck SELECT COUNT(*) FROM pragma_foreign_key_check;
DROP TABLE AgentRetentionFKCheck;
PRAGMA defer_foreign_keys=OFF;

CREATE UNIQUE INDEX agent_live_slot ON Agent(repository_id,host,client,worktree,slot) WHERE retired_ms IS NULL;
CREATE INDEX agent_repository ON Agent(repository_id);
CREATE INDEX retention_message_origin ON Message(repository_id);
CREATE INDEX retention_message_sender ON Message(sender_execution_id);
CREATE INDEX retention_delivery_recipient ON Delivery(recipient_agent_id);
ALTER TABLE Repository ADD COLUMN empty_since_ms INTEGER;

-- The empty-since clock is internal maintenance, outside console projections.
DROP TRIGGER console_revision_repository_update;
CREATE TRIGGER console_revision_repository_update AFTER UPDATE OF id,case_policy,root_commit,conflict_action,name,contact_agent_id,auto_claim_scope ON Repository BEGIN
 INSERT INTO ConsoleRepositoryChange SELECT OLD.id UNION SELECT NEW.id;
END;

-- A tombstone alone does not interrupt an empty interval. Mail counts in both its
-- origin and its participants' repositories, even when a thread crosses repositories.
CREATE VIEW RetentionEmptyRepository AS
 SELECT r.id FROM Repository r
 WHERE NOT EXISTS (SELECT 1 FROM Agent a WHERE a.repository_id=r.id AND a.retired_ms IS NULL)
 AND NOT EXISTS (SELECT 1 FROM Message m WHERE m.repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Execution x JOIN Message m ON m.sender_execution_id=x.id WHERE x.repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Agent a JOIN Execution x ON x.agent_id=a.id JOIN Message m ON m.sender_execution_id=x.id WHERE a.repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Agent a JOIN Delivery d ON d.recipient_agent_id=a.id WHERE a.repository_id=r.id);

CREATE TRIGGER retention_execution_insert AFTER INSERT ON Execution BEGIN
 SELECT RAISE(ABORT,'retired Agent cannot receive a new Execution')
 WHERE EXISTS(SELECT 1 FROM Agent WHERE id=NEW.agent_id AND retired_ms IS NOT NULL);
 UPDATE Agent SET latest_terminal_state=NULL,latest_terminal_ms=NULL
 WHERE id=NEW.agent_id AND latest_terminal_state IS NOT NULL;
END;
CREATE TRIGGER retention_agent_insert AFTER INSERT ON Agent WHEN NEW.retired_ms IS NULL BEGIN
 UPDATE Repository SET empty_since_ms=NULL WHERE id=NEW.repository_id AND empty_since_ms IS NOT NULL;
END;
CREATE TRIGGER retention_agent_move AFTER UPDATE OF repository_id ON Agent WHEN OLD.repository_id<>NEW.repository_id BEGIN
 UPDATE Repository SET empty_since_ms=NULL
 WHERE id=NEW.repository_id AND empty_since_ms IS NOT NULL AND id NOT IN (SELECT id FROM RetentionEmptyRepository);
END;
CREATE TRIGGER retention_execution_move AFTER UPDATE OF repository_id ON Execution WHEN OLD.repository_id<>NEW.repository_id BEGIN
 UPDATE Repository SET empty_since_ms=NULL
 WHERE id=NEW.repository_id AND empty_since_ms IS NOT NULL
 AND EXISTS(SELECT 1 FROM Message WHERE sender_execution_id=NEW.id);
END;
CREATE TRIGGER retention_message_insert AFTER INSERT ON Message BEGIN
 UPDATE Repository SET empty_since_ms=NULL WHERE empty_since_ms IS NOT NULL AND
 (id=NEW.repository_id OR id IN (SELECT x.repository_id FROM Execution x WHERE x.id=NEW.sender_execution_id)
 OR id IN (SELECT a.repository_id FROM Agent a JOIN Execution x ON x.agent_id=a.id WHERE x.id=NEW.sender_execution_id));
END;
CREATE TRIGGER retention_message_move AFTER UPDATE OF repository_id ON Message WHEN OLD.repository_id IS NOT NEW.repository_id BEGIN
 UPDATE Repository SET empty_since_ms=NULL WHERE id=NEW.repository_id AND empty_since_ms IS NOT NULL;
END;
CREATE TRIGGER retention_delivery_insert AFTER INSERT ON Delivery BEGIN
 UPDATE Repository SET empty_since_ms=NULL WHERE empty_since_ms IS NOT NULL
 AND id=(SELECT repository_id FROM Agent WHERE id=NEW.recipient_agent_id);
END;
CREATE TRIGGER retention_delivery_move AFTER UPDATE OF recipient_agent_id ON Delivery
 WHEN OLD.recipient_agent_id<>NEW.recipient_agent_id BEGIN
 UPDATE Repository SET empty_since_ms=NULL WHERE empty_since_ms IS NOT NULL
 AND id=(SELECT repository_id FROM Agent WHERE id=NEW.recipient_agent_id);
END;

-- Reinstall the Agent's triggers, dropped with the original table. Terminal
-- evidence alone is invisible to the console. A retired sender's label can also
-- change in the recipient repository of a cross-repository message.
CREATE TRIGGER console_operation_recipient_delete BEFORE DELETE ON Agent BEGIN
 UPDATE ConsoleOperation SET tombstone=1,result_json=NULL
 WHERE EXISTS(SELECT 1 FROM json_each(recipient_ids_json) WHERE value=OLD.id);
END;
CREATE TRIGGER console_revision_agent_insert AFTER INSERT ON Agent BEGIN
 INSERT INTO ConsoleRepositoryChange SELECT NEW.repository_id;
END;
CREATE TRIGGER console_revision_agent_update AFTER UPDATE OF repository_id,slot,name,retired_ms ON Agent BEGIN
 INSERT INTO ConsoleRepositoryChange SELECT OLD.repository_id UNION SELECT NEW.repository_id;
END;
CREATE TRIGGER console_revision_agent_delete AFTER DELETE ON Agent BEGIN
 INSERT INTO ConsoleRepositoryChange SELECT OLD.repository_id;
END;
CREATE TRIGGER retention_sender_retired AFTER UPDATE OF retired_ms ON Agent
 WHEN OLD.retired_ms IS NULL AND NEW.retired_ms IS NOT NULL BEGIN
 INSERT INTO ConsoleRepositoryChange
 SELECT DISTINCT a.repository_id FROM Execution x JOIN Message m ON m.sender_execution_id=x.id
 JOIN Delivery d ON d.message_id=m.id JOIN Agent a ON a.id=d.recipient_agent_id
 WHERE x.agent_id=NEW.id AND a.repository_id<>NEW.repository_id;
END;
PRAGMA user_version=33;
