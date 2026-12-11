package store

import (
	_ "embed"
)

// removeVisibleMailSchema undoes migration 037. A fixture that rewinds below
// that version must drop the arrival triggers and the counter before reopening,
// because the upgrade adds them again. A fixture that never applied 037 must
// not run this. Migration 041 is newer, so it is undone first.
var removeVisibleMailSchema = removeConnectorSenderSchema + removeVisibleMailOnly

// The file also undoes the mail-to-a-person migration, ConsoleRevision's other counter. The
// historical-driver tests of other packages read it, and need that too.
//
//go:embed testdata/remove-visible-mail.sql
var removeVisibleMailOnly string

// removeConnectorSenderSchema undoes migration 041.
//
//go:embed testdata/remove-connector-sender.sql
var removeConnectorSenderSchema string

// removePersonDeliverySchema undoes only the mail-to-a-person migration (ADR 046).
const removePersonDeliverySchema = "DROP TRIGGER console_nameable_account; DROP TRIGGER console_nameable_grant; DROP TABLE PersonDelivery; ALTER TABLE ConsoleRevision DROP COLUMN mail_to_you;"
