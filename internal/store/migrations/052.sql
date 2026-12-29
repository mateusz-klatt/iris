-- ADR 048 decision 4. Older hubs maintain the same envelope through these triggers.
CREATE TABLE IF NOT EXISTS MessageScope (
 message_id TEXT NOT NULL REFERENCES Message(id) ON DELETE CASCADE,
 repository_id TEXT NOT NULL REFERENCES Repository(id) ON DELETE CASCADE,
 thread_id TEXT,
 created_ms INTEGER NOT NULL,
 PRIMARY KEY(message_id,repository_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS message_scope_time ON MessageScope(repository_id,created_ms,message_id);
CREATE INDEX IF NOT EXISTS message_scope_thread ON MessageScope(repository_id,thread_id,created_ms);

INSERT INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 SELECT m.id,m.repository_id,m.thread_id,m.created_ms FROM Message m WHERE m.repository_id IS NOT NULL
 ON CONFLICT(message_id,repository_id) DO NOTHING;
INSERT INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 SELECT m.id,a.repository_id,m.thread_id,m.created_ms
 FROM Delivery d JOIN Agent a ON a.id=d.recipient_agent_id JOIN Message m ON m.id=d.message_id
 WHERE 1
 ON CONFLICT(message_id,repository_id) DO NOTHING;

CREATE TRIGGER IF NOT EXISTS message_scope_message_insert AFTER INSERT ON Message
 WHEN NEW.repository_id IS NOT NULL BEGIN
 INSERT INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 VALUES(NEW.id,NEW.repository_id,NEW.thread_id,NEW.created_ms);
END;

CREATE TRIGGER IF NOT EXISTS message_scope_message_update
 AFTER UPDATE OF repository_id,thread_id,created_ms ON Message
 WHEN OLD.repository_id IS NOT NEW.repository_id OR OLD.thread_id IS NOT NEW.thread_id
   OR OLD.created_ms IS NOT NEW.created_ms BEGIN
 DELETE FROM MessageScope
 WHERE message_id=OLD.id AND repository_id=OLD.repository_id AND OLD.repository_id IS NOT NEW.repository_id
   AND NOT EXISTS(SELECT 1 FROM Delivery d JOIN Agent a ON a.id=d.recipient_agent_id
                  WHERE d.message_id=OLD.id AND a.repository_id=OLD.repository_id);
 INSERT INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 SELECT NEW.id,NEW.repository_id,NEW.thread_id,NEW.created_ms WHERE NEW.repository_id IS NOT NULL
 ON CONFLICT(message_id,repository_id) DO NOTHING;
 UPDATE MessageScope SET thread_id=NEW.thread_id,created_ms=NEW.created_ms
 WHERE message_id=NEW.id AND (thread_id IS NOT NEW.thread_id OR created_ms IS NOT NEW.created_ms);
END;

CREATE TRIGGER IF NOT EXISTS message_scope_delivery_insert AFTER INSERT ON Delivery BEGIN
 INSERT INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 SELECT m.id,a.repository_id,m.thread_id,m.created_ms FROM Message m JOIN Agent a ON a.id=NEW.recipient_agent_id
 WHERE m.id=NEW.message_id
 ON CONFLICT(message_id,repository_id) DO NOTHING;
END;

CREATE TRIGGER IF NOT EXISTS message_scope_delivery_update
 AFTER UPDATE OF message_id,recipient_agent_id ON Delivery
 WHEN OLD.message_id IS NOT NEW.message_id OR OLD.recipient_agent_id IS NOT NEW.recipient_agent_id BEGIN
 DELETE FROM MessageScope
 WHERE message_id=OLD.message_id AND repository_id=(SELECT repository_id FROM Agent WHERE id=OLD.recipient_agent_id)
   AND repository_id IS NOT (SELECT repository_id FROM Message WHERE id=OLD.message_id)
   AND NOT EXISTS(SELECT 1 FROM Delivery d JOIN Agent a ON a.id=d.recipient_agent_id
                  WHERE d.message_id=OLD.message_id AND a.repository_id=MessageScope.repository_id);
 INSERT INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 SELECT m.id,a.repository_id,m.thread_id,m.created_ms FROM Message m JOIN Agent a ON a.id=NEW.recipient_agent_id
 WHERE m.id=NEW.message_id
 ON CONFLICT(message_id,repository_id) DO NOTHING;
END;

CREATE TRIGGER IF NOT EXISTS message_scope_delivery_delete AFTER DELETE ON Delivery BEGIN
 DELETE FROM MessageScope
 WHERE message_id=OLD.message_id AND repository_id=(SELECT repository_id FROM Agent WHERE id=OLD.recipient_agent_id)
   AND repository_id IS NOT (SELECT repository_id FROM Message WHERE id=OLD.message_id)
   AND NOT EXISTS(SELECT 1 FROM Delivery d JOIN Agent a ON a.id=d.recipient_agent_id
                  WHERE d.message_id=OLD.message_id AND a.repository_id=MessageScope.repository_id);
END;

-- A repository merge moves agents before it moves the messages they sent.
CREATE TRIGGER IF NOT EXISTS message_scope_agent_move AFTER UPDATE OF repository_id ON Agent
 WHEN OLD.repository_id IS NOT NEW.repository_id BEGIN
 DELETE FROM MessageScope
 WHERE repository_id=OLD.repository_id
   AND message_id IN (SELECT message_id FROM Delivery WHERE recipient_agent_id=NEW.id)
   AND NOT EXISTS(SELECT 1 FROM Message m WHERE m.id=MessageScope.message_id AND m.repository_id=OLD.repository_id)
   AND NOT EXISTS(SELECT 1 FROM Delivery d JOIN Agent a ON a.id=d.recipient_agent_id
                  WHERE d.message_id=MessageScope.message_id AND a.repository_id=OLD.repository_id);
 INSERT INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 SELECT m.id,NEW.repository_id,m.thread_id,m.created_ms FROM Delivery d JOIN Message m ON m.id=d.message_id
 WHERE d.recipient_agent_id=NEW.id
 ON CONFLICT(message_id,repository_id) DO NOTHING;
END;

PRAGMA user_version=52;
