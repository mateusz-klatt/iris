package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Release without all=true requires a positive fence before any claim lookup: passing token alone,
// omitting fence, or passing a non-positive fence answers bad_request without disturbing live claims,
// while owner, epoch, token and unknown-positive-fence checks remain intact.
func TestReleaseRequiresFenceOrAllAndValidatesToken(t *testing.T) {
	s, _, _ := testStore(t)
	a, ar := session(t, s, 1)
	b, _ := session(t, s, 2)
	repo := ar["repository_id"].(string)

	granted := call(t, s, "claim", claimRequest(a, "k1", "file.go", "exact"))
	fence := number(granted["fence"])
	token := granted["token"].(string)

	liveCount := func() int {
		t.Helper()
		list := call(t, s, "claims", Request{RepositoryID: repo})
		return len(list["claims"].([]map[string]any))
	}

	// Token-only, omitted fence, and negative fence all fail with bad_request and keep the claim live.
	for _, tc := range []struct {
		name string
		req  Request
	}{
		{"token only", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Token: token}},
		{"omitted fence", Request{ExecutionID: a.ExecutionID, Generation: a.Generation}},
		{"negative fence", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Fence: -1, Token: token}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := databaseState(t, s)
			_, err := s.Call(context.Background(), "release", tc.req)
			var se *Error
			if !errors.As(err, &se) || se.Code != "bad_request" || !strings.Contains(se.Message, "fence") || !strings.Contains(se.Message, "all=true") {
				t.Fatalf("release %s: got %v, want bad_request explaining fence/all=true", tc.name, err)
			}
			if liveCount() != 1 || databaseState(t, s) != before {
				t.Fatalf("release %s altered state (live claims=%d)", tc.name, liveCount())
			}
		})
	}

	// Positive unknown fence, wrong owner, and invalid token keep returning conflict.
	expectError(t, s, "release", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Fence: fence + 999}, "conflict")
	expectError(t, s, "release", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, Fence: fence, Token: token}, "conflict")
	expectError(t, s, "release", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Fence: fence, Token: "wrong-token"}, "conflict")
	if liveCount() != 1 {
		t.Fatalf("conflict release removed claim: live=%d", liveCount())
	}

	// Valid fence + matching token releases the claim.
	call(t, s, "release", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Fence: fence, Token: token})
	if liveCount() != 0 {
		t.Fatalf("expected 0 live claims after fence+token release, got %d", liveCount())
	}

	// Valid fence without token and all=true without fence both continue to succeed.
	second := call(t, s, "claim", claimRequest(a, "k2", "second.go", "exact"))
	call(t, s, "release", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Fence: number(second["fence"])})
	if liveCount() != 0 {
		t.Fatalf("expected 0 live claims after fence-only release, got %d", liveCount())
	}

	call(t, s, "claim", claimRequest(a, "k3", "third.go", "exact"))
	call(t, s, "release", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, All: true, Fence: 999999, Token: "ignored-token"})
	if liveCount() != 0 {
		t.Fatalf("expected 0 live claims after all=true release, got %d", liveCount())
	}

	// Lost/ended execution still answers lost even when fence is omitted.
	call(t, s, "end", a)
	expectError(t, s, "release", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Token: token}, "lost")
}
