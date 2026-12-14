package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestTouchesAcceptLiteralPathsAndDoNotRememberBadRequests(t *testing.T) {
	for _, route := range []string{"touch", "touch_files"} {
		t.Run(route, func(t *testing.T) {
			s, _, _ := testStore(t)
			editor, registered := session(t, s, 1)
			repo := registered["repository_id"].(string)
			request := func(paths ...string) Request {
				if route == "touch_files" {
					return filesTouch(editor, "edit", ClaimGroup{Worktree: "/repo/w1", Paths: paths})
				}
				return touchRequest(editor, "edit", paths...)
			}
			for _, invalid := range []string{"", ".", "/abs", "C:/drive", "c:relative", "./C:/drive", "inside/../other", "nul\x00", `back\slash`, "a\tb"} {
				expectError(t, s, route, request("ordinary", invalid), "bad_request")
			}
			if rows := claimRetryRows(t, s); len(rows["Claim"]) != 0 || len(rows["Operation"]) != 0 {
				t.Fatal("bad requests left a claim or a retry record")
			}

			paths := []string{"app/[slug]/page.tsx", "dir:part/c:/file*?.txt", "1:/file"}
			edit := request(paths...)
			for range 2 {
				if out := call(t, s, route, edit); out["action"] != "allow" {
					t.Fatal("literal touch refused", out)
				}
			}
			var granted []string
			for _, row := range liveClaims(t, s, repo) {
				granted = append(granted, row.path)
			}
			slices.Sort(granted)
			slices.Sort(paths)
			if !slices.Equal(granted, paths) {
				t.Fatalf("stored paths %q, want %q", granted, paths)
			}
		})
	}
}

func TestExplicitClaimsRefuseGlobSyntax(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	for _, spec := range []ClaimSpec{
		{Kind: "exact", Path: "app/[slug]/page.tsx"},
		{Kind: "exact", Path: "app/file].tsx"},
		{Kind: "prefix", Path: "src/*"},
		{Kind: "prefix", Path: "src/?"},
	} {
		for route, request := range map[string]Request{
			"claim":       claimRequest(holder, spec.Path, spec.Path, spec.Kind),
			"claim_batch": batchRequest(holder, spec.Path, []ClaimSpec{spec}),
		} {
			_, err := s.Call(t.Context(), route, request)
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "bad_request" || !strings.Contains(refusal.Message, "use a prefix claim") {
				t.Errorf("%s %q: expected refusal with prefix guidance, got %v", route, spec.Path, err)
			}
		}
	}
}

func TestExplicitClaimsRefuseColon(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	// Use names cleanPath accepts (not leading drive prefixes and no glob characters)
	// so this test fails if cleanExplicitPath's colon check is removed.
	for _, spec := range []ClaimSpec{
		{Kind: "exact", Path: "dir/a:b.txt"},
		{Kind: "exact", Path: "1:/file"},
		{Kind: "prefix", Path: "dir:part"},
	} {
		filesReq := claimRequest(holder, "files-"+spec.Path, "sub/"+spec.Path, spec.Kind)
		filesReq.Checkout = &ClaimGroup{Worktree: "/repo/w1/sub", Prefix: "sub"}
		for route, request := range map[string]Request{
			"claim":       claimRequest(holder, spec.Path, spec.Path, spec.Kind),
			"claim_batch": batchRequest(holder, spec.Path, []ClaimSpec{spec}),
			"claim_files": filesReq,
		} {
			_, err := s.Call(t.Context(), route, request)
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "bad_request" || !strings.Contains(refusal.Message, "colon") {
				t.Errorf("%s %q: expected bad_request mentioning colon, got %v", route, spec.Path, err)
			}
		}
	}
}

