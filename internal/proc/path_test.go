package proc

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestOnPathRunsTheProgramThatPATHNames(t *testing.T) {
	want, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	cmd := OnPath(context.Background(), "git", "version")
	if cmd.Path != want || !filepath.IsAbs(cmd.Path) || cmd.Args[0] != "git" {
		t.Fatalf("path %q, args %q, want the program at %q", cmd.Path, cmd.Args, want)
	}
	if out, err := cmd.Output(); err != nil || len(out) == 0 {
		t.Fatalf("%q %v", out, err)
	}
}

func TestOnPathReportsAMissingProgramAtStart(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if err := OnPath(context.Background(), "git", "version").Run(); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("a program that PATH does not name: %v", err)
	}
}
