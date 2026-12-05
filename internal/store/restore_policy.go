package store

import (
	"context"
	"database/sql"
	"net/url"
	"path/filepath"
)

const hostTokenPolicySchemaVersion = 34

// A versioned legacy schema can precede initialization of its stream.
func legacyRestoreWithoutMeta(version int) bool {
	return version > 0 && version < hostTokenPolicySchemaVersion
}

// RestorePolicy describes a standalone snapshot before rehearsal preparation.
type RestorePolicy struct {
	Stream              string
	Marked              bool
	SavedEnforced       bool
	Enforced            bool
	BlockingCredentials int
}

// InspectRestorePolicy reads the standalone snapshot and applies the supplied
// destination requirement. Deployment sidecars belong to the destination.
func InspectRestorePolicy(ctx context.Context, filename string, requireHostTokens bool) (RestorePolicy, error) {
	var policy RestorePolicy
	// A relative name stays relative in the URI, which SQLite resolves as the operating system
	// would.
	dsn := "file:" + (&url.URL{Path: filepath.ToSlash(filename)}).EscapedPath() + "?mode=ro&immutable=1&_pragma=query_only(ON)"
	db, _ := sql.Open("sqlite", dsn) // sql.Open only records the name of a registered driver
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return policy, err
	}
	defer func() { _ = conn.Close() }()
	if err := checkStartupSchema(ctx, conn); err != nil {
		return policy, err
	}
	tx := &transaction{conn: conn, ctx: ctx}
	var version int
	var markerTable bool
	var stream sql.NullString
	if err := tx.row(`SELECT user_version,
		EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='RestoreMarker'),
		(SELECT stream_id FROM Meta WHERE id=1) FROM pragma_user_version`).Scan(&version, &markerTable, &stream); err != nil {
		return policy, err
	}
	if !stream.Valid && !legacyRestoreWithoutMeta(version) {
		return policy, errNotAHub
	}
	policy.Stream = stream.String
	if markerTable {
		if err := tx.row("SELECT EXISTS(SELECT 1 FROM RestoreMarker)").Scan(&policy.Marked); err != nil {
			return policy, err
		}
	}
	policy.Enforced = requireHostTokens
	// Migration 034 backfills every existing named credential as unbound.
	if version >= hostTokenPolicySchemaVersion {
		mode, err := tx.hostTokenMode()
		if err != nil {
			return policy, err
		}
		policy.SavedEnforced = mode
		policy.Enforced = policy.Enforced || mode
	}
	if !policy.Enforced || version < 5 {
		return policy, nil
	}
	if version < hostTokenPolicySchemaVersion {
		err = tx.row("SELECT COUNT(*) FROM HostToken WHERE revoked_ms IS NULL").Scan(&policy.BlockingCredentials)
	} else {
		err = tx.row("SELECT COUNT(*) FROM HostToken WHERE revoked_ms IS NULL AND (host_id IS NULL OR ?)", policy.Marked).Scan(&policy.BlockingCredentials)
	}
	return policy, err
}
