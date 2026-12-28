package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"slices"
	"time"

	"github.com/mateusz-klatt/iris/internal/claimpath"
)

const (
	connectorClaimsCursorVersion  = 1
	connectorClaimsCursorPlainLen = 1 + 8
)

func claimsCursorAEAD(key []byte) cipher.AEAD {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("iris ui_claims cursor aead v1\x00"))
	block, _ := aes.NewCipher(mac.Sum(nil))        // 32-byte HMAC-SHA256 key never errors
	aead, _ := cipher.NewGCMWithRandomNonce(block) // 16-byte AES block never errors, including under fips140=only
	return aead
}

func encodeClaimsCursor(aead cipher.AEAD, scope [sha256.Size]byte, fence int64) string {
	var plain [connectorClaimsCursorPlainLen]byte
	plain[0] = connectorClaimsCursorVersion
	binary.BigEndian.PutUint64(plain[1:], uint64(fence))
	sealed := aead.Seal(nil, nil, plain[:], scope[:])
	return base64.RawURLEncoding.EncodeToString(sealed)
}

func decodeClaimsCursor(aead cipher.AEAD, encoded string, wantScope [sha256.Size]byte) (int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(raw) != connectorClaimsCursorPlainLen+aead.Overhead() {
		return 0, fail("bad_request", "invalid claims cursor or changed scope")
	}
	plain, err := aead.Open(nil, nil, raw, wantScope[:])
	if err != nil || plain[0] != connectorClaimsCursorVersion {
		return 0, fail("bad_request", "invalid claims cursor or changed scope")
	}
	fence := int64(binary.BigEndian.Uint64(plain[1:]))
	if fence <= 0 {
		return 0, fail("bad_request", "invalid claims cursor or changed scope")
	}
	return fence, nil
}

