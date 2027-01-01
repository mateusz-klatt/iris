package store

import (
	"strings"
	"time"
)

const messageScopeVersion = 52
const repositorySearchVersion = 53
const eventExecutionIndexVersion = 54

// migrateSchema applies schema and data upgrades within the caller's transaction.
// Startup recovery and offline restore preparation run separately.
func (t *transaction) migrateSchema(now func() time.Time) error {
	if _, err := t.exec(schema); err != nil {
		return err
	}
	var version int
	if err := t.row("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 2 {
		if _, err := t.exec(threadsSchema); err != nil {
			return err
		}
	}
	if version < 3 {
		if _, err := t.exec(namesSchema); err != nil {
			return err
		}
		if err := t.backfillRepositoryNames(); err != nil {
			return err
		}
	}
	if version < 4 {
		if _, err := t.exec(shellSchema); err != nil {
			return err
		}
	}
	if version < 5 {
		if _, err := t.exec(tokensSchema); err != nil {
			return err
		}
	}
	if version < 6 {
		if _, err := t.exec(pathKeySchema); err != nil {
			return err
		}
	}
	if version < 7 {
		if _, err := t.exec(waiterSchema); err != nil {
			return err
		}
	}
	if version < 8 {
		if _, err := t.exec(attentionSchema); err != nil {
			return err
		}
	}
	if version < 9 {
		if _, err := t.exec(contactSchema); err != nil {
			return err
		}
	}
	if version < 10 {
		if _, err := t.exec(watchSeenSchema); err != nil {
			return err
		}
	}
	if version < 11 {
		if _, err := t.exec(receiptsSchema); err != nil {
			return err
		}
	}
	if version < 12 {
		if _, err := t.exec(hookSeenSchema); err != nil {
			return err
		}
	}
	if version < 13 {
		if _, err := t.exec(retentionSchema); err != nil {
			return err
		}
	}
	if version < 14 {
		if _, err := t.exec(hostReportSchema); err != nil {
			return err
		}
	}
	if version < 15 {
		if _, err := t.exec(worktreeAliasSchema); err != nil {
			return err
		}
	}
	if version < 16 {
		if _, err := t.exec(receiptDueSchema); err != nil {
			return err
		}
	}
	if version < 17 {
		if _, err := t.exec(consoleAccountsSchema); err != nil {
			return err
		}
	}
	if version < 18 {
		if _, err := t.exec(consoleRevisionSchema); err != nil {
			return err
		}
	}
	if version < 19 {
		if _, err := t.exec(consoleOwnerActionsSchema); err != nil {
			return err
		}
	}
	if version < 20 {
		if _, err := t.exec(consoleAssignmentImportSchema); err != nil {
			return err
		}
	}
	if version < 21 {
		if _, err := t.exec(idleExpirySchema); err != nil {
			return err
		}
	}
	if version < 22 {
		if _, err := t.exec(reducedShellSchema); err != nil {
			return err
		}
	}
	if version < 23 {
		for _, q := range []string{attentionIdentitySchema, attentionHighWaterSQL, attentionNewestEventSQL} {
			if _, err := t.exec(q); err != nil {
				return err
			}
		}
	}
	if version < 24 {
		if _, err := t.exec(removeConsoleImportSchema); err != nil {
			return err
		}
	}
	if version < 25 {
		if _, err := t.exec(restoreMarkerSchema); err != nil {
			return err
		}
	}
	if version < 26 {
		if _, err := t.exec(presenceCursorSchema); err != nil {
			return err
		}
	}
	if version < 27 {
		if _, err := t.exec(coordinationCursorSchema); err != nil {
			return err
		}
	}
	if version < 28 {
		if _, err := t.exec(leaseRenewedTickSchema); err != nil {
			return err
		}
	}
	if version < 29 {
		if _, err := t.exec(successionProvenanceSchema); err != nil {
			return err
		}
	}
	if version < 30 {
		if _, err := t.exec(processHookIndexSchema); err != nil {
			return err
		}
	}
	if version < 31 {
		if _, err := t.exec(worktreeScopeSchema); err != nil {
			return err
		}
	}
	if version < 32 {
		if _, err := t.exec(claimDelegationSchema); err != nil {
			return err
		}
	}
	if version < 33 {
		if _, err := t.exec(mailboxRetentionSchema); err != nil {
			return err
		}
		nowMS := now().UnixMilli()
		if _, err := t.execQuiet(migrationAgentEndEvidenceSQL, nowMS); err != nil {
			return err
		}
		if err := t.recordEmptyRepositories(nowMS); err != nil {
			return err
		}
	}
	if version < 34 {
		if _, err := t.exec(hostTokenBindingSchema); err != nil {
			return err
		}
	}
	if version < 35 {
		if _, err := t.exec(correspondenceLabelSchema); err != nil {
			return err
		}
	}
	if version < 36 {
		if _, err := t.exec(agentPresenceSchema); err != nil {
			return err
		}
	}
	if version < 37 {
		if _, err := t.exec(visibleMailSchema); err != nil {
			return err
		}
	}
	if version < 38 {
		if _, err := t.exec(connectorSchema); err != nil {
			return err
		}
	}
	if version < 39 {
		if _, err := t.exec(connectorOAuthSchema); err != nil {
			return err
		}
	}
	if version < 40 {
		if _, err := t.exec(connectorRetentionSchema); err != nil {
			return err
		}
	}
	if version < 41 {
		if _, err := t.exec(connectorSenderSchema); err != nil {
			return err
		}
	}
	if version < 42 {
		if _, err := t.exec(personDeliverySchema); err != nil {
			return err
		}
	}
	if version < 43 {
		if _, err := t.exec(connectorRetryTimeSchema); err != nil {
			return err
		}
	}
	if version < 44 {
		if _, err := t.exec(retryClockSchema); err != nil {
			return err
		}
		if _, err := t.execQuiet(firstRetryClockSQL, now().UnixMilli()); err != nil {
			return err
		}
	}
	if version < connectorOwnerVersion {
		if _, err := t.exec(connectorOwnerSchema); err != nil {
			return err
		}
	}
	if version < 46 {
		if _, err := t.exec(hostTokenOwnerSchema); err != nil {
			return err
		}
	}
	if version < 47 {
		if _, err := t.exec(duplicateCopySchema); err != nil {
			return err
		}
	}
	if version < 48 {
		if _, err := t.exec(voteSchema); err != nil {
			return err
		}
	}
	if version < 49 {
		if _, err := t.exec(connectorActionSchema); err != nil {
			return err
		}
	}
	if version < 50 {
		if _, err := t.exec(deliveryAckedSchema); err != nil {
			return err
		}
	}
	if version < eventNumbersVersion {
		if _, err := t.exec(eventNumbersSchema); err != nil {
			return err
		}
	}
	if version < messageScopeVersion {
		if _, err := t.exec(messageScopeSchema); err != nil {
			return err
		}
	}
	if version < repositorySearchVersion {
		var hasSearchIndexed bool
		if err := t.row("SELECT EXISTS(SELECT 1 FROM pragma_table_info('MessageScope') WHERE name='search_indexed')").Scan(&hasSearchIndexed); err != nil {
			return err
		}
		migration := repositorySearchSchema
		if hasSearchIndexed {
			// Fixtures that rewind the schema can keep the additive column.
			// Skip the initial ALTER TABLE and recreate any missing objects.
			_, migration, _ = strings.Cut(migration, ";")
		}
		if _, err := t.exec(migration); err != nil {
			return err
		}
	}
	if version < eventExecutionIndexVersion {
		if _, err := t.exec(eventExecutionIndexSchema); err != nil {
			return err
		}
	}
	// Startup and host-enforced offline restore preparation both migrate.
	// Seed Meta before binding any notes, in the same transaction.
	if _, err := t.execQuiet("INSERT OR IGNORE INTO Meta VALUES(1,?,0)", newStreamID()); err != nil {
		return err
	}
	if version < noteSchemaVersion {
		return t.createNoteSchema(now())
	}
	return nil
}
