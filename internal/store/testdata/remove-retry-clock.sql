DROP TABLE IF EXISTS RetryClock;
DROP INDEX IF EXISTS operation_retry;
DROP INDEX IF EXISTS console_operation_retry;
DROP INDEX IF EXISTS console_operation_connector_retry;
ALTER TABLE Operation DROP COLUMN retry_ms;
ALTER TABLE ConsoleOperation DROP COLUMN retry_ms;
