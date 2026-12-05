package doctor

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/integrate"
)

const testCursorVersion = "2026.11.22-e9042b2"

// Captured on macOS Intel on 2026-12-01 with Grok 2.0.5. Both
// ~/.local/bin/cursor-agent --version and ~/.local/bin/cursor-agent --help
// exited 0, with stdout and stderr combined in the saved output.
const unifiedGrokCaptureExit = 0

func unifiedGrokCapture(t *testing.T, flag string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "unified-grok-2.0.5-macos-"+flag+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestDoctorCursorResolvedVersion(t *testing.T) {
	bin, err := integrate.PlaceFake(t.TempDir(), "client")
	if err != nil {
		t.Fatal(err)
	}
	version := strings.TrimSpace(unifiedGrokCapture(t, "version"))
	const unixRefusal = "; not run as Cursor. Versioned Cursor binaries may remain under ~/.local/share/cursor-agent/versions/ (no automatic fallback)"
	const windowsRefusal = "; not run as Cursor. No automatic fallback to a versioned Cursor installation"
	for _, tc := range []struct {
		name, stdout, alias, goos, status string
		refusal, history, historyDetail   string
		msystem                           string
		historyCount, exitCode            int
	}{
		{name: "captured unified version", stdout: version, alias: "cursor-agent", goos: "darwin",
			status: StatusNeedsHuman, refusal: unixRefusal},
		{name: "Windows replacement without Git Bash hint", stdout: version, alias: "cursor-agent", goos: "windows",
			status: StatusNeedsHuman, refusal: windowsRefusal},
		{name: "prefix alone with slow history", stdout: strings.TrimSuffix(version, " [unified]"), alias: "cursor-agent", goos: "linux",
			status: StatusSlow, refusal: unixRefusal, history: "shell reconciliation passed its deadline", historyCount: 11, exitCode: 1,
			historyDetail: "; 11 shell reconciliations ran past their budget (1s, or 300ms for a hub on this machine) in 24 h, " +
				"so those commands' changes went unclaimed; git status or the hub is slow here, as on a big or cold worktree, a loaded machine or a slow network"},
		{name: "marker alone via agent with failed history", stdout: strings.TrimPrefix(version, "grok "), alias: "agent", goos: "windows",
			status: StatusSilent, refusal: windowsRefusal, msystem: "MINGW64", history: "test hook failure", historyCount: 1, exitCode: 1,
			historyDetail: "; hook failed open in the last 24 h; edits may have gone unclaimed: PostToolUse shell status: test hook failure, at 01:00 UTC"},
		{name: "real Cursor version", stdout: testCursorVersion, alias: "cursor-agent", goos: "darwin", status: StatusNotConfigured},
		{name: "help banner alone is not a version signal", stdout: unifiedGrokCapture(t, "help"), alias: "cursor-agent", goos: "darwin", status: StatusNotConfigured},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("IRIS_FAKE_STDOUT", tc.stdout)
			t.Setenv("IRIS_FAKE_EXIT", strconv.Itoa(unifiedGrokCaptureExit))
			layout := emptyLayout(t)
			layout.GOOS = tc.goos
			layout.Getenv = func(key string) string {
				if key == "MSYSTEM" {
					return tc.msystem
				}
				return ""
			}
			layout.LookPath = func(name string) (string, error) {
				if name == tc.alias {
					return bin, nil
				}
				return "", os.ErrNotExist
			}
			now := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
			token := filepath.Join(layout.Home, "hub.token")
			if err := os.WriteFile(token, []byte("test-token\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.historyCount > 0 {
				line := fmt.Sprintf(`{"time":%q,"client":"cursor","event":"PostToolUse","stage":"shell status","error":%q}`+"\n",
					now.Format(time.RFC3339), tc.history)
				if err := os.WriteFile(filepath.Join(layout.Home, "hook-failures.log"), []byte(strings.Repeat(line, tc.historyCount)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			res, err := Run(context.Background(), Options{
				Layout: layout, Dir: layout.Home, HubURL: "https://hub.example", TokenFile: token,
				HTTP: &http.Client{Transport: hubStub{}}, Now: func() time.Time { return now }, VersionTimeout: time.Minute,
			})
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(res.Report.Clients, func(row ClientReport) bool { return row.Client == integrate.Cursor })
			if i < 0 {
				t.Fatal(res.Format())
			}
			row := res.Report.Clients[i]
			firstLine, _, _ := strings.Cut(tc.stdout, "\n")
			if row.Status != tc.status {
				t.Fatalf("want %s, got %+v", tc.status, row)
			}
			if got := res.ExitCode(); got != tc.exitCode {
				t.Fatalf("exit code = %d, want %d:\n%s", got, tc.exitCode, res.Format())
			}
			if tc.refusal == "" {
				if row.Version != firstLine || row.Detail != "configuration is absent" {
					t.Fatalf("ordinary version check changed: %+v", row)
				}
				return
			}
			finding := "Cursor CLI replaced by Grok Build (unified): " + bin + " reports " + firstLine
			wantDetail := finding + tc.historyDetail
			if row.Version != "" || row.Detail != wantDetail || !strings.Contains(res.Format(), "cursor\t"+tc.status+"\t\t"+wantDetail) {
				t.Fatalf("want detail %q, got:\n%s", wantDetail, res.Format())
			}
			layout.LookPath = func(name string) (string, error) {
				t.Fatalf("an unverified Cursor should not resolve another binary: %s", name)
				return "", os.ErrNotExist
			}
			for _, only := range []string{"", integrate.Cursor} {
				plans, skipped := LivePlans(layout, []ClientReport{row}, only)
				if len(plans) != 0 || !slices.Equal(skipped, []string{"cursor: unverified: " + finding + tc.refusal}) {
					t.Fatalf("only %q: plans %+v, skipped %v", only, plans, skipped)
				}
			}
		})
	}
}

func TestVersionBaselines(t *testing.T) {
	cases := []struct {
		client, version, warning string
		legacy                   bool
	}{
		{"claude", "2.1.318 (Claude Code)", "", false},
		{"codex", "codex-cli 0.163.0", "0.166.0", false},
		{"copilot", "GitHub Copilot CLI 1.0.105.", "", false},
		{"cursor", "2026.08.11-e8db854", "2026.11.05", false},
		{"antigravity", "1.1.18", "1.5.1", false},
		{"grok", "grok 1.0.5 (5115b46bc9) [stable]", "1.0.77", false},
		{"kimi", "0.38.0", "", true},
		{"kimi", "Kimi Code 1.9.99", "", true},
		{"kimi", "Kimi Code 2.0.0", "2.5.1", false},
		{"kimi", "Kimi Code 2.5.1", "", false},
		{"grok", "grok 1.0.100", "", false},
		{"grok", "development build", "", false},
		{"kimi", "development build", "", false},
		{"grok", "99999999999999999999999999.0.0", "", false},
		{"unmeasured", "1.2.3", "", false},
	}
	for _, tc := range cases {
		for _, status := range []string{StatusOK, StatusSilent, StatusNeedsHuman, StatusNotConfigured} {
			t.Run(tc.client+"/"+tc.version+"/"+status, func(t *testing.T) {
				row := ClientReport{Client: tc.client, Version: tc.version, Status: status, Detail: "existing detail"}
				applyVersion(&row)
				if tc.legacy {
					if row.Status != StatusNeedsHuman || row.Detail != "Kimi Code older than version 2; Iris needs version 2 or later" {
						t.Fatalf("%+v", row)
					}
					return
				}
				want := "existing detail"
				if tc.warning != "" {
					want += "; older than the tested " + tc.warning
				}
				if row.Status != status || row.Detail != want {
					t.Fatalf("%+v want detail %s", row, want)
				}
			})
		}
	}
}
func TestTokenFormat(t *testing.T) {
	for _, tc := range []struct {
		up, valid bool
		want      string
	}{{false, false, "not checked"}, {true, false, "not valid"}, {true, true, "ok"}} {
		got := (Result{HubUp: tc.up, TokenOK: tc.valid}).Format()
		if !strings.Contains(got, "token: "+tc.want+"\n") {
			t.Fatal(got)
		}
	}
}

// TestDoctorCursorIgnoresGroksOwnAgent is a fleet host after the Cursor CLI was removed
// (2026-12-05, reported from WSL): only Grok's own ~/.grok/bin/agent remains, and it reports
// unified Grok Build. That launcher belongs to the grok row, so Cursor is simply not installed
// rather than "replaced by Grok Build".
func TestDoctorCursorIgnoresGroksOwnAgent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".grok", "bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	agent, err := integrate.PlaceFake(dir, "agent")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRIS_FAKE_STDOUT", strings.TrimSpace(unifiedGrokCapture(t, "version")))
	t.Setenv("IRIS_FAKE_EXIT", strconv.Itoa(unifiedGrokCaptureExit))
	layout := emptyLayout(t)
	layout.LookPath = func(name string) (string, error) {
		if name == "agent" {
			return agent, nil
		}
		return "", os.ErrNotExist
	}
	token := filepath.Join(layout.Home, "hub.token")
	if err := os.WriteFile(token, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), Options{
		Layout: layout, Dir: layout.Home, HubURL: "https://hub.example", TokenFile: token,
		HTTP: &http.Client{Transport: hubStub{}}, Now: time.Now, VersionTimeout: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(res.Report.Clients, func(row ClientReport) bool { return row.Client == integrate.Cursor })
	if i < 0 {
		t.Fatal(res.Format())
	}
	row := res.Report.Clients[i]
	want := "client binary not found"
	if layout.OS() == "windows" {
		// Doctor's Windows executor observation follows any Cursor row it did not mark replaced.
		want = joinDetail(want, cursorBashNotObserved)
	}
	if row.Status != StatusNotConfigured || row.Version != "" || row.Detail != want {
		t.Fatalf("cursor row = %+v\n%s", row, res.Format())
	}
}
