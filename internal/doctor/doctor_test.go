package doctor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

func TestCodexNeedsHumanAndIsStored(t *testing.T) {
	var put []byte
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/status":
			w.WriteHeader(http.StatusOK)
		case tokenScopePath:
			writeLegacyScopeMiss(w)
		case "/v1/agents":
			auth = r.Header.Get("Authorization")
			if auth != "Bearer secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/v1/ui/doctor":
			put, _ = io.ReadAll(r.Body)
			if r.Header.Get("Authorization") != "Bearer secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("IRIS_FAKE_STDOUT", "{}")
	t.Setenv("IRIS_FAKE_EXIT", "0")
	layout := doctorLayout(t)
	codex, _ := integrate.ByName(integrate.Codex)
	if err := codex.Install(layout, nil); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(layout.Home, "hub.token")
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), Options{
		Layout:    layout,
		HubURL:    srv.URL,
		TokenFile: token,
		HTTP:      srv.Client(),
		Host:      "this-host",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.HubUp || !res.TokenOK || !res.Stored {
		t.Fatalf("hub=%v token=%v stored=%v detail=%s err=%s", res.HubUp, res.TokenOK, res.Stored, res.HubDetail, res.StoreError)
	}
	if auth != "Bearer secret" {
		t.Fatal(auth)
	}
	for _, row := range res.Report.Clients {
		if row.Client == integrate.Codex {
			if row.Status != StatusNeedsHuman || row.Detail != "Review hooks once in /hooks" {
				t.Fatalf("%+v", row)
			}
			continue
		}
		if row.Status != StatusNotConfigured {
			t.Fatalf("%s is %s", row.Client, row.Status)
		}
	}
	// The report names its host, so the hub keeps it beside other hosts' (ADR 007).
	if !strings.Contains(string(put), `"status":"needs_human"`) || !strings.Contains(string(put), `"host":"this-host","platform":"`+runtime.GOOS+`"`) {
		t.Fatalf("put body: %s", put)
	}
	if res.ExitCode() != 0 {
		t.Fatal(res.Format())
	}
}

