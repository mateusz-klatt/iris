-- The connector time in a connector's retry key (ADR 045), by account to count a grant's sends of
-- the last minute, and alone to age the records out, so that neither reads the whole day. Indexes
-- on the key itself need no new column: the records an older hub stores after a rollback are in
-- them too. The store's queries name the same expression and bounds, or cannot use them.
-- IF NOT EXISTS lets a test fixture that rewinds user_version keep the indexes.
CREATE INDEX IF NOT EXISTS console_operation_connector_account ON ConsoleOperation(account_id,CAST(substr(key,44,20) AS INTEGER))
 WHERE key>='connector:' AND key<'connector;';
CREATE INDEX IF NOT EXISTS console_operation_connector_time ON ConsoleOperation(CAST(substr(key,44,20) AS INTEGER))
 WHERE key>='connector:' AND key<'connector;';
PRAGMA user_version=43;
