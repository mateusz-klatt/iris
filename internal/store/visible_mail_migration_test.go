package store

import (
	_ "embed"
)

// removeVisibleMailSchema undoes migration 037. A fixture that rewinds below
// that version must drop the arrival triggers and the counter before reopening,
// because the upgrade adds them again. A fixture that never applied 037 must
// not run this.
//
//go:embed testdata/remove-visible-mail.sql
var removeVisibleMailSchema string
