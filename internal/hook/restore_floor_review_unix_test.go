//go:build !windows

package hook

import "testing"

func TestReducedShellWithMalformedProofUsesNoRestoredAuthority(t *testing.T) {
	checkDamagedReviewProof(t, "/v1/shell/scoped", false, false, reduceNextHook)
}
