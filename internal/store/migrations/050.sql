-- Track whether a delivery has an Ack row directly on Delivery so overview and fleet queries
-- can count unread mail from a small partial index instead of walking every historical delivery
-- and probing Ack (#778). Triggers keep Delivery.acked in sync for both current and older hubs,
-- including DELETE FROM Ack when a handover reopens a settled duplicate copy (sessions.go).
ALTER TABLE Delivery ADD COLUMN acked INTEGER NOT NULL DEFAULT 0 CHECK(acked IN (0,1));
UPDATE Delivery SET acked=1 WHERE id IN (SELECT delivery_id FROM Ack);
CREATE TRIGGER delivery_ack_insert AFTER INSERT ON Ack BEGIN
 UPDATE Delivery SET acked=1 WHERE id=NEW.delivery_id;
END;
CREATE TRIGGER delivery_ack_delete AFTER DELETE ON Ack BEGIN
 UPDATE Delivery SET acked=0 WHERE id=OLD.delivery_id;
END;
CREATE INDEX delivery_unacked_recipient ON Delivery(recipient_agent_id) WHERE acked=0;
PRAGMA user_version=50;