func TestRejectedTokenIsNotStored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/ui/doctor" {
			t.Error("stored a report with a rejected token")
		}
		if r.URL.Path == tokenScopePath {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "hub.token")
	if err := os.WriteFile(token, []byte("nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), Options{
		Layout:    doctorLayout(t),
		HubURL:    srv.URL,
		TokenFile: token,
		HTTP:      srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.TokenOK || res.Stored || res.ExitCode() == 0 {
		t.Fatalf("%+v", res)
	}
}

func TestRecentHookFailureIsSilent(t *testing.T) {
	var put []byte
	const lastHook = "2026-11-06T12:59:00Z"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenScopePath {
			writeBoundScope(w)
			return
		}
		if r.URL.Path == "/v1/hooks/seen" {
			_, _ = fmt.Fprintf(w, `{"clients":{"codex":%q}}`, lastHook)
			return
		}
		if r.URL.Path == "/v1/ui/doctor" {
			put, _ = io.ReadAll(r.Body)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	home := t.TempDir()
	token := filepath.Join(home, "hub.token")
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	line := `{"time":"2026-11-06T12:00:00Z","client":"codex","event":"PreToolUse","stage":"touch","error":"hub client is not configured"}` + "\n"
	if err := os.WriteFile(filepath.Join(home, "hook-failures.log"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	layout := integrate.Layout{
		Home:     home,
		StateDir: filepath.Join(home, "state"),
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	}
	now := func() time.Time { return time.Date(2026, 11, 6, 13, 0, 0, 0, time.UTC) }
	res, err := Run(context.Background(), Options{Layout: layout, HubURL: srv.URL, TokenFile: token, HTTP: srv.Client(), Now: now})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range res.Report.Clients {
		if row.Client == integrate.Codex {
			if row.Status != StatusSilent || !strings.Contains(row.Detail, "hook failed open in the last 24 h; edits may have gone unclaimed:") || !strings.Contains(row.Detail, "hub client is not configured") || row.LastHookAt != lastHook {
				t.Fatalf("%+v", row)
			}
			continue
		}
		if row.Status != StatusNotConfigured {
			t.Fatalf("%s is %s", row.Client, row.Status)
		}
	}
	if res.ExitCode() == 0 {
		t.Fatal("a recent hook failure should fail the run")
	}
	if !strings.Contains(string(put), `"status":"silent"`) {
		t.Fatalf("stored report: %s", put)
	}
	if text := res.Format(); !strings.Contains(text, "hook failed open in the last 24 h; edits may have gone unclaimed:") || !strings.Contains(text, "last hook "+lastHook) {
		t.Fatalf("recent failure and hook activity must both be shown:\n%s", text)
	}
}

func TestBrokenCanaryIsSilent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenScopePath {
			writeBoundScope(w)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	t.Setenv("IRIS_FAKE_STDOUT", "")
	t.Setenv("IRIS_FAKE_EXIT", "1")
	layout := doctorLayout(t)
	codex, _ := integrate.ByName(integrate.Codex)
	if err := codex.Install(layout, nil); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(layout.Home, "hub.token")
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), Options{Layout: layout, HubURL: srv.URL, TokenFile: token, HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range res.Report.Clients {
		if row.Client == integrate.Codex {
			if row.Status != StatusSilent {
				t.Fatalf("%+v", row)
			}
		}
	}
	if res.ExitCode() == 0 {
		t.Fatal("silent client should fail the run")
	}
}

func doctorLayout(t *testing.T) integrate.Layout {
	t.Helper()
	home := t.TempDir()
	iris, err := integrate.PlaceFake(home, "iris")
	if err != nil {
		t.Fatal(err)
	}
	return integrate.Layout{
		Home:     home,
		StateDir: filepath.Join(home, "state"),
		Getenv:   func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "iris" {
				return iris, nil
			}
			return "", errors.New("not found")
		},
		GOOS: runtime.GOOS,
	}
}

func TestDoctorReportsConfigurationSource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer srv.Close()
	home := t.TempDir()
	layout := integrate.Layout{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(string) (string, error) { return "", os.ErrNotExist }}
	token := defaultTokenFile(layout)
	path := filepath.Join(filepath.Dir(token), "client.json")
	if err := hubclient.UpdateConfig(path, hubclient.FileConfig{Hub: srv.URL, TokenFile: token}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), Options{Layout: layout, HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if res.HubURL != srv.URL || res.HubSource != "file ("+path+")" || !strings.Contains(res.Format(), "source: file (") {
		t.Fatal(res.Format())
	}
}

func TestFailuresCountOnlyWhenRecent(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	token := filepath.Join(t.TempDir(), "hub.token")
	log := filepath.Join(filepath.Dir(token), "hook-failures.log")
	line := func(client string, at time.Time) string {
		return fmt.Sprintf(`{"time":%q,"client":%q,"event":"pre_tool","stage":"session","error":"connection refused"}`+"\n",
			at.Format(time.RFC3339), client)
	}
	body := line(integrate.Claude, now.Add(-time.Hour)) +
		line(integrate.Codex, now.Add(-48*time.Hour))
	if err := os.WriteFile(log, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	res := Result{}
	res.Report.Clients = []ClientReport{
		{Client: integrate.Claude, Status: StatusOK},
		{Client: integrate.Codex, Status: StatusOK},
	}
	if err := applyFailures(&res, token, now); err != nil {
		t.Fatal(err)
	}
	want := []string{StatusSilent, StatusOK}
	for i, row := range res.Report.Clients {
		if row.Status != want[i] {
			t.Fatalf("%s: got %s, want %s", row.Client, row.Status, want[i])
		}
	}
}

// An observation is not a failure (gap review C4): the row keeps its status, and the note
// says what was seen in the last 24 hours and how often.
func TestObservationsAreNotedNotFailed(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	token := filepath.Join(t.TempDir(), "hub.token")
	log := filepath.Join(filepath.Dir(token), "hook-observed.log")
	line := func(client, text string, at time.Time) string {
		return fmt.Sprintf(`{"time":%q,"client":%q,"event":"preToolUse","stage":"observed","error":%q}`+"\n", at.Format(time.RFC3339), client, text)
	}
	body := line(integrate.Copilot, "unknown tool view", now.Add(-time.Hour)) +
		line(integrate.Copilot, "unknown tool view", now.Add(-2*time.Hour)) +
		line(integrate.Copilot, "cross-load: ran in a session of antigravity", now.Add(-time.Hour)) +
		line(integrate.Codex, "unknown tool old", now.Add(-48*time.Hour))
	if err := os.WriteFile(log, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	res := Result{}
	res.Report.Clients = []ClientReport{
		{Client: integrate.Copilot, Status: StatusOK},
		{Client: integrate.Codex, Status: StatusOK},
	}
	if err := applyFailures(&res, token, now); err != nil {
		t.Fatal(err)
	}
	copilot, codex := res.Report.Clients[0], res.Report.Clients[1]
	if copilot.Status != StatusOK || copilot.Detail != "observed in 24 h: cross-load: ran in a session of antigravity (1); unknown tool view (2)" {
		t.Fatalf("%+v", copilot)
	}
	if codex.Status != StatusOK || codex.Detail != "" {
		t.Fatalf("an old observation counted: %+v", codex)
	}
}

// An observation log doctor cannot read is said, as an unreadable failure log is.
func TestAnUnreadableObservationLogIsReported(t *testing.T) {
	token := filepath.Join(t.TempDir(), "hub.token")
	if err := os.Mkdir(filepath.Join(filepath.Dir(token), "hook-observed.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	res := Result{}
	res.Report.Clients = []ClientReport{{Client: integrate.Copilot, Status: StatusOK}}
	if err := applyFailures(&res, token, time.Now()); err == nil {
		t.Fatal("a directory in place of the observation log was read as empty")
	}
}

func TestDoctorMergesRelocatedAndFallbackLogsByTime(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	home := t.TempDir()
	layout := integrate.Layout{
		Home:     home,
		GOOS:     "linux",
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "", os.ErrNotExist },
	}
	defaultToken := defaultTokenFile(layout)
	relocatedDir := filepath.Join(home, "relocated")
	if err := os.MkdirAll(relocatedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	relocatedToken := filepath.Join(relocatedDir, "hub.token")
	if err := hubclient.UpdateConfig(filepath.Join(filepath.Dir(defaultToken), "client.json"), hubclient.FileConfig{
		Hub:       srv.URL,
		TokenFile: relocatedToken,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(relocatedToken, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	relocatedFail := fmt.Sprintf(`{"time":%q,"client":"codex","event":"PreToolUse","stage":"decode","error":"invalid JSON at byte 1"}`+"\n", now.Add(-time.Hour).Format(time.RFC3339))
	fallbackFail := fmt.Sprintf(`{"time":%q,"client":"codex","event":"SessionStart","stage":"session","error":"hook deadline exceeded"}`+"\n", now.Add(-30*time.Minute).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(relocatedDir, "hook-failures.log"), []byte(relocatedFail), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(defaultToken), "hook-failures.log"), []byte(fallbackFail), 0o600); err != nil {
		t.Fatal(err)
	}
	relocatedObs := fmt.Sprintf(`{"time":%q,"client":"claude","event":"PreToolUse","stage":"observed","error":"unknown tool alpha"}`+"\n", now.Add(-time.Hour).Format(time.RFC3339))
	fallbackObs := fmt.Sprintf(`{"time":%q,"client":"claude","event":"mcp","stage":"observed","error":"unknown tool beta"}`+"\n", now.Add(-30*time.Minute).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(relocatedDir, "hook-observed.log"), []byte(relocatedObs), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(defaultToken), "hook-observed.log"), []byte(fallbackObs), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := Run(context.Background(), Options{Layout: layout, HTTP: srv.Client(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	var codex, claude ClientReport
	for _, row := range res.Report.Clients {
		switch row.Client {
		case integrate.Codex:
			codex = row
		case integrate.Claude:
			claude = row
		}
	}
	if codex.Status != StatusSilent || !strings.Contains(codex.Detail, "SessionStart session: hook deadline exceeded, at 11:30 UTC; PreToolUse decode: invalid JSON at byte 1, at 11:00 UTC") {
		t.Fatalf("codex did not merge relocated and fallback failures in time order: %+v", codex)
	}
	if !strings.Contains(claude.Detail, "unknown tool alpha (1)") || !strings.Contains(claude.Detail, "unknown tool beta (1)") {
		t.Fatalf("claude did not merge relocated and fallback observations: %+v", claude)
	}

	bundle := NewBundle(res, "v1.0.0", now)
	if bundle.PartialLogs || len(bundle.Failures) != 2 || len(bundle.Observations) != 1 || bundle.Observations[0].Count != 2 {
		t.Fatalf("bundle missed merged relocated+fallback counts: partial=%v failures=%+v observations=%+v", bundle.PartialLogs, bundle.Failures, bundle.Observations)
	}

	// Merging more than failureRead entries across both logs keeps the newest failureRead entries by time.
	var oldPrimary, newFallback strings.Builder
	for i := range 300 {
		fmt.Fprintf(&oldPrimary, `{"time":%q,"client":"codex","event":"PreToolUse","stage":"session","error":"hub request failed"}`+"\n", now.Add(-2*time.Hour+time.Duration(i)*time.Second).Format(time.RFC3339))
		fmt.Fprintf(&newFallback, `{"time":%q,"client":"codex","event":"PreToolUse","stage":"session","error":"hook deadline exceeded"}`+"\n", now.Add(-time.Hour+time.Duration(i)*time.Second).Format(time.RFC3339))
	}
	if err := os.WriteFile(filepath.Join(relocatedDir, "hook-failures.log"), []byte(oldPrimary.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(defaultToken), "hook-failures.log"), []byte(newFallback.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	merged, err := readMergedLog(relocatedToken, defaultToken, func(path string, limit int) ([]hook.Failure, error) {
		return hook.ReadRecentFailures(path, limit)
	})
	if err != nil || len(merged) != failureRead {
		t.Fatalf("merged len = %d, err = %v, want %d", len(merged), err, failureRead)
	}
	if merged[0].Error != "hub request failed" || merged[len(merged)-1].Error != "hook deadline exceeded" || !merged[0].Time.Before(merged[len(merged)-1].Time) {
		t.Fatalf("merged window did not retain newest entries chronologically: first=%+v last=%+v", merged[0], merged[len(merged)-1])
	}

	// An unreadable fallback failure log reports its error while preserving readable primary
	// failure and observation diagnostics in both doctor.Run and NewBundle.
	if err := os.WriteFile(filepath.Join(relocatedDir, "hook-failures.log"), []byte(relocatedFail), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(filepath.Dir(defaultToken), "hook-failures.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(filepath.Dir(defaultToken), "hook-failures.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	resPartialFail, err := Run(context.Background(), Options{Layout: layout, HTTP: srv.Client(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resPartialFail.HubDetail, "failure log:") {
		t.Fatalf("unreadable fallback failure log was not reported in HubDetail: %+v", resPartialFail)
	}
	var partialCodex, partialClaude ClientReport
	for _, row := range resPartialFail.Report.Clients {
		switch row.Client {
		case integrate.Codex:
			partialCodex = row
		case integrate.Claude:
			partialClaude = row
		}
	}
	if partialCodex.Status != StatusSilent || !strings.Contains(partialCodex.Detail, "PreToolUse decode: invalid JSON at byte 1") {
		t.Fatalf("unreadable fallback failure log hid primary failure: %+v", partialCodex)
	}
	if !strings.Contains(partialClaude.Detail, "unknown tool alpha (1)") {
		t.Fatalf("unreadable fallback failure log hid primary observation: %+v", partialClaude)
	}
	partialFailBundle := NewBundle(resPartialFail, "v1.0.0", now)
	if !partialFailBundle.PartialLogs || len(partialFailBundle.Failures) != 1 || partialFailBundle.Failures[0].Count != 1 {
		t.Fatalf("bundle dropped primary failure or PartialLogs on unreadable fallback failure log: partial=%v failures=%+v", partialFailBundle.PartialLogs, partialFailBundle.Failures)
	}

	// When the hub is also unreachable, HubDetail keeps both the hub failure and the log-read error.
	resOfflineAndLogErr, err := Run(context.Background(), Options{Layout: layout, HubURL: "http://127.0.0.1:1", HTTP: srv.Client(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resOfflineAndLogErr.HubDetail, "hub unreachable") || !strings.Contains(resOfflineAndLogErr.HubDetail, "failure log:") {
		t.Fatalf("HubDetail dropped either hub error or log-read error: %q", resOfflineAndLogErr.HubDetail)
	}

	// Restore fallback failure log and make fallback observed log unreadable: doctor and bundle
	// must report the read error while keeping primary failure and primary observation diagnostics.
	if err := os.Remove(filepath.Join(filepath.Dir(defaultToken), "hook-failures.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(filepath.Dir(defaultToken), "hook-observed.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(filepath.Dir(defaultToken), "hook-observed.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	resPartialObs, err := Run(context.Background(), Options{Layout: layout, HTTP: srv.Client(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resPartialObs.HubDetail, "failure log:") {
		t.Fatalf("unreadable fallback observed log was not reported in HubDetail: %+v", resPartialObs)
	}
	partialCodex, partialClaude = ClientReport{}, ClientReport{}
	for _, row := range resPartialObs.Report.Clients {
		switch row.Client {
		case integrate.Codex:
			partialCodex = row
		case integrate.Claude:
			partialClaude = row
		}
	}
	if partialCodex.Status != StatusSilent || !strings.Contains(partialCodex.Detail, "PreToolUse decode: invalid JSON at byte 1") {
		t.Fatalf("unreadable fallback observed log hid primary failure: %+v", partialCodex)
	}
	if !strings.Contains(partialClaude.Detail, "unknown tool alpha (1)") {
		t.Fatalf("unreadable fallback observed log hid primary observation: %+v", partialClaude)
	}
	partialObsBundle := NewBundle(resPartialObs, "v1.0.0", now)
	if !partialObsBundle.PartialLogs || len(partialObsBundle.Failures) != 1 || len(partialObsBundle.Observations) != 1 || partialObsBundle.Observations[0].Count != 1 {
		t.Fatalf("bundle dropped primary diagnostics or PartialLogs on unreadable fallback observed log: partial=%v failures=%+v observations=%+v", partialObsBundle.PartialLogs, partialObsBundle.Failures, partialObsBundle.Observations)
	}
}

func TestDoctorDoesNotDoubleCountAliasedSymlinkLogDirectory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	home := t.TempDir()
	layout := integrate.Layout{
		Home:     home,
		GOOS:     "linux",
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "", os.ErrNotExist },
	}
	defaultToken := defaultTokenFile(layout)
	defaultDir := filepath.Dir(defaultToken)
	if err := os.MkdirAll(defaultDir, 0o700); err != nil {
		t.Fatal(err)
	}
	aliasDir := filepath.Join(home, "iris-alias")
	if err := os.Symlink(defaultDir, aliasDir); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink unavailable on Windows: %v", err)
		}
		t.Fatal(err)
	}
	aliasToken := filepath.Join(aliasDir, "hub.token")
	if err := hubclient.UpdateConfig(filepath.Join(defaultDir, "client.json"), hubclient.FileConfig{
		Hub:       srv.URL,
		TokenFile: aliasToken,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(defaultToken, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Six degraded reconciliations are below slowLimit (10). Doubling via the symlink alias
	// would report 12 and flip the client to StatusSlow.
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	degradedLine := fmt.Sprintf(`{"time":%q,"client":"codex","event":"post_tool","stage":"shell status","error":"shell reconciliation passed its deadline"}`+"\n", now.Add(-10*time.Minute).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(defaultDir, "hook-failures.log"), []byte(strings.Repeat(degradedLine, 6)), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := Run(context.Background(), Options{Layout: layout, HTTP: srv.Client(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	var codex ClientReport
	for _, row := range res.Report.Clients {
		if row.Client == integrate.Codex {
			codex = row
		}
	}
	if codex.Status == StatusSlow || !strings.Contains(codex.Detail, "degraded: 6 shell reconciliation(s)") {
		t.Fatalf("symlink-aliased log directory double-counted entries: %+v", codex)
	}
	bundle := NewBundle(res, "v1.0.0", now)
	if len(bundle.Failures) != 1 || bundle.Failures[0].Count != 6 {
		t.Fatalf("bundle double-counted symlink-aliased failures: %+v", bundle.Failures)
	}
}
