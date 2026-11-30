//go:build windows

package doctor

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCursorProjectApprovalReportsADataPathWindowsCannotHold(t *testing.T) {
	_, repo, command, hub, token, _ := approvalFixture(t)
	bad := filepath.Join(t.TempDir(), "a<b")
	err := cursorProjectApproval(bad, repo, testCursorServerName, command, hub, token)
	if err == nil || strings.Contains(err.Error(), "not in the scratch data directory") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
}
