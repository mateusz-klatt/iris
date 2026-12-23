DROP VIEW DeliveryState;
CREATE VIEW DeliveryState AS SELECT d.*,CASE WHEN a.handled_ms IS NOT NULL THEN 'handled'
 WHEN a.delivery_id IS NOT NULL THEN 'acked'
 WHEN d.execution_id IS NULL THEN 'pending' ELSE 'inflight' END AS state,
 a.acked_ms,a.handled_ms
 FROM Delivery d LEFT JOIN Ack a ON a.delivery_id=d.id;
ALTER TABLE Ack DROP COLUMN duplicate_of;