func TestLiteralBracketClaimDoesNotBlockGlobMatchAndBlocksDirectoryPrefix(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	peer, _ := session(t, s, 2)

	const routeFile = "app/[slug]/page.tsx"
	if out := call(t, s, "touch", touchRequest(holder, "hold-route", routeFile)); out["action"] != "allow" {
		t.Fatalf("touch %q refused: %v", routeFile, out)
	}

	// [slug] is a literal path, not a character class matching "s".
	const nonMatch = "app/s/page.tsx"
	if out := call(t, s, "touch", touchRequest(peer, "edit-s", nonMatch)); out["action"] != "allow" {
		t.Fatalf("literal claim %q blocked %q on touch: %v", routeFile, nonMatch, out)
	}
	if out := call(t, s, "touch_files", filesTouch(peer, "edit-s-files", ClaimGroup{Worktree: "/repo/w2", Paths: []string{nonMatch}})); out["action"] != "allow" {
		t.Fatalf("literal claim %q blocked %q on touch_files: %v", routeFile, nonMatch, out)
	}
	call(t, s, "claim", claimRequest(peer, "claim-s", nonMatch, "exact"))
	if out := call(t, s, "check", Request{Host: "host", Worktree: "/repo/w3", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: []string{nonMatch}}); out["message"] == "" || !strings.Contains(out["message"].(string), nonMatch) {
		t.Fatalf("guard check did not report peer's own claim on %q: %v", nonMatch, out)
	}
	// Control: the exact literal path itself is still blocked for peer.
	if out := call(t, s, "touch", touchRequest(peer, "edit-route", routeFile)); out["action"] != "deny" {
		t.Fatalf("literal claim %q did not block exact match: %v", routeFile, out)
	}

	// Release peer's app/s/page.tsx so only holder's literal claim remains under app/.
	releaseAll := peer
	releaseAll.All = true
	call(t, s, "release", releaseAll)

	// A claim on a literal name must block a later prefix claim on its directory.
	for _, literal := range []struct {
		path, dir string
	}{
		{routeFile, "app"},
		{"dir/file*?.txt", "dir"},
		{"colon/a:1.txt", "colon"},
	} {
		if literal.path != routeFile {
			if out := call(t, s, "touch", touchRequest(holder, "hold-"+literal.dir, literal.path)); out["action"] != "allow" {
				t.Fatalf("touch %q refused: %v", literal.path, out)
			}
		}
		for route, req := range map[string]Request{
			"claim":       claimRequest(peer, "prefix-"+literal.dir, literal.dir, "prefix"),
			"claim_batch": batchRequest(peer, "batch-"+literal.dir, []ClaimSpec{{Kind: "prefix", Path: literal.dir}}),
		} {
			_, err := s.Call(t.Context(), route, req)
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "conflict" {
				t.Fatalf("%s prefix %q was not blocked by literal claim %q: %v", route, literal.dir, literal.path, err)
			}
			conflicts := refusal.Details.(map[string]any)["conflicts"].([]map[string]any)
			if len(conflicts) != 1 || conflicts[0]["claimed_path"] != literal.path {
				t.Fatalf("%s prefix %q conflicts = %v, want claimed_path %q", route, literal.dir, conflicts, literal.path)
			}
		}
	}

	// Control: once holder releases its claims, peer can claim prefix "app".
	releaseHolder := holder
	releaseHolder.All = true
	call(t, s, "release", releaseHolder)
	call(t, s, "claim", claimRequest(peer, "prefix-app-after-release", "app", "prefix"))
}

func TestReconcileSkipsUnusableStatusPaths(t *testing.T) {
	s, _, _ := testStore(t)
	shell, registered := session(t, s, 1)
	shell.Kind, shell.Status = "before", map[string]string{}
	call(t, s, "reconcile", shell)
	shell.Kind, shell.Status = "after", map[string]string{
		"app/[slug]/page.tsx": "??",
		"ordinary":            " M",
		"file*?:.txt":         "??",
		"../escape":           " M",
		"C:/drive":            " M",
		`back\slash`:          "??",
	}
	want := []string{"app/[slug]/page.tsx", "file*?:.txt", "ordinary"}
	out := call(t, s, "reconcile", shell)
	if !slices.Equal(out["claimed"].([]string), want) {
		t.Fatalf("claimed %v, want %q", out["claimed"], want)
	}
	wantSkipped := []string{"../escape", "C:/drive", `back\slash`}
	if got, _ := out["unchecked_paths"].([]string); !slices.Equal(got, wantSkipped) || out["unchecked_count"] != 3 || out["unchecked_truncated"] != false {
		t.Fatalf("unchecked = %v count=%v truncated=%v", out["unchecked_paths"], out["unchecked_count"], out["unchecked_truncated"])
	}
	if msg, _ := out["message"].(string); msg != "" {
		t.Fatalf("unexpected message without conflict/reserve: %q", msg)
	}
	if out := call(t, s, "reconcile", shell); len(out["claimed"].([]string)) != 0 {
		t.Fatalf("unchanged status claimed paths again: %v", out["claimed"])
	}
	// An after snapshot holding only unusable paths still updates the baseline to {}
	// and releases the session's earlier automatic claims whose paths left status.
	shell.Status = map[string]string{`back\slash`: "??"}
	onlyBad := call(t, s, "reconcile", shell)
	if msg, _ := onlyBad["message"].(string); msg != "" {
		t.Fatalf("all-unusable snapshot should not repeat warning in message: %q", msg)
	}
	if got, _ := onlyBad["unchecked_paths"].([]string); !slices.Equal(got, []string{`back\slash`}) || onlyBad["unchecked_count"] != 1 {
		t.Fatalf("all-unusable unchecked = %v count=%v", onlyBad["unchecked_paths"], onlyBad["unchecked_count"])
	}
	if rows := liveClaims(t, s, registered["repository_id"].(string)); len(rows) != 0 {
		t.Fatal("an all-unusable snapshot did not release the claims that left status", rows)
	}
}

