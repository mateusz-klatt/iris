package hub

import (
	"fmt"
	"slices"
	"testing"
)

func TestBatchClaimsRouteAndCapabilities(t *testing.T) {
	_, s := setup(t)
	a := register(t, s, 1)
	b := register(t, s, 2)

	// The un-opted list keeps its v0.1.15 bytes; only an opted answer names batch_claims (ADR 043).
	bound := request(t, s, "POST", "/v1/bind", map[string]any{"execution": a["execution_id"], "client": "codex", "host": "host"}, 200)
	if !slices.Equal(bound["capabilities"].([]any), []any{"shell_scope", "file_claims"}) {
		t.Fatalf("un-opted bind capabilities=%v", bound["capabilities"])
	}
	opted := request(t, s, "POST", "/v1/bind", map[string]any{"execution": a["execution_id"], "client": "codex", "host": "host", "succession_proof": true}, 200)
	if !slices.Equal(opted["capabilities"].([]any), []any{"shell_scope", "file_claims", "batch_claims", "succession_proof"}) {
		t.Fatalf("opted bind capabilities=%v", opted["capabilities"])
	}

	// Grant mixed own-repo and submodule claims in one transaction.
	r := authority(a)
	r["key"] = "batch-http"
	r["claims"] = []map[string]any{
		{"kind": "exact", "path": "a.go"},
		{"kind": "prefix", "path": "pkg/"},
	}
	r["groups"] = []map[string]any{
		{
			"worktree":    "/repo/1/frontend",
			"common_dir":  "/repo/1/.git/modules/frontend",
			"remote_url":  "https://example.com/team/frontend.git",
			"root_commit": "frontend-root",
			"prefix":      "frontend",
			"claims":      []map[string]any{{"kind": "exact", "path": "frontend/src/x.ts"}},
		},
	}
	out := request(t, s, "POST", "/v1/claims/batch", r, 200)
	claims := out["claims"].([]any)
	if len(claims) != 3 {
		t.Fatalf("got %d claims, want 3: %v", len(claims), out)
	}

	// Each fence + token works with POST /v1/claims/release.
	first := claims[0].(map[string]any)
	rel := authority(a)
	rel["fence"] = first["fence"]
	rel["token"] = first["token"]
	request(t, s, "POST", "/v1/claims/release", rel, 200)

	// Conflicting batch returns 409 conflict listing all conflicts and granting nothing.
	tryB := authority(b)
	tryB["key"] = "b-conflict"
	tryB["claims"] = []map[string]any{
		{"kind": "exact", "path": "free.go"},
		{"kind": "exact", "path": "pkg/x.go"},
	}
	tryB["groups"] = r["groups"]
	conflictResp := request(t, s, "POST", "/v1/claims/batch", tryB, 409)
	errObj := conflictResp["error"].(map[string]any)
	if errObj["code"] != "conflict" {
		t.Fatalf("expected conflict, got %v", conflictResp)
	}
	details := errObj["details"].(map[string]any)
	if len(details["conflicts"].([]any)) != 2 {
		t.Fatalf("expected 2 conflicts, got %v", details)
	}

	// Exceeding the 500-claim Execution limit returns 413 too_large with details.limit = "claim_limit".
	for batch := 0; batch < 5; batch++ {
		pad := make([]map[string]any, 100)
		for i := range pad {
			pad[i] = map[string]any{"kind": "exact", "path": fmt.Sprintf("fill-%d-%02d.go", batch, i)}
		}
		fillReq := authority(b)
		fillReq["key"] = fmt.Sprintf("fill-%d", batch)
		fillReq["claims"] = pad
		request(t, s, "POST", "/v1/claims/batch", fillReq, 200)
	}
	over := authority(b)
	over["key"] = "over-500"
	over["claims"] = []map[string]any{{"kind": "exact", "path": "too-many.go"}}
	overResp := request(t, s, "POST", "/v1/claims/batch", over, 413)
	overErr := overResp["error"].(map[string]any)
	if overErr["code"] != "too_large" || overErr["details"].(map[string]any)["limit"] != "claim_limit" {
		t.Fatalf("expected too_large claim_limit, got %v", overResp)
	}
}
