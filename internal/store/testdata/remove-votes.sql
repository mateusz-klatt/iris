DROP INDEX IF EXISTS delivery_unacked_recipient;
DROP TRIGGER IF EXISTS delivery_ack_insert;
DROP TRIGGER IF EXISTS delivery_ack_delete;
ALTER TABLE Delivery DROP COLUMN acked;
DROP TRIGGER IF EXISTS console_action_connector_insert;
DROP TRIGGER IF EXISTS console_action_connector_immutable;
ALTER TABLE ConsoleAction DROP COLUMN actor_connector;
DROP TABLE VoteBallot;
DROP TABLE Vote;
