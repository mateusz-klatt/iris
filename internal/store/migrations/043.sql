-- The connector time in a connector's retry key (ADR 045), so that counting a grant's sends of the
-- last minute, and aging the records out, read only the rows they need and not the whole day. An
-- index on the key itself needs no new column: the records an older hub stores after a rollback
-- are in it too. The store's queries name the same expression and bounds, or cannot use it.
-- IF NOT EXISTS lets a test fixture that rewinds user_version keep the index.
CREATE INDEX IF NOT EXISTS console_operation_connector ON ConsoleOperation(CAST(substr(key,44,20) AS INTEGER),account_id)
 WHERE key>='connector:' AND key<'connector;';
PRAGMA user_version=43;
