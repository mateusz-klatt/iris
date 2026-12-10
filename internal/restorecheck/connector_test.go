package restorecheck

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// A copy cannot know which connector grants were revoked after its backup. A marked or
// enforced rehearsal shows them all gone; an unmarked one warns that they stay (ADR 045).
// Only grants that can still act are counted, and a count that fails fails the check.
func TestTheRestoreCheckReportsCopiedConnectorGrants(t *testing.T) {
	for _, tc := range []struct {
		name     string
		marked   bool
		enforced bool
		uris     string
		want     string
		fails    bool
	}{
		{"marked", true, false, "[]", "ok   no connector grant copied from the backup is still active", false},
		{"enforced", false, true, "[]", "ok   no connector grant copied from the backup is still active", false},
		{"unmarked", false, false, "[]", "warn the copy keeps 1 connector grants because it has no restore marker", false},
		{"unreadable", false, false, "not json", "FAIL count the copy's connector grants", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := backup(t, false)
			// The second grant has no live credential left, so nothing counts it.
			execBackup(t, src, `INSERT INTO ConnectorClient(id,name,secret_digest,auth_method,redirect_uris,created_ms) VALUES('cc_1','Claude',zeroblob(32),'client_secret_basic','`+tc.uris+`',1);
INSERT INTO ConnectorGrant(id,client_id,account_id,scopes,resource,created_ms,access_digest,access_scopes,access_expires_ms)
 VALUES('cg_1','cc_1','ca_gone','iris.read','https://hub.example/mcp',1,zeroblob(32),'iris.read',9e15),
 ('cg_2','cc_1','ca_gone','iris.read','https://hub.example/mcp',1,NULL,'',NULL)`)
			if tc.marked {
				markBackup(t, src)
			}
			var out bytes.Buffer
			err := Run(context.Background(), src, filepath.Join(t.TempDir(), "scratch"), Options{RequireHostTokens: tc.enforced}, &out)
			if (err != nil) != tc.fails {
				t.Fatalf("%v\n%s", err, out.String())
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("no %q in\n%s", tc.want, out.String())
			}
		})
	}
}
