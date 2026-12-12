package proc

import (
	"context"
	"os/exec"
)

// OnPath is a command for the program that PATH names now, as the user's shell finds it. It does
// not check which program that is. If there is none, Start reports it, as for exec.Command.
func OnPath(ctx context.Context, name string, args ...string) *exec.Cmd {
	path, err := exec.LookPath(name)
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Args[0] = name
	cmd.Err = err
	return cmd
}
