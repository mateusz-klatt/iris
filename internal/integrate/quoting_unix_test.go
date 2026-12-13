//go:build !windows

package integrate

import (
	"os/exec"
	"testing"
)

func TestShellQuotingRoundTripInPOSIXShell(t *testing.T) {
	folders := []string{
		"R&D",
		"a(b)",
		"a;b",
		"a,b",
		"a^b",
		"100%",
		"$HOME",
		"O'Brien",
		"O\u2019Brien",
		"plain",
		"my dir",
	}
	for _, folder := range folders {
		t.Run(folder, func(t *testing.T) {
			path := "/opt/" + folder + "/iris"
			out, err := exec.Command("/bin/sh", "-c", "printf '%s' "+shellQuote(path)).CombinedOutput()
			if err != nil {
				t.Fatalf("/bin/sh failed: %v (%s)", err, out)
			}
			if string(out) != path {
				t.Fatalf("sh parsed %q as %q, want %q", shellQuote(path), string(out), path)
			}
		})
	}
}
