-- ADR 053 slice 1: freeze the name of the assistant a person ran an audited console action
-- through, as 041 freezes the sender of a message. NULL means a browser console or owner action.
ALTER TABLE ConsoleAction ADD COLUMN actor_connector TEXT;
CREATE TRIGGER console_action_connector_insert BEFORE INSERT ON ConsoleAction
 WHEN NEW.actor_connector IS NOT NULL AND (NEW.actor_kind<>'account' OR NEW.actor_connector='')
 BEGIN SELECT RAISE(ABORT,'incomplete connector action attribution'); END;
CREATE TRIGGER console_action_connector_immutable BEFORE UPDATE OF actor_connector ON ConsoleAction
 WHEN OLD.actor_connector IS NOT NEW.actor_connector
 BEGIN SELECT RAISE(ABORT,'connector action attribution is immutable'); END;
PRAGMA user_version=49;
