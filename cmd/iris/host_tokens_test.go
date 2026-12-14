package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestAdminMarkRestoredRequiresHostTokensOffline(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "copy.db")
	source, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	if _, err := source.AddToken(ctx, "legacy"); err != nil {
		t.Fatal(err)
	}
	if _, err := source.AddHostToken(ctx, "bound", "host-a"); err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := adminCommand(ctx, nil, []string{"mark-restored", "--require-host-tokens", path}, &out); err != nil {
		t.Fatal(err)
	}
	want := "restore marker set in " + path + ": copied named tokens revoked and host-bound tokens required (ADR 040). The next hub start runs on a new stream (ADR 006)\n"
	if got := out.String(); got != want {
		t.Fatalf("restore report %q, want %q", got, want)
	}
	if _, err := os.Lstat(path + ".host-tokens"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("offline preparation touched the deployment marker: %v", err)
	}

	prepared, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prepared.Close() })
	if !prepared.HostTokensEnforced() || !prepared.Restored() {
		t.Fatal("prepared copy did not reopen enforced on a restored stream")
	}
	tokens, err := prepared.ListTokens(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 2 || tokens[0]["name"] != "bound" || tokens[0]["revoked_ms"] == nil ||
		tokens[1]["name"] != "legacy" || tokens[1]["revoked_ms"] == nil {
		t.Fatalf("copied credentials were not both retained as revoked: %v", tokens)
	}
}

func TestServeRequireHostTokensRefusesLegacyAtStartup(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.db")
	ownerPath := filepath.Join(dir, "owner.token")
	source, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	legacy, err := source.AddToken(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}

	err = run([]string{"serve", "--listen", "127.0.0.1:0", "--db", path, "--token-file", ownerPath, "--require-host-tokens"})
	if err == nil || !strings.Contains(err.Error(), "active unbound host tokens") {
		t.Fatalf("expected refusal before serving with an unbound token: %v", err)
	}
	if info, err := os.Stat(ownerPath); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("startup did not prepare the owner token before checking the store: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "host-tokens")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused startup published the enforcement marker: %v", err)
	}
	reopened, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if reopened.HostTokensEnforced() {
		t.Fatal("refused startup committed the enforcement policy")
	}
	if name, err := reopened.LookupToken(ctx, legacy); err != nil || name != "legacy" {
		t.Fatalf("legacy credential changed after refused startup: %q, %v", name, err)
	}
}

// iris serve creates a missing marker directory before the store can publish into it, and an
// impossible one fails startup before any state is written.
func TestServeCreatesTheMarkerDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.db")
	source, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.AddToken(t.Context(), "legacy"); err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state", "iris")
	// The unbound credential makes the enforced start refuse after the directory is prepared.
	err = run([]string{"serve", "--listen", "127.0.0.1:0", "--db", path, "--token-file", filepath.Join(state, "owner.token"), "--require-host-tokens"})
	if err == nil || !strings.Contains(err.Error(), "active unbound host tokens") {
		t.Fatalf("expected the legacy refusal: %v", err)
	}
	if info, err := os.Stat(state); err != nil || !info.IsDir() {
		t.Fatalf("marker directory was not created: %v", err)
	}

	blocker := filepath.Join(dir, "a-file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err = run([]string{"serve", "--listen", "127.0.0.1:0", "--db", path, "--token-file", filepath.Join(blocker, "owner.token")})
	if err == nil || strings.Contains(err.Error(), "active unbound host tokens") {
		t.Fatalf("an impossible marker directory did not stop startup first: %v", err)
	}
}
