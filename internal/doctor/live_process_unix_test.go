//go:build !windows

package doctor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
)

func TestLiveCancellationTreatsAnEmptyGroupAsDone(t *testing.T) {
	ctx := context.Background()
	cmd := exec.CommandContext(ctx, "true")
	if out, err := combinedLiveOutput(ctx, cmd); err != nil {
		t.Fatalf("command exited: %v, output %q", err, out)
	}
	// The deadline can coincide with a successful exit. When the group
	// has gone away too, os/exec must keep that successful exit result.
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("cancelling an empty process group: %v", err)
	}
}
