package store

import (
	_ "embed"
)

// removeVisibleMailSchema undoes migration 037. A fixture that rewinds below
// that version must drop the arrival triggers and the counter before reopening,
// because the upgrade adds them again. A fixture that never applied 037 must
// not run this. Migrations 048, 047, 046, 044 and 041 are newer, so they are undone first.
var removeVisibleMailSchema = removeRetryClockSchema + removeConnectorSenderSchema + removeVisibleMailOnly

// removeRetryClockSchema undoes migration 044. It has to: SQLite cannot add a column again. The
// migrations 048, 047 and 046 are newer, so they are undone first.
var removeRetryClockSchema = removeDuplicateCopySchema + removeHostTokenOwnerSchema + removeRetryClockOnly

//go:embed testdata/remove-retry-clock.sql
var removeRetryClockOnly string

// removeHostTokenOwnerSchema undoes migration 046.
//
//go:embed testdata/remove-host-token-owner.sql
var removeHostTokenOwnerSchema string

// removeDuplicateCopySchema undoes the migration that marks a handover's duplicate copies and, before
// it, the newer one for votes. The view names the column, so it goes back to its earlier text first.
var removeDuplicateCopySchema = removeVoteSchema + removeDuplicateCopyOnly

//go:embed testdata/remove-duplicate-copy.sql
var removeDuplicateCopyOnly string

// removeVoteSchema undoes migration 048 and the newer objects that depend on it. The
// historical-driver tests of other packages read testdata/remove-votes.sql directly.
//
//go:embed testdata/remove-votes.sql
var removeVoteSchema string

// removeConnectorActionSchema undoes migration 049 alone (ADR 053).
const removeConnectorActionSchema = `DROP TRIGGER IF EXISTS console_action_connector_insert;
DROP TRIGGER IF EXISTS console_action_connector_immutable;
ALTER TABLE ConsoleAction DROP COLUMN actor_connector;
`

// removeDeliveryAckedSchema undoes migration 050 alone (#778).
const removeDeliveryAckedSchema = `DROP INDEX IF EXISTS delivery_unacked_recipient;
DROP TRIGGER IF EXISTS delivery_ack_insert;
DROP TRIGGER IF EXISTS delivery_ack_delete;
ALTER TABLE Delivery DROP COLUMN acked;
`

// The capture triggers depend on FeatureEpoch, which this older fixture lacks.
const removeRepositorySearchCapture = `DROP TRIGGER IF EXISTS repository_search_scope_insert;
DROP TRIGGER IF EXISTS repository_search_scope_delete;
DROP TRIGGER IF EXISTS repository_search_message_delete;
DROP TRIGGER IF EXISTS repository_search_message_update;
`

// removeEventNumbersSchema undoes the event-numbers migration and its dependent triggers.
const removeEventNumbersSchema = removeRepositorySearchCapture + `DROP TABLE IF EXISTS FeatureEpoch;
DROP INDEX IF EXISTS event_agent_seq;
ALTER TABLE Event DROP COLUMN agent_seq;
ALTER TABLE Agent DROP COLUMN pruned_through;
ALTER TABLE Agent DROP COLUMN event_seq;
`

// The file also undoes the mail-to-a-person migration, ConsoleRevision's other counter. The
// historical-driver tests of other packages read it, and need that too.
//
//go:embed testdata/remove-visible-mail.sql
var removeVisibleMailOnly string

// removeConnectorSenderSchema undoes migration 041.
//
//go:embed testdata/remove-connector-sender.sql
var removeConnectorSenderSchema string

// removePersonDeliverySchema undoes the mail-to-a-person migration (ADR 046) and, before it, 044.
var removePersonDeliverySchema = removeRetryClockSchema + "DROP TABLE PersonDelivery; ALTER TABLE ConsoleRevision DROP COLUMN mail_to_you;"

// removeConnectorOwnerSchema undoes only the migration for personal connector clients (ADR 050). A
// fixture that rewinds to a version from 39 on needs it: migration 039 makes the table anew.
const removeConnectorOwnerSchema = "DROP INDEX connector_client_owner; ALTER TABLE ConnectorClient DROP COLUMN owner_account_id;"
