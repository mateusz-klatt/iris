DROP TRIGGER IF EXISTS console_action_connector_insert;
DROP TRIGGER IF EXISTS console_action_connector_immutable;
ALTER TABLE ConsoleAction DROP COLUMN actor_connector;
DROP TABLE VoteBallot;
DROP TABLE Vote;
