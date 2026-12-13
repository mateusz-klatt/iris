package store

import (
	"errors"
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
	if out := call(t, s, "reconcile", shell); !slices.Equal(out["claimed"].([]string), want) {
		t.Fatalf("claimed %v, want %q", out["claimed"], want)
	}
	if out := call(t, s, "reconcile", shell); len(out["claimed"].([]string)) != 0 {
		t.Fatalf("unchanged status claimed paths again: %v", out["claimed"])
	}
	shell.Status = map[string]string{`back\slash`: "??"}
	expectError(t, s, "reconcile", shell, "bad_request")
	shell.Status = map[string]string{}
	call(t, s, "reconcile", shell)
	if rows := liveClaims(t, s, registered["repository_id"].(string)); len(rows) != 0 {
		t.Fatal("a clean snapshot after the refusal did not release the claims", rows)
	}
}
