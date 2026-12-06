package store

import (
	_ "embed"
)

// removeCorrespondenceLabelSchema undoes migration 035. A fixture that rewinds
// below that version must restore both migration-017 authorship triggers and
// drop the frozen label before reopening, because the upgrade adds the column
// and replaces those triggers again. A fixture that never received the column
// must not run this.
//
//go:embed testdata/remove-correspondence-label.sql
var removeCorrespondenceLabelSchema string
