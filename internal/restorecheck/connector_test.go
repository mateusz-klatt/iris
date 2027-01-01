package restorecheck

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

// Check the production exposure and the scratch cleanup in their respective sections.
func TestTheRestoreCheckReportsCopiedConnectorGrants(t *testing.T) {
	for _, tc := range []struct {
		name                string
		marked, enforced    bool
		uris                string
		production, scratch string
		fails               bool
	}{
		{"marked", true, false, "[]", "the restore marker revokes every copied connector grant", "ok   no connector grant copied from the backup is still active in the rehearsal", false},
		{"enforced", false, true, "[]", "warn a production startup keeps 1 live connector grant(s) if it accepts this unmarked backup", "ok   no connector grant copied from the backup is still active in the rehearsal", false},
		{"unmarked", false, false, "[]", "warn a production startup keeps 1 live connector grant(s) if it accepts this unmarked backup", "", false},
		{"unreadable", false, false, "not json", "warn a production startup keeps 1 live connector grant(s)", "FAIL count the copy's connector grants", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var src string
			if tc.marked {
				src = backup(t, false)
			} else {
				src = preNotesBackup(t, false)
			}
			const token, resource = "synthetic-connector-access", "https://hub.example/mcp"
			digest := sha256.Sum256([]byte(token))
			// The second grant has no live credential left, so nothing counts it.
			execBackup(t, src, fmt.Sprintf(`INSERT INTO ConsoleAccount(id,username,login_key,password_hash,role,disabled,created_ms)
 VALUES('ca_person','person','person','unused','member',0,1);
INSERT INTO ConnectorClient(id,name,secret_digest,auth_method,redirect_uris,created_ms) VALUES('cc_1','Claude',zeroblob(32),'client_secret_basic','%s',1);
INSERT INTO ConnectorGrant(id,client_id,account_id,scopes,resource,created_ms,access_digest,access_scopes,access_expires_ms)
 VALUES('cg_1','cc_1','ca_person','iris.read','%s',1,X'%x','iris.read',9e15),
 ('cg_2','cc_1','ca_person','iris.read','%s',1,NULL,'',NULL)`, tc.uris, resource, digest, resource))
			var out bytes.Buffer
			err := Run(context.Background(), src, filepath.Join(t.TempDir(), "scratch"), Options{RequireHostTokens: tc.enforced}, &out)
			if (err != nil) != tc.fails {
				t.Fatalf("%v\n%s", err, out.String())
			}
			production, rehearsal, _ := strings.Cut(out.String(), "== recovery rehearsal on the scratch copy")
			if !strings.Contains(production, tc.production) || !strings.Contains(rehearsal, tc.scratch) {
				t.Fatalf("want %q in production and %q in rehearsal:\n%s", tc.production, tc.scratch, out.String())
			}
			if tc.enforced {
				s, err := store.OpenWithHostTokens(src, nil, "", true)
				if err != nil {
					t.Fatal("the production-style startup refused the unmarked snapshot", err)
				}
				defer func() { _ = s.Close() }()
				identity, err := s.AuthenticateConnectorToken(t.Context(), token, resource)
				if err != nil || identity.Account.ID != "ca_person" {
					t.Fatalf("production did not preserve the live connector token: %v", err)
				}
			}
		})
	}
}

func TestRestoreCheckFlagsUnreadableProductionConnectorGrants(t *testing.T) {
	src := preNotesBackup(t, false)
	execBackup(t, src, "ALTER TABLE ConnectorGrant RENAME COLUMN access_expires_ms TO unavailable")
	var out bytes.Buffer
	err := Run(t.Context(), src, filepath.Join(t.TempDir(), "scratch"), Options{}, &out)
	production, _, _ := strings.Cut(out.String(), "== recovery rehearsal on the scratch copy")
	if err == nil || !strings.Contains(production, "FAIL count the backup's live connector grants") {
		t.Fatalf("unreadable production grants: %v\n%s", err, out.String())
	}
}
