package store

import (
	_ "embed"
)

// removeAgentPresenceSchema undoes migration 036. A fixture that rewinds
// below that version must drop the person-mail trigger and counter, restore
// the migration-033 Agent update trigger, and drop tone and label before
// reopening, because the upgrade adds them again. A fixture that never
// applied 036 must not run this.
//
//go:embed testdata/remove-agent-presence.sql
var removeAgentPresenceSchema string
