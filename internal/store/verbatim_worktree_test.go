package store

import "testing"

func TestVerbatimWindowsWorktreesStayDistinctAndNormalizeExplicitClaims(t *testing.T) {
	for _, tc := range []struct {
		raw, want, sameAs, differ string
	}{
		{
			raw: `\\?\C:\outer\child `, want: "C:/outer/child ",
			sameAs: `\\?\c:\OUTER\child `, differ: `C:\outer\child`,
		},
		{
			raw: `\\?\c:\`, want: "C:/",
			sameAs: `C:\`, differ: `C:\other`,
		},
		{
			raw: `\\?\UNC\Server\Share\child `, want: "//Server/Share/child ",
			sameAs: `\\?\unc\server\share\child `, differ: `\\Server\Share\child`,
		},
		{
			raw: `\\?\other`, want: "//?/other",
			sameAs: `//?/other`, differ: `C:/other`,
		},
	} {
		if got := canonicalDisplayPath(tc.raw); got != tc.want {
			t.Errorf("canonicalDisplayPath(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if !worktreePathsEqual(tc.raw, tc.sameAs) {
			t.Errorf("worktreePathsEqual(%q, %q) = false, want true", tc.raw, tc.sameAs)
		}
		if worktreePathsEqual(tc.raw, tc.differ) {
			t.Errorf("worktreePathsEqual(%q, %q) = true, want false", tc.raw, tc.differ)
		}
	}

	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{`C:\outer\child`, `c:/outer/child/`, true},
		{`\\?\C:\outer\child `, `\\?\c:\outer\child `, true},
		{`\\?\C:\outer\child `, `C:\outer\child `, true},
		{`\\?\C:\outer\child `, `C:\outer\child`, false},
		{`\\?\UNC\srv\share\child `, `\\SRV\share\child `, true},
		{`\\?\UNC\srv\share\child `, `\\srv\share\child`, false},
		{`1:/foo`, `1:/FOO`, false},
	} {
		if got := sameWorktree(tc.a, tc.b); got != tc.want {
			t.Errorf("sameWorktree(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}

	for _, wt := range []string{`\\?\C:\src\snapper\frontend `, `\\?\UNC\srv\share\snapper\frontend `} {
		t.Run(wt, func(t *testing.T) {
			s, _, _ := testStore(t)
			parent, _ := register(t, s, "parent", `\\?\C:\src\snapper`, superRemote, "snapper-root")
			_, childRepo := register(t, s, "child", wt, frontendRemote, "frontend-root")

			checkout := ClaimGroup{
				Worktree: wt, WorktreeID: "dev:win-verbatim",
				CommonDir: `\\?\C:\src\snapper\.git\modules\frontend`,
				RemoteURL: frontendRemote, RootCommit: "frontend-root",
				Prefix: "frontend",
			}
			// Explicit claim_files must apply win32Path trimming on a verbatim Windows checkout.
			req := claimRequest(parent, "verbatim-single", "frontend./src/app.ts ", "exact")
			req.Checkout = &checkout
			call(t, s, "claim_files", req)
			singleClaims := call(t, s, "claims", Request{RepositoryID: childRepo})["claims"].([]map[string]any)
			if len(singleClaims) != 1 || singleClaims[0]["path"] != "src/app.ts" {
				t.Fatalf("claim_files on verbatim checkout = %+v, want path=src/app.ts in repo %s", singleClaims, childRepo)
			}

			// Explicit claim_batch must also apply win32Path trimming on a verbatim Windows checkout.
			batchGroup := checkout
			batchGroup.Claims = []ClaimSpec{{Kind: "exact", Path: "frontend /src/batch.ts."}}
			batchOut := call(t, s, "claim_batch", batchRequest(parent, "verbatim-batch", nil, batchGroup))
			claims := batchOut["claims"].([]map[string]any)
			if len(claims) != 1 || claims[0]["repository_id"] != childRepo || claims[0]["path"] != "src/batch.ts" {
				t.Fatalf("claim_batch on verbatim checkout = %+v, want repo=%s path=src/batch.ts", batchOut, childRepo)
			}
		})
	}
}
