-- A handover settles a mailbox's copy of a message that the other mailbox has too (D6). Nobody
-- acknowledged that copy, so duplicate_of names the delivery that stays, and DeliveryState gives
-- both the state of that one (ADR 005). NULL is an acknowledgement. An older hub writes NULL for
-- such a copy as well, and so did every handover before this migration: nothing can tell those
-- apart from an acknowledgement.
-- It is no foreign key. When the delivery that stays is forgotten, SET NULL would turn its duplicate
-- into an acknowledgement, CASCADE would open the duplicate again, and a reference without an action
-- would stop an older hub from forgetting. DeliveryState leaves such a duplicate out.
ALTER TABLE Ack ADD COLUMN duplicate_of TEXT;
DROP VIEW IF EXISTS DeliveryState;
CREATE VIEW DeliveryState AS SELECT d.*,CASE WHEN a.handled_ms IS NOT NULL THEN 'handled'
 WHEN a.delivery_id IS NOT NULL THEN 'acked'
 WHEN kept.execution_id IS NULL THEN 'pending' ELSE 'inflight' END AS state,
 a.acked_ms,a.handled_ms,kept.recipient_agent_id AS reader_agent_id
 FROM Delivery d LEFT JOIN Ack own ON own.delivery_id=d.id
 JOIN Delivery kept ON kept.id=COALESCE(own.duplicate_of,d.id)
 LEFT JOIN Ack a ON a.delivery_id=kept.id;
PRAGMA user_version=47;
