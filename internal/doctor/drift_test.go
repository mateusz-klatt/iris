package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/integrate"
)

func doctorRow(t *testing.T, layout integrate.Layout, client string) ClientReport {
	t.Helper()
	return doctorRowAs(t, layout, client, "")
}

// doctorRowAs runs doctor as if it were the binary self, so a test can say whether the hooks'
// iris is the one doctor runs from.
func doctorRowAs(t *testing.T, layout integrate.Layout, client, self string) ClientReport {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	res, err := Run(context.Background(), Options{Layout: layout, HubURL: srv.URL, TokenFile: filepath.Join(layout.Home, "hub.token"), HTTP: srv.Client(), Self: self})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range res.Report.Clients {
		if row.Client == client {
			return row
		}
	}
	t.Fatalf("no row for %s", client)
	return ClientReport{}
}

// The canary runs only sessionStart. With preToolUse gone, nothing guards an edit, and the
// row says so instead of ok (gap review C3).
func TestAPartialIntegrationNeedsAHuman(t *testing.T) {
	t.Setenv("IRIS_FAKE_STDOUT", "{}")
	t.Setenv("IRIS_FAKE_EXIT", "0")
	layout := doctorLayout(t)
	cursor, _ := integrate.ByName(integrate.Cursor)
	if err := cursor.Install(layout, nil); err != nil {
		t.Fatal(err)
	}
	// The test layout has no cursor binary, which doctor says; a complete integration has no drift.
	if row := doctorRow(t, layout, integrate.Cursor); strings.Contains(row.Detail, "differs") {
		t.Fatalf("a complete integration: %+v", row)
	}
	files, _ := cursor.Files(layout)
	raw, _ := os.ReadFile(files[0])
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc["hooks"].(map[string]any), "preToolUse")
	edited, _ := json.Marshal(doc)
	if err := os.WriteFile(files[0], edited, 0o600); err != nil {
		t.Fatal(err)
	}
	row := doctorRow(t, layout, integrate.Cursor)
	want := "configuration differs from what iris integrate installs (" + filepath.Join("~", ".cursor", "hooks.json") + "): run iris integrate cursor"
	if layout.OS() == "windows" {
		want = joinDetail(want, cursorBashNotObserved)
	}
	if row.Status != StatusNeedsHuman || row.Detail != want {
		t.Fatalf("%+v", row)
	}
}

// A new iris can register an event that an older one did not, as #1011 did for a failed tool. The
// client calls nothing for it until iris integrate has run again, so until then doctor asks for that.
func TestAnIntegrationFromAnOlderIrisNeedsAHuman(t *testing.T) {
	t.Setenv("IRIS_FAKE_STDOUT", "{}")
	t.Setenv("IRIS_FAKE_EXIT", "0")
	layout := doctorLayout(t)
	claude, _ := integrate.ByName(integrate.Claude)
	if err := claude.Install(layout, noPlugins{}); err != nil {
		t.Fatal(err)
	}
	plugin := filepath.Join("state", "plugins", "claude-marketplace", "plugins", "iris", "hooks", "hooks.json")
	hooks := filepath.Join(layout.Home, plugin)
	raw, err := os.ReadFile(hooks)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err = json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc["hooks"].(map[string]any), "PostToolUseFailure")
	older, _ := json.Marshal(doc)
	if err = os.WriteFile(hooks, older, 0o600); err != nil {
		t.Fatal(err)
	}
	row := doctorRow(t, layout, integrate.Claude)
	want := "configuration differs from what iris integrate installs (" + filepath.Join("~", plugin) + "): run iris integrate claude"
	if row.Status != StatusNeedsHuman || row.Detail != want {
		t.Fatalf("%+v", row)
	}
	if err = claude.Install(layout, noPlugins{}); err != nil {
		t.Fatal(err)
	}
	if row = doctorRow(t, layout, integrate.Claude); strings.Contains(row.Detail, "differs") {
		t.Fatalf("after iris integrate: %+v", row)
	}
}

