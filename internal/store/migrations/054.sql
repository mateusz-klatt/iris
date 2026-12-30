-- Execution retention deletes addressed events and then checks their foreign key
-- when it deletes the Execution. Both operations can seek without indexing global events.
CREATE INDEX IF NOT EXISTS event_execution ON Event(execution_id) WHERE execution_id IS NOT NULL;
PRAGMA user_version=54;
