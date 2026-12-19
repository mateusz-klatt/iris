package store

import "testing"

func TestVerbatimWindowsWorktreesStayDistinctAndNormalizeExplicitClaims(t *testing.T) {
	for _, tc := range []struct {
		raw, want, sameAs string
		differ            []string
	}{
		{
			raw: `\\?\C:\outer\child `, want: `\\?\C:\outer\child `,
			sameAs: `\\?\c:\OUTER\child \`,
			differ: []string{`C:\outer\child`, `C:\outer\child `, `\\?\C:\outer\child.`},
		},
		{
			raw: `\\?\C:\outer\normal`, want: "C:/outer/normal",
			sameAs: `C:\outer\normal`,
			differ: []string{`C:\outer\other`},
		},
		{
			raw: `\\?\c:\`, want: "C:/",
			sameAs: `C:\`,
			differ: []string{`C:\other`},
		},
		{
			raw: `\\?\UNC\Server\Share\child `, want: `\\?\UNC\Server\Share\child `,
			sameAs: `\\?\unc\server\share\child \`,
			differ: []string{`\\Server\Share\child`, `\\Server\Share\child `, `//Server/Share/child`},
		},
		{
			raw: `\\?\UNC\Srv \Share\repo`, want: `\\?\UNC\Srv \Share\repo`,
			sameAs: `\\?\unc\srv \share\repo`,
			differ: []string{`\\Srv\Share\repo`, `\\Srv \Share\repo`},
		},
		{
			raw: `\\?\UNC\Server\Share\normal`, want: "//Server/Share/normal",
			sameAs: `//server/share/normal`,
			differ: []string{`//Server/Share/other`},
		},
		{
			raw: `\\?\other`, want: "//?/other",
			sameAs: `//?/other`,
			differ: []string{`C:/other`},
		},
	} {
		got := canonicalDisplayPath(tc.raw)
		if got != tc.want {
			t.Errorf("canonicalDisplayPath(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		// Stored display spellings must be strictly idempotent so fallback comparisons round-trip.
		if again := canonicalDisplayPath(got); again != got {
			t.Errorf("canonicalDisplayPath(%q) not idempotent: second pass = %q", tc.raw, again)
		}
		if !worktreePathsEqual(got, tc.raw) {
			t.Errorf("worktreePathsEqual(stored %q, raw %q) = false, want true", got, tc.raw)
		}
		if !worktreePathsEqual(tc.raw, tc.sameAs) {
			t.Errorf("worktreePathsEqual(%q, %q) = false, want true", tc.raw, tc.sameAs)
		}
		for _, other := range tc.differ {
			if worktreePathsEqual(tc.raw, other) || worktreePathsEqual(got, other) {
				t.Errorf("worktreePathsEqual(%q/%q, %q) = true, want false", tc.raw, got, other)
			}
		}
	}

	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{`C:\outer\child`, `c:/outer/child/`, true},
		{`C:\outer\child `, `C:\outer\child`, true},
		{`\\?\C:\outer\child `, `\\?\c:\outer\child \`, true},
		{`\\?\C:\outer\child `, `C:\outer\child`, false},
		{`\\?\C:\outer\child `, `C:\outer\child `, false},
		{`\\?\C:\outer\normal`, `C:\outer\normal`, true},
		{`\\?\UNC\srv\share\child `, `\\?\unc\SRV\share\child `, true},
		{`\\?\UNC\srv\share\child `, `\\srv\share\child`, false},
		{`\\?\UNC\srv\share\child `, `\\srv\share\child `, false},
		{`//Server/Share/repo`, `//server/share/repo/`, true},
		{`\\srv\share\repo`, `/\srv\share\repo`, false},
		{`1:/foo`, `1:/FOO`, false},
	} {
		if got := sameWorktree(tc.a, tc.b); got != tc.want {
			t.Errorf("sameWorktree(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}

	// Missing-key guard fallback: stored Claim.worktree_path must keep verbatim semantics so the
	// guard skips the exact verbatim checkout and still refuses commits from its trimmed sibling.
	for _, tc := range []struct {
		name, verbatim, caseVariant, sibling, nonVerbatimTrailing string
	}{
		{
			name:                "drive",
			verbatim:            `\\?\C:\outer\child `,
			caseVariant:         `\\?\c:\OUTER\child `,
			sibling:             `C:\outer\child`,
			nonVerbatimTrailing: `C:\outer\child `,
		},
		{
			name:                "unc",
			verbatim:            `\\?\UNC\Server\Share\outer\child `,
			caseVariant:         `\\?\unc\server\share\outer\child `,
			sibling:             `\\Server\Share\outer\child`,
			nonVerbatimTrailing: `\\Server\Share\outer\child `,
		},
	} {
		t.Run("guard-fallback-"+tc.name, func(t *testing.T) {
			s, _, _ := testStore(t)
			// Register without WorktreeID so claims have a null worktree_key and force path fallback.
			execReq, repoID := register(t, s, "holder", tc.verbatim, frontendRemote, "frontend-root")
			fence := call(t, s, "claim", claimRequest(execReq, "k1", "src/app.go", "exact"))["fence"]
			var storedPath string
			if err := s.db.QueryRow("SELECT worktree_path FROM Claim WHERE fence=?", fence).Scan(&storedPath); err != nil || storedPath != tc.verbatim {
				t.Fatalf("stored worktree_path = %q, want %q, err=%v", storedPath, tc.verbatim, err)
			}

			checkFrom := func(wt string) int {
				out := call(t, s, "check", Request{
					Host: "host", Worktree: wt, RemoteURL: frontendRemote, RootCommit: "frontend-root",
					Paths: []string{"src/app.go"},
				})
				return len(out["conflicts"].([]map[string]any))
			}

			// Under repository scope: exact verbatim checkout skips conflict; sibling and
			// non-verbatim trailing-space spellings must both report the conflict.
			if n := checkFrom(tc.verbatim); n != 0 {
				t.Fatalf("repository-scope guard from verbatim checkout reported %d conflicts, want 0", n)
			}
			if n := checkFrom(tc.sibling); n != 1 {
				t.Fatalf("repository-scope guard from sibling %q reported %d conflicts, want 1", tc.sibling, n)
			}
			if n := checkFrom(tc.nonVerbatimTrailing); n != 1 {
				t.Fatalf("repository-scope guard from non-verbatim %q reported %d conflicts, want 1", tc.nonVerbatimTrailing, n)
			}

			// Under worktree scope: case-folded verbatim checkout skips conflict; sibling and
			// non-verbatim trailing-space spellings still report the conflict.
			if _, err := s.db.Exec("UPDATE Repository SET auto_claim_scope='worktree' WHERE id=?", repoID); err != nil {
				t.Fatal(err)
			}
			if n := checkFrom(tc.caseVariant); n != 0 {
				t.Fatalf("worktree-scope guard from verbatim case variant reported %d conflicts, want 0", n)
			}
			if n := checkFrom(tc.sibling); n != 1 {
				t.Fatalf("worktree-scope guard from sibling %q reported %d conflicts, want 1", tc.sibling, n)
			}
			if n := checkFrom(tc.nonVerbatimTrailing); n != 1 {
				t.Fatalf("worktree-scope guard from non-verbatim %q reported %d conflicts, want 1", tc.nonVerbatimTrailing, n)
			}

			// Shell reconcile release fallback with no worktree_key: an automatic claim in the
			// verbatim checkout releases for its own checkout and stays intact for a sibling.
			autoClaim := claim{WorktreePath: storedPath}
			if !releasesInCheckout(autoClaim, execution{Worktree: tc.caseVariant}) {
				t.Fatalf("releasesInCheckout(%q, %q) = false, want true", storedPath, tc.caseVariant)
			}
			if releasesInCheckout(autoClaim, execution{Worktree: tc.sibling}) {
				t.Fatalf("releasesInCheckout(%q, %q) = true, want false", storedPath, tc.sibling)
			}
		})
	}

	// Grouped explicit claims in verbatim checkouts must preserve significant trailing spaces/dots
	// on both the checkout prefix (e.g. "child ") and literal checkout-relative filenames.
	for _, wt := range []string{`\\?\C:\src\snapper\child `, `\\?\UNC\srv\share\snapper\child `} {
		t.Run("grouped-verbatim-"+wt, func(t *testing.T) {
			s, _, _ := testStore(t)
			parent, _ := register(t, s, "parent", `C:\src\snapper`, superRemote, "snapper-root")
			_, childRepo := register(t, s, "child", wt, frontendRemote, "frontend-root")

			checkout := ClaimGroup{
				Worktree: wt, WorktreeID: "dev:win-verbatim",
				CommonDir: `C:\src\snapper\.git\modules\child `,
				RemoteURL: frontendRemote, RootCommit: "frontend-root",
				Prefix: "child ",
			}
			req := claimRequest(parent, "verbatim-single", "child /src/app.ts.", "exact")
			req.Checkout = &checkout
			call(t, s, "claim_files", req)
			singleClaims := call(t, s, "claims", Request{RepositoryID: childRepo})["claims"].([]map[string]any)
			if len(singleClaims) != 1 || singleClaims[0]["path"] != "src/app.ts." {
				t.Fatalf("claim_files on verbatim checkout = %+v, want path=src/app.ts. in repo %s", singleClaims, childRepo)
			}

			// Plain sibling prefix must be refused for a verbatim "child " checkout.
			wrongPrefix := claimRequest(parent, "wrong-prefix", "child/src/app.ts", "exact")
			wrongPrefix.Checkout = &checkout
			expectError(t, s, "claim_files", wrongPrefix, "bad_request")

			batchGroup := checkout
			batchGroup.Claims = []ClaimSpec{{Kind: "exact", Path: "child /src/batch.ts."}}
			batchOut := call(t, s, "claim_batch", batchRequest(parent, "verbatim-batch", nil, batchGroup))
			claims := batchOut["claims"].([]map[string]any)
			if len(claims) != 1 || claims[0]["repository_id"] != childRepo || claims[0]["path"] != "src/batch.ts." {
				t.Fatalf("claim_batch on verbatim checkout = %+v, want repo=%s path=src/batch.ts.", batchOut, childRepo)
			}
		})
	}

	// Non-verbatim Windows checkouts (including slash-spelled UNC and intermediate trailing-space
	// prefixes) still apply Win32 normalization to checkout-relative names.
	t.Run("grouped-non-verbatim-windows", func(t *testing.T) {
		s, _, _ := testStore(t)
		parent, _ := register(t, s, "parent", `//srv/share/snapper`, superRemote, "snapper-root")
		_, childRepo := register(t, s, "child", `//srv/share/snapper/frontend`, frontendRemote, "frontend-root")

		uncCheckout := ClaimGroup{
			Worktree: `//srv/share/snapper/frontend`, WorktreeID: "dev:win-unc",
			RemoteURL: frontendRemote, RootCommit: "frontend-root",
			Prefix: "frontend",
		}
		req := claimRequest(parent, "unc-win32", "frontend./src /app.ts.", "exact")
		req.Checkout = &uncCheckout
		call(t, s, "claim_files", req)

		spacedParent := ClaimGroup{
			Worktree: `C:\src\snapper\dir \frontend`, WorktreeID: "dev:win-spaced-parent",
			RemoteURL: frontendRemote, RootCommit: "frontend-root",
			Prefix: "dir /frontend",
		}
		req2 := claimRequest(parent, "spaced-parent", "dir /frontend/src./keep.ts.", "exact")
		req2.Checkout = &spacedParent
		call(t, s, "claim_files", req2)

		claims := call(t, s, "claims", Request{RepositoryID: childRepo})["claims"].([]map[string]any)
		if len(claims) != 2 || claims[0]["path"] != "src/app.ts" || claims[1]["path"] != "src/keep.ts" {
			t.Fatalf("non-verbatim Windows grouped claims = %+v, want [src/app.ts, src/keep.ts]", claims)
		}
	})
}