// consoleClaims lists readable live claims with optional repository, holder,
// path, subtree, kind and origin filters applied before keyset cursor paging.
// It evaluates holder and claim deadlines at one as_of clock snapshot without
// touching Message or Delivery rows, withholds global claim fence counters from
// both the response and the AES-256-GCM cursor (ADR 045), and withholds
// holder_id and holder_label when a cross-repository claim's home repository
// is not readable by the account (ADR 033, ADR 044).
func (t *transaction) consoleClaims(r Request) (map[string]any, error) {
	switch r.Kind {
	case "", "exact", "prefix":
	default:
		return nil, fail("bad_request", "invalid claim kind filter")
	}
	switch r.ConnectorClaimOrigin {
	case "", "explicit", "auto":
	default:
		return nil, fail("bad_request", "invalid claim origin filter")
	}
	var cleanTarget string
	if r.Path != "" {
		var err error
		cleanTarget, err = claimpath.CleanTouch(r.Path)
		if err != nil {
			return nil, fail("bad_request", err.Error())
		}
	}
	var cleanPrefix string
	if r.ConnectorPathPrefix != "" {
		var err error
		cleanPrefix, err = claimpath.CleanTouch(r.ConnectorPathPrefix)
		if err != nil {
			return nil, fail("bad_request", err.Error())
		}
	}

	key, _, err := t.connectorKey()
	if err != nil {
		return nil, err
	}
	aead := claimsCursorAEAD(key)
	rawScope, _ := json.Marshal([]string{
		"ui-claims", t.console.ID, r.RepositoryID, r.ConnectorAgentID, r.Agent,
		r.Path, r.ConnectorPathPrefix, r.Kind, r.ConnectorClaimOrigin,
	})
	scopeHash := sha256.Sum256(rawScope)
	var afterFence int64
	if r.Before != "" {
		afterFence, err = decodeClaimsCursor(aead, r.Before, scopeHash)
		if err != nil {
			return nil, err
		}
	}

	liveArgs := t.connectorLiveArgs()
	now := liveArgs[0].(int64)
	asOf := time.UnixMilli(now).UTC().Format(time.RFC3339Nano)
	visible, visibleArgs := t.repositoryVisibleSQL("c.repository_id")
	holderVisibleSQL, holderVisibleArgs := t.repositoryVisibleSQL("a.repository_id")

	where := "c.revoked_ms IS NULL AND " + notResources("c.repository_id") + " AND " + overviewAgentFilterSQL + visible +
		" AND " + connectorLiveSQL + " AND (c.expires_ms IS NULL OR c.expires_ms>?)"
	args := slices.Concat(holderVisibleArgs, visibleArgs, liveArgs, []any{now})
	if r.RepositoryID != "" {
		where += " AND c.repository_id=?"
		args = append(args, r.RepositoryID)
	}
	if r.ConnectorAgentID != "" {
		where += " AND a.id=? AND " + holderVisibleSQL
		args = append(args, r.ConnectorAgentID)
		args = append(args, holderVisibleArgs...)
	}
	if r.Agent != "" {
		where += " AND a.name=?"
		args = append(args, r.Agent)
	}
	if r.Kind != "" {
		where += " AND c.kind=?"
		args = append(args, r.Kind)
	}
	if r.ConnectorClaimOrigin != "" {
		where += " AND c.origin=?"
		args = append(args, r.ConnectorClaimOrigin)
	}
	if cleanTarget != "" {
		fold := pathKey(cleanTarget, "folded")
		targetExpr := "CASE WHEN r.case_policy='folded' THEN ? ELSE ? END"
		where += " AND (c.path_key=" + targetExpr +
			" OR (c.kind='prefix' AND (c.path_key='' OR substr(" + targetExpr + ",1,length(c.path_key)+1)=c.path_key||'/')))"
		args = append(args, fold, cleanTarget, fold, cleanTarget)
	}
	if cleanPrefix != "" {
		fold := pathKey(cleanPrefix, "folded")
		prefixExpr := "CASE WHEN r.case_policy='folded' THEN ? ELSE ? END"
		where += " AND (c.path_key=" + prefixExpr +
			" OR substr(c.path_key,1,length(" + prefixExpr + ")+1)=(" + prefixExpr + ")||'/'" +
			" OR (c.kind='prefix' AND (c.path_key='' OR substr(" + prefixExpr + ",1,length(c.path_key)+1)=c.path_key||'/')))"
		args = append(args, fold, cleanPrefix, fold, cleanPrefix, fold, cleanPrefix, fold, cleanPrefix)
	}
	if afterFence > 0 {
		where += " AND c.fence>?"
		args = append(args, afterFence)
	}

	limit := boundedLimit(r.Limit, 50, 100)
	q := `SELECT c.fence,c.repository_id,c.kind,c.path,c.origin,a.id,a.name,a.label,CASE WHEN (` + holderVisibleSQL + `) THEN 1 ELSE 0 END,c.expires_ms,COALESCE(c.worktree_key,''),COALESCE(c.worktree_path,''),COALESCE(c.branch,''),COALESCE(e.host_id,''),r.auto_claim_scope` +
		` FROM Claim c JOIN Execution e ON e.id=c.execution_id JOIN Agent a ON a.id=e.agent_id JOIN Repository r ON r.id=c.repository_id` +
		` WHERE ` + where + ` ORDER BY c.fence ASC LIMIT ?`

	rows, err := t.rows(q, append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	claims := []map[string]any{}
	out := map[string]any{"as_of": asOf}
	var lastFence int64
	for rows.Next() {
		if len(claims) == limit {
			out["next"] = encodeClaimsCursor(aead, scopeHash, lastFence)
			break
		}
		var fence int64
		var repo, kind, claimPath, origin, holderID, holder, holderLabel, worktreeKey, worktreePath, branch, host, repoScope string
		var holderVisible int
		var expiry sql.NullInt64
		rows.Scan(&fence, &repo, &kind, &claimPath, &origin, &holderID, &holder, &holderLabel, &holderVisible, &expiry, &worktreeKey, &worktreePath, &branch, &host, &repoScope)
		if worktreePath == ambiguousWorktree {
			worktreePath = ""
		}
		effectiveScope := "repository"
		if repoScope == "worktree" && origin == "auto" && worktreeKey != "" {
			effectiveScope = "worktree"
		}
		item := map[string]any{
			"repository_id":   repo,
			"holder":          holder,
			"path":            claimPath,
			"kind":            kind,
			"origin":          origin,
			"effective_scope": effectiveScope,
			"expires_at":      timestamp(expiry),
			"worktree_path":   worktreePath,
			"branch":          branch,
			"host":            host,
		}
		if holderVisible == 1 {
			item["holder_id"] = holderID
			putText(item, "holder_label", holderLabel)
		}
		if !t.hideClaimFence() {
			item["fence"] = fence
		}
		claims = append(claims, item)
		lastFence = fence
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["claims"] = claims
	if r.Before == "" && t.console.Role == "operator" {
		resources, err := t.listResources("", true)
		if err != nil {
			return nil, err
		}
		for _, resource := range resources {
			delete(resource, "fence")
		}
		out["resources"] = resources
	}
	return out, nil
}
