package doctor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestDoctorReportsTheClaimAutoScope(t *testing.T) {
	ctx := context.Background()
	checkout := gitRepoFolding(t, "false")
	for _, tc := range []struct {
		name, body, want string
	}{
		{"repository", `{"claim_auto_scope":"repository"}`, "repository. Automatic claims apply"},
		{"worktree", `{"claim_auto_scope":"worktree"}`, "worktree. Cross-worktree automatic overlaps"},
		{"unrecognized", `{"claim_auto_scope":"seat"}`, "unknown."},
		{"older hub", `{"case_policy":"folded"}`, "unknown."},
		{"malformed", `{`, "unknown."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/guard/check" || r.Method != http.MethodPost {
					t.Errorf("asked %s %s", r.Method, r.URL.Path)
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			caseWarning, scope := repositoryPolicyLines(ctx, srv.URL, "token", "this-host", checkout, srv.Client(), true)
			if caseWarning != "" || !strings.HasPrefix(scope, tc.want) {
				t.Fatalf("case %q scope %q", caseWarning, scope)
			}
		})
	}
	// The hub finds the project of a clone by the folder that it was made from.
	source := t.TempDir()
	if out, err := exec.Command("git", "-C", checkout, "remote", "add", "origin", source).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var asked hubclient.CheckRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&asked)
	}))
	defer srv.Close()
	repositoryPolicyLines(ctx, srv.URL, "token", "this-host", checkout, srv.Client(), true)
	if asked.OriginFolder != filepath.ToSlash(source) {
		t.Errorf("the doctor asked about %+v", asked)
	}
	if got, scope := repositoryPolicyLines(ctx, "http://127.0.0.1:9", "", "this-host", checkout, trapHub(t), false); got != "" || !strings.HasPrefix(scope, "unknown.") {
		t.Fatalf("hub without an authenticated connection reported case %q and scope %q", got, scope)
	}
	shown := (Result{ClaimScope: claimScopeText("worktree")}).Format()
	for _, phrase := range []string{"claim auto scope: worktree.", "for every participant", "at rebase or merge", "claims without a worktree key apply repository-wide"} {
		if !strings.Contains(shown, phrase) {
			t.Fatalf("scope report omitted %q: %s", phrase, shown)
		}
	}
}