func TestGuardCheckComparesUsablePathsAlongsideUnusableNames(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	call(t, s, "claim", claimRequest(holder, "held", "held.go", "exact"))
	base := Request{
		Host:       "host",
		Worktree:   "/repo/w2",
		RemoteURL:  "https://example.com/team/project.git",
		RootCommit: "root",
	}

	// Mixed usable (conflicting) + unusable: usable conflict blocks and odd names are reported.
	r := base
	r.Paths = []string{"a:1.txt", `back\slash`, "held.go"}
	out, err := s.Call(t.Context(), "check", r)
	if err != nil {
		t.Fatalf("guard check failed as a whole on mixed paths: %v", err)
	}
	conflicts := out["conflicts"].([]map[string]any)
	if len(conflicts) != 1 || conflicts[0]["path"] != "held.go" || !strings.Contains(out["message"].(string), "held.go is held by") {
		t.Fatalf("usable conflict missed: %v", out)
	}
	wantUnchecked := []string{"a:1.txt", `back\slash`}
	if got, _ := out["unchecked_paths"].([]string); !slices.Equal(got, wantUnchecked) || out["unchecked_count"] != 2 || out["unchecked_truncated"] != false {
		t.Fatalf("unchecked = %v count=%v truncated=%v, want %q", out["unchecked_paths"], out["unchecked_count"], out["unchecked_truncated"], wantUnchecked)
	}

	// Mixed usable (free) + unusable: message stays empty so older guards do not refuse,
	// while unchecked_paths still names the skipped file.
	r.Paths = []string{"a:1.txt", "free.go"}
	free := call(t, s, "check", r)
	if free["message"] != "" || len(free["conflicts"].([]map[string]any)) != 0 {
		t.Fatalf("conflict-free mixed check refused: %v", free)
	}
	if got, _ := free["unchecked_paths"].([]string); !slices.Equal(got, []string{"a:1.txt"}) || free["unchecked_count"] != 1 {
		t.Fatalf("free unchecked = %v count=%v", free["unchecked_paths"], free["unchecked_count"])
	}

	// All unusable: still returns bad_request so older guards warn instead of allowing silently.
	r.Paths = []string{"a:1.txt", `back\slash`}
	expectError(t, s, "check", r, "bad_request")

	// Empty paths (e.g. doctor policy probe): succeeds and omits unchecked fields.
	r.Paths = []string{}
	empty := call(t, s, "check", r)
	if _, ok := empty["unchecked_paths"]; ok {
		t.Fatalf("empty check carried unchecked_paths: %v", empty)
	}
}

func TestReconcileRecordsBaselineWhenFirstSnapshotHasOnlyUnusablePaths(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	shell, _ := session(t, s, 2)
	call(t, s, "claim", claimRequest(holder, "held", "shared.go", "exact"))

	shell.Kind = "before"
	shell.Status = map[string]string{`back\slash`: "??", "a:1.txt": " M"}
	first, err := s.Call(t.Context(), "reconcile", shell)
	if err != nil {
		t.Fatalf("first all-unusable snapshot was refused: %v", err)
	}
	if first["message"] != "" {
		t.Fatalf("before snapshot should not emit a warning message: %v", first["message"])
	}
	wantUnchecked := []string{"a:1.txt", `back\slash`}
	if got, _ := first["unchecked_paths"].([]string); !slices.Equal(got, wantUnchecked) || first["unchecked_count"] != 2 || first["unchecked_truncated"] != false {
		t.Fatalf("first snapshot unchecked = %v count=%v truncated=%v", first["unchecked_paths"], first["unchecked_count"], first["unchecked_truncated"])
	}

	shell.Kind = "after"
	shell.Status = map[string]string{`back\slash`: "??", "a:1.txt": " M", "shared.go": " M", "mine.go": "??"}
	after, err := s.Call(t.Context(), "reconcile", shell)
	if err != nil {
		t.Fatalf("after snapshot failed: %v", err)
	}
	if claimed, _ := after["claimed"].([]string); !slices.Equal(claimed, []string{"mine.go"}) {
		t.Fatalf("claimed = %v, want [mine.go]", after["claimed"])
	}
	conflicts := after["conflicts"].([]map[string]any)
	if len(conflicts) != 1 || conflicts[0]["path"] != "shared.go" {
		t.Fatalf("conflicts = %v, want shared.go", conflicts)
	}
	msg, _ := after["message"].(string)
	if !strings.Contains(msg, "shared.go is held by") || strings.Contains(msg, "skipped") {
		t.Fatalf("message = %q", msg)
	}
	if got, _ := after["unchecked_paths"].([]string); !slices.Equal(got, wantUnchecked) || after["unchecked_count"] != 2 || after["unchecked_truncated"] != false {
		t.Fatalf("after unchecked = %v count=%v truncated=%v", after["unchecked_paths"], after["unchecked_count"], after["unchecked_truncated"])
	}
}

