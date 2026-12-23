-- The retry clock (ADR 047). retry_ms is a retry record's time on it, and RetryClock keeps the
-- clock across restarts. migrateSchema writes its first value, because that needs the hub's clock.
-- A hub from before this migration leaves retry_ms out, so NULL means that no retry clock has
-- dated the record yet, and every start dates those. The indexes of migrations 017 and 043 stay
-- for such a hub: its queries name them.
ALTER TABLE Operation ADD COLUMN retry_ms INTEGER;
ALTER TABLE ConsoleOperation ADD COLUMN retry_ms INTEGER;
CREATE INDEX operation_retry ON Operation(retry_ms);
CREATE INDEX console_operation_retry ON ConsoleOperation(retry_ms);
CREATE INDEX console_operation_connector_retry ON ConsoleOperation(account_id,retry_ms)
 WHERE key>='connector:' AND key<'connector;';
CREATE TABLE RetryClock (
 id INTEGER NOT NULL PRIMARY KEY CHECK(id=1),
 saved_ms INTEGER NOT NULL
);
PRAGMA user_version=44;
