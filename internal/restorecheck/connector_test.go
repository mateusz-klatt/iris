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
func TestTheRestoreCheckReportsCopiedConnectorGrants(t *testing.T) {
	for _, tc := range []struct {
		name     string
		marked   bool
		enforced bool
		want     string
	}{
		{"marked", true, false, "ok   no connector grant copied from the backup is still active"},
		{"enforced", false, true, "ok   no connector grant copied from the backup is still active"},
		{"unmarked", false, false, "warn the copy keeps 1 connector grants because it has no restore marker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := backup(t, false)
			execBackup(t, src, `INSERT INTO ConnectorClient(id,name,secret_hash,auth_method,redirect_uris,created_ms) VALUES('cc_1','Claude','x','client_secret_basic','[]',1);
INSERT INTO ConnectorGrant(id,client_id,account_id,scopes,resource,created_ms,access_digest,access_scopes,access_expires_ms)
 VALUES('cg_1','cc_1','ca_gone','iris.read','https://hub.example/mcp',1,zeroblob(32),'iris.read',9e15)`)
			if tc.marked {
				markBackup(t, src)
			}
			var out bytes.Buffer
			if err := Run(context.Background(), src, filepath.Join(t.TempDir(), "scratch"), Options{RequireHostTokens: tc.enforced}, &out); err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("no %q in\n%s", tc.want, out.String())
			}
		})
	}
}
