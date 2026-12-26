-- ADR 048, second slice. Each agent's events carry a sequence number of that agent's own so
-- another agent's traffic never moves its cursor or high-water mark. Existing events keep their
-- global seq as agent_seq, and every agent's counter starts at the current global high-water mark
-- so no cursor or Delivery.attention_seq ever goes back. No trigger numbers events: an older hub
-- leaves agent_seq NULL, which lets the next start recognise and repair those rows.
ALTER TABLE Agent ADD COLUMN event_seq INTEGER NOT NULL DEFAULT 0;
ALTER TABLE Agent ADD COLUMN pruned_through INTEGER NOT NULL DEFAULT 0;
ALTER TABLE Event ADD COLUMN agent_seq INTEGER;
UPDATE Event SET agent_seq=seq WHERE agent_id IS NOT NULL;
UPDATE Agent SET
 event_seq=COALESCE((SELECT seq FROM sqlite_sequence WHERE name='Event'),0),
 pruned_through=COALESCE((SELECT MIN(seq) FROM Event)-1,(SELECT seq FROM sqlite_sequence WHERE name='Event'),0);
CREATE UNIQUE INDEX event_agent_seq ON Event(agent_id,agent_seq);
CREATE TABLE FeatureEpoch (feature TEXT NOT NULL PRIMARY KEY, boot_epoch INTEGER NOT NULL);
INSERT INTO FeatureEpoch VALUES('event_numbers',COALESCE((SELECT boot_epoch FROM Meta WHERE id=1),0));
PRAGMA user_version=51;