func TestReconcileFirstAfterAllUnusableAndManySkippedPaths(t *testing.T) {
	s, _, _ := testStore(t)
	shell, _ := session(t, s, 1)

	// First snapshot ever is an after snapshot with only unusable names (> guardUncheckedLimit).
	shell.Kind = "after"
	shell.Status = map[string]string{}
	for i := range guardUncheckedLimit + 3 {
		shell.Status[fmt.Sprintf(`bad\f%03d`, i)] = "??"
	}
	first := call(t, s, "reconcile", shell)
	if msg, _ := first["message"].(string); msg != "" {
		t.Fatalf("first after all-unusable message = %q, want empty", msg)
	}
	if got, _ := first["unchecked_paths"].([]string); len(got) != guardUncheckedLimit || first["unchecked_count"] != guardUncheckedLimit+3 || first["unchecked_truncated"] != true {
		t.Fatalf("unchecked = len %d count=%v truncated=%v", len(got), first["unchecked_count"], first["unchecked_truncated"])
	}

	// Next after snapshot adds a usable file plus hits claim_reserve simultaneously:
	// reserve skip and unusable-path skip must both be reported without clobbering each other.
	shell.Status = map[string]string{`back\slash`: "??"}
	for i := range reconcileMaxClaims + 4 {
		shell.Status[fmt.Sprintf("ok/f%03d.go", i)] = "??"
	}
	after := call(t, s, "reconcile", shell)
	if len(after["claimed"].([]string)) != reconcileMaxClaims || after["skipped"] != 4 || after["skip_reason"] != skipReasonClaimReserve {
		t.Fatalf("reserve fields clobbered: claimed=%d skipped=%v reason=%v", len(after["claimed"].([]string)), after["skipped"], after["skip_reason"])
	}
	if got, _ := after["unchecked_paths"].([]string); !slices.Equal(got, []string{`back\slash`}) || after["unchecked_count"] != 1 {
		t.Fatalf("unchecked fields = %v count=%v", after["unchecked_paths"], after["unchecked_count"])
	}
	afterMsg, _ := after["message"].(string)
	if !strings.Contains(afterMsg, "left 4 unclaimed") || strings.Contains(afterMsg, `back\slash`) {
		t.Fatalf("combined message = %q", afterMsg)
	}
}

func TestReconcileKeepsRawBaselineKeysAcrossUpgrade(t *testing.T) {
	s, _, _ := testStore(t)
	shell, registered := session(t, s, 1)
	repo := registered["repository_id"].(string)

	// Simulate a baseline written before upgrade with a raw key such as "dir/".
	if _, err := s.db.ExecContext(t.Context(), "INSERT INTO ShellSnapshot VALUES(?,?)", shell.ExecutionID, `{"dir/":"??"}`); err != nil {
		t.Fatal(err)
	}

	// Next snapshot is unchanged: nothing may be attributed or claimed.
	shell.Kind = "after"
	shell.Status = map[string]string{"dir/": "??"}
	out := call(t, s, "reconcile", shell)
	if claimed := out["claimed"].([]string); len(claimed) != 0 {
		t.Fatalf("unchanged raw baseline attributed change: claimed=%v", claimed)
	}
	if conflicts := out["conflicts"].([]map[string]any); len(conflicts) != 0 || out["message"] != "" {
		t.Fatalf("unchanged raw baseline reported conflict/message: %v", out)
	}

	// Confirm the baseline still holds the raw key "dir/".
	var stored string
	if err := s.db.QueryRowContext(t.Context(), "SELECT status_json FROM ShellSnapshot WHERE execution_id=?", shell.ExecutionID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != `{"dir/":"??"}` {
		t.Fatalf("stored baseline = %s, want {\"dir/\":\"??\"}", stored)
	}

	// When a raw path actually appears (including duplicate spellings that clean to the same key),
	// it is compared and claimed once under its clean path, and released when it leaves status.
	shell.Status = map[string]string{}
	call(t, s, "reconcile", shell)
	shell.Status = map[string]string{"dir/": "??", "dir": " M"}
	added := call(t, s, "reconcile", shell)
	if claimed := added["claimed"].([]string); !slices.Equal(claimed, []string{"dir"}) {
		t.Fatalf("claimed = %v, want [dir]", claimed)
	}
	if rows := liveClaims(t, s, repo); len(rows) != 1 || rows[0].path != "dir" {
		t.Fatalf("live claims = %+v, want single clean claim on dir", rows)
	}
	shell.Status = map[string]string{}
	call(t, s, "reconcile", shell)
	if rows := liveClaims(t, s, repo); len(rows) != 0 {
		t.Fatalf("claims not released after raw paths left status: %+v", rows)
	}
}
