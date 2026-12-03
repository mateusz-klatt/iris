//go:build !linux && !darwin && !windows

package service

import (
	"context"
	"os"
	"testing"
)

func TestUnsupportedHost(t *testing.T) {
	home := t.TempDir()
	manager := Host(home, home, []string{"iris", "serve"})
	const want = "iris service is not supported on this OS"

	status, err := manager.Status(t.Context())
	if status != (Status{}) || err == nil || err.Error() != want {
		t.Fatalf("Status() = %+v, %v; want an empty status and %q", status, err, want)
	}
	for _, operation := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"install", manager.Install},
		{"uninstall", manager.Uninstall},
		{"start", manager.Start},
		{"stop", manager.Stop},
	} {
		t.Run(operation.name, func(t *testing.T) {
			if err := operation.run(t.Context()); err == nil || err.Error() != want {
				t.Fatalf("got %v, want %q", err, want)
			}
		})
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 0 {
		t.Fatalf("service operations changed the host directory: %v, %v", entries, err)
	}
}