// A file the canary does not read can still be broken. Doctor cannot tell what it holds, so
// the client is not protected as far as it knows.
func TestABrokenFileBesideTheCanaryIsSilent(t *testing.T) {
	t.Setenv("IRIS_FAKE_STDOUT", "{}")
	t.Setenv("IRIS_FAKE_EXIT", "0")
	layout := doctorLayout(t)
	cursor, _ := integrate.ByName(integrate.Cursor)
	if err := cursor.Install(layout, nil); err != nil {
		t.Fatal(err)
	}
	files, _ := cursor.Files(layout)
	if err := os.WriteFile(files[1], []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if row := doctorRow(t, layout, integrate.Cursor); row.Status != StatusSilent || row.Detail == "" {
		t.Fatalf("%+v", row)
	}
}

// A configuration outside the home directory, as with CODEX_HOME, is named in full.
func TestDriftOutsideHomeKeepsItsPath(t *testing.T) {
	t.Setenv("IRIS_FAKE_STDOUT", "{}")
	t.Setenv("IRIS_FAKE_EXIT", "0")
	layout := doctorLayout(t)
	elsewhere := t.TempDir()
	layout.Getenv = func(name string) string {
		if name == "CODEX_HOME" {
			return elsewhere
		}
		return ""
	}
	codex, _ := integrate.ByName(integrate.Codex)
	if err := codex.Install(layout, nil); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(elsewhere, "config.toml")
	if err := os.WriteFile(config, []byte("# the mcp block is gone\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "configuration differs from what iris integrate installs (" + config + "): run iris integrate codex"
	row := doctorRow(t, layout, integrate.Codex)
	if row.Status != StatusNeedsHuman || !strings.Contains(row.Detail, want) {
		t.Fatalf("%+v", row)
	}
	for _, history := range []struct {
		status, stage, failure, detail string
		count                          int
	}{
		{StatusSilent, "decode", "invalid JSON at byte 1", "hook failed open in the last 24 h", 1},
		{StatusSlow, "shell status", "shell reconciliation passed its deadline", "11 shell reconciliations ran past their budget", slowLimit + 1},
	} {
		t.Run(history.status, func(t *testing.T) {
			entry := fmt.Sprintf(`{"time":%q,"client":"codex","event":"post_tool","stage":%q,"error":%q}`+"\n",
				time.Now().Format(time.RFC3339), history.stage, history.failure)
			if err := os.WriteFile(filepath.Join(layout.Home, "hook-failures.log"), []byte(strings.Repeat(entry, history.count)), 0o600); err != nil {
				t.Fatal(err)
			}
			row := doctorRow(t, layout, integrate.Codex)
			if row.Status != history.status || !strings.Contains(row.Detail, want+"; "+history.detail) {
				t.Fatalf("missing current drift or failure history: %+v", row)
			}
		})
	}
}

// A stand-in that answers {} and exits 0, such as a guard wrapper that never runs Iris, used to
// pass. Only iris hook answers doctor's nonce, so without that receipt the row is silent.
func TestAHookThatDoesNotReachIrisIsSilent(t *testing.T) {
	t.Setenv("IRIS_FAKE_STDOUT", "{}")
	t.Setenv("IRIS_FAKE_EXIT", "0")
	layout := doctorLayout(t)
	codex, _ := integrate.ByName(integrate.Codex)
	if err := codex.Install(layout, nil); err != nil {
		t.Fatal(err)
	}
	if row := doctorRow(t, layout, integrate.Codex); row.Status == StatusSilent {
		t.Fatalf("with a receipt: %+v", row)
	}
	t.Setenv("IRIS_FAKE_NO_RECEIPT", "1")
	// Run from the very iris the hooks call, a missing receipt can only be a stand-in.
	row := doctorRowAs(t, layout, integrate.Codex, layout.Iris())
	if row.Status != StatusSilent || !strings.Contains(row.Detail, "not from Iris") {
		t.Fatalf("%+v", row)
	}
}

// Run from another binary, such as a new build before the old one is replaced, the hooks' iris
// may just predate the receipt. Doctor says so and names it, instead of calling it not Iris.
func TestAHookFromAnotherIrisBinaryIsNamed(t *testing.T) {
	t.Setenv("IRIS_FAKE_STDOUT", "{}")
	t.Setenv("IRIS_FAKE_EXIT", "0")
	t.Setenv("IRIS_FAKE_NO_RECEIPT", "1")
	layout := doctorLayout(t)
	codex, _ := integrate.ByName(integrate.Codex)
	if err := codex.Install(layout, nil); err != nil {
		t.Fatal(err)
	}
	// This test binary is the doctor here, which is not the hooks' iris.
	row := doctorRow(t, layout, integrate.Codex)
	want := "the hooks run another iris than this doctor, " + layout.Iris() + " (version {})"
	if row.Status != StatusNeedsHuman || !strings.HasPrefix(row.Detail, want) {
		t.Fatalf("%+v", row)
	}
}

// A version check that fails or times out is reported as such, never as a version.
func TestAFailedVersionCheckIsSaid(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "version check timed out"},
		{errors.New("exit status 3"), "version check failed: exit status 3"},
		{nil, "version 1.2.3"},
	} {
		if got := describeVersion("1.2.3", tc.err); got != tc.want {
			t.Fatalf("%v: %q, want %q", tc.err, got, tc.want)
		}
	}
}
