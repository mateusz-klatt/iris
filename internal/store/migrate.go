package store

import "time"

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
	// 035 belongs to a parallel change. A database at 034 moves straight to 036.
	// A re-run after Agent was rebuilt already has person_mail, so that column
	// is added only when it is missing. Label and tone were dropped with the
	// rebuilt Agent and are added again.
	if version < 36 {
		var personMail int
		if err := t.row("SELECT COUNT(*) FROM pragma_table_info('ConsoleRevision') WHERE name='person_mail'").Scan(&personMail); err != nil {
			return err
		}
		if personMail == 0 {
			if _, err := t.exec(agentPresenceSchema); err != nil {
				return err
			}
		} else {
			if err := t.addColumnIfMissing("Agent", "label", "ALTER TABLE Agent ADD COLUMN label TEXT NOT NULL DEFAULT ''"); err != nil {
				return err
			}
			if err := t.addColumnIfMissing("Agent", "tone", "ALTER TABLE Agent ADD COLUMN tone TEXT NOT NULL DEFAULT '' CHECK(tone IN ('','chime','low','high','soft','click','double','rising','falling','knock','pulse','bell','sparkle'))"); err != nil {
				return err
			}
			if _, err := t.exec(agentPresenceTriggers); err != nil {
				return err
			}
		}
	}
	return nil
}

// addColumnIfMissing adds one column. A rolled-back database can already have
// it; SQLite has no ADD COLUMN IF NOT EXISTS.
func (t *transaction) addColumnIfMissing(table, column, statement string) error {
	var present int
	if err := t.row("SELECT COUNT(*) FROM pragma_table_info('"+table+"') WHERE name=?", column).Scan(&present); err != nil {
		return err
	}
	if present == 0 {
		if _, err := t.exec(statement); err != nil {
			return err
		}
	}
	return nil
}
