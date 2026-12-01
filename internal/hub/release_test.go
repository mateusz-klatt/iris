package hub

import (
	"net/http"
	"strings"
	"testing"
)

// POST /v1/claims/release returns HTTP 400 bad_request when all is false and fence is missing or
// non-positive (including token-only calls), leaves the claim live, and succeeds once fence and
// token are both supplied.
func TestReleaseHTTPRefusesMissingOrTokenOnlyFenceAndAcceptsFenceWithToken(t *testing.T) {
	_, s := setup(t)
	a := register(t, s, 1)
	repo := a["repository_id"].(string)

	claimReq := authority(a)
	claimReq["key"] = "claim-522"
	claimReq["kind"] = "exact"
	claimReq["path"] = "src/release.go"
	claim := request(t, s, "POST", "/v1/claims", claimReq, http.StatusOK)

	liveClaims := func() int {
		t.Helper()
		listed := request(t, s, "GET", "/v1/claims?repository_id="+repo, nil, http.StatusOK)
		return len(listed["claims"].([]any))
	}

	for _, tc := range []struct {
		name  string
		extra map[string]any
	}{
		{"token only", map[string]any{"token": claim["token"]}},
		{"omitted fence", map[string]any{}},
		{"zero fence with token", map[string]any{"fence": 0, "token": claim["token"]}},
		{"negative fence", map[string]any{"fence": -5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := authority(a)
			for k, v := range tc.extra {
				body[k] = v
			}
			resp := request(t, s, "POST", "/v1/claims/release", body, http.StatusBadRequest)
			errObj, _ := resp["error"].(map[string]any)
			msg, _ := errObj["message"].(string)
			if errObj["code"] != "bad_request" || !strings.Contains(msg, "fence") || !strings.Contains(msg, "all=true") {
				t.Fatalf("%s: unexpected error response %v", tc.name, resp)
			}
			if liveClaims() != 1 {
				t.Fatalf("%s: expected claim to stay live", tc.name)
			}
		})
	}

	// Unknown positive fence still returns 409 conflict.
	unknown := authority(a)
	unknown["fence"] = float64(999999)
	conflictResp := request(t, s, "POST", "/v1/claims/release", unknown, http.StatusConflict)
	if conflictResp["error"].(map[string]any)["code"] != "conflict" {
		t.Fatalf("unknown fence response: %v", conflictResp)
	}

	// Supplying both fence and token releases the claim cleanly.
	release := authority(a)
	release["fence"] = claim["fence"]
	release["token"] = claim["token"]
	request(t, s, "POST", "/v1/claims/release", release, http.StatusOK)
	if liveClaims() != 0 {
		t.Fatalf("expected 0 live claims after fence+token release, got %d", liveClaims())
	}
}
