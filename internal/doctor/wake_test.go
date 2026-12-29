package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/integrate"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/wake"
)

func TestDoctorWakeConfigurationNeverClaimsArmingOrDelivery(t *testing.T) {
	config, inspect := wakeConfiguration, inspectWakes
	t.Cleanup(func() { wakeConfiguration, inspectWakes = config, inspect })
	inspectWakes = func(string) ([]wake.Inspection, error) { return nil, nil }
	for _, tc := range []struct {
		name                string
		configured, enabled bool
		err                 error
		want                string
	}{{"absent", false, false, nil, "no Codex Iris MCP entry"}, {"explicitly disabled", true, false, nil, "hooks; idle wake explicitly disabled"}, {"default on", true, true, nil, "idle wake (default); current arming and delivery are unverified"}, {"unknown", false, false, errors.New("PRIVATE_ERROR"), "unknown; Codex configuration could not be read"}} {
		wakeConfiguration = func(integrate.Layout) (bool, bool, error) { return tc.configured, tc.enabled, tc.err }
		lines := wakeReport(integrate.Layout{}, "token", time.Now())
		text := strings.Join(lines, "\n")
		if !strings.Contains(text, tc.want) || strings.Contains(text, "PRIVATE_ERROR") {
			t.Fatalf("%s: %s", tc.name, text)
		}
		if tc.enabled {
			for _, want := range []string{"one automatic wake per attention identity", "A known queue failure after an idle check can get one shared retry", "A systemError wake has one queue attempt", "Retained legacy attempts count toward that same allowance", "exec probes do not prove idle wake delivery"} {
				if !strings.Contains(text, want) {
					t.Fatalf("wake limits omit %q: %s", want, text)
				}
			}
		}
	}
	wakeConfiguration = func(integrate.Layout) (bool, bool, error) { return true, true, nil }
	for _, err := range []error{hook.ErrSessionsLocked, errors.New("PRIVATE_IO_ERROR")} {
		inspectWakes = func(string) ([]wake.Inspection, error) {
			return []wake.Inspection{{Path: "guard", Status: "unusable"}}, err
		}
		text := strings.Join(wakeReport(integrate.Layout{}, "token", time.Now()), "\n")
		want := "inspection unavailable"
		if errors.Is(err, hook.ErrSessionsLocked) {
			want = "inspection busy"
		}
		if !strings.Contains(text, want) || !strings.Contains(text, "submissions remain blocked") || strings.Contains(text, "PRIVATE_IO_ERROR") {
			t.Fatalf("unsafe error report: %s", text)
		}
	}
}

func TestDoctorWakeGuardSummariesAreBoundedAndRecoveryRequiresClosedSession(t *testing.T) {
	now := time.Unix(1800000000, 0)
	base := wake.Inspection{Path: "/private/guard\nname", Status: "usable", Client: "codex", Attempts: 1, Kind: "queue", Outcome: "unknown", Outstanding: true, StartedMS: now.Add(-11 * time.Minute).UnixMilli(), Slot0: 2}
	for _, tc := range []struct {
		name   string
		change func(*wake.Inspection)
		want   string
	}{{"old", func(*wake.Inspection) {}, "old outstanding queue wake"}, {"recent", func(g *wake.Inspection) { g.StartedMS = now.Add(-time.Minute).UnixMilli() }, "outstanding queue wake (unknown), age 1m0s"}, {"future clock", func(g *wake.Inspection) { g.StartedMS = now.Add(time.Minute).UnixMilli() }, "age 0s"}, {"consumed", func(g *wake.Inspection) { g.Outstanding = false; g.ConsumedMS = now.UnixMilli() }, "consumed queue wake; its automatic wake allowance remains spent"}, {"binary failure", func(g *wake.Inspection) {
		g.Outstanding = false
		g.Kind = "binary_check"
		g.Outcome = "failed"
		g.Slot0 = 1
	}, "known binary check failure"}, {"abort", func(g *wake.Inspection) { g.Outstanding = false; g.Outcome = "aborted" }, "queue attempt (aborted)"}, {"empty", func(g *wake.Inspection) { g.Outstanding = false; g.Kind = "" }, "no attempts"}, {"malformed", func(g *wake.Inspection) { g.Status, g.Client = "unusable", "" }, "unusable; client not recorded; submissions remain blocked"}, {"unreadable", func(g *wake.Inspection) { g.Status, g.Client = "unreadable", "" }, "unreadable; client not recorded; submissions remain blocked"}} {
		g := base
		tc.change(&g)
		line := wakeGuardLine(g, now)
		if !strings.Contains(line, tc.want) || strings.Contains(line, "\n") {
			t.Fatalf("%s: unsafe guard summary %q", tc.name, line)
		}
		if g.Status != "usable" {
			if !strings.Contains(line, neutralWakeRecovery) || strings.Contains(line, wakeRecovery) {
				t.Fatalf("an unreadable guard got another client's recovery: %s", line)
			}
		} else if g.Outstanding {
			for _, limit := range []string{"Resume a live session", "only after permanently closing that session and stopping its MCP child", "removing a live guard can admit duplicate queue entries"} {
				if !strings.Contains(line, limit) {
					t.Fatalf("unsafe recovery guidance lacks %q: %s", limit, line)
				}
			}
		}
	}
	metadata := base
	metadata.CheckedMS = now.UnixMilli()
	metadata.FailureMS = now.Add(-time.Second).UnixMilli()
	metadata.BinaryPath = "/codex\npath"
	metadata.BinaryVersion = "version\nvalue"
	metadata.ClientVersion = "client\tvalue"
	line := wakeGuardLine(metadata, now)
	for _, want := range []string{`path "/codex\npath"`, `binary version "version\nvalue"`, `client version "client\tvalue"`, "last recorded failure", "retained attempts 1/5; initial accounting spent, retained legacy accounting unused; automatic wake allowance spent"} {
		if !strings.Contains(line, want) {
			t.Fatalf("missing quoted metadata %q: %s", want, line)
		}
	}
	if strings.Contains(line, "\n") {
		t.Fatal("metadata injected a diagnostic line")
	}
	if !strings.Contains(line, "last recorded failure "+time.UnixMilli(metadata.FailureMS).UTC().Format(time.RFC3339)+": Unrecognized wake failure") {
		t.Fatal("failure time omitted its fixed fallback reason")
	}
	for _, reason := range []string{"Codex executable is not available on PATH", "Codex executable and initialized client versions differ"} {
		metadata.FailureReason = reason
		if line := wakeGuardLine(metadata, now); !strings.Contains(line, ": "+reason) {
			t.Fatalf("known failure reason was omitted: %s", line)
		}
	}
}

func TestDoctorWakeSharesItsSingleAllowanceWithRetainedLegacyAttempts(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		slot0, slot1               int
		initial, legacy, allowance string
	}{
		{"unused", 0, 0, "unused", "unused", "unused"},
		{"one initial failure", 1, 0, "one known failed attempt", "unused", "has one retry"},
		{"one retained legacy failure", 0, 1, "unused", "one known failed attempt", "has one retry"},
		{"two failures across both ledgers", 1, 1, "one known failed attempt", "one known failed attempt", "spent"},
		{"consumed initial wake", 2, 0, "spent", "unused", "spent"},
		{"retained legacy wake", 0, 2, "unused", "spent", "spent"},
		{"both ledgers spent", 2, 2, "spent", "spent", "spent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := wakeGuardLine(wake.Inspection{Path: "guard", Status: "usable", Client: "codex", Slot0: tc.slot0, Slot1: tc.slot1}, time.Now())
			want := "initial accounting " + tc.initial + ", retained legacy accounting " + tc.legacy + "; automatic wake allowance " + tc.allowance
			if !strings.Contains(line, want) || strings.Contains(line, "repeat wake allowance") {
				t.Fatalf("doctor offers a separate or incorrect wake allowance: %s", line)
			}
			if tc.allowance == "spent" && strings.Contains(line, "retry") {
				t.Fatalf("spent combined allowance offers another retry: %s", line)
			}
		})
	}
}

func TestDoctorWakeReadOnlyDiagnosticsAreLocalAndKeepOfflineExit(t *testing.T) {
	home := t.TempDir()
	token := filepath.Join(home, "hub.token")
	layout := integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }, LookPath: func(string) (string, error) { return "", os.ErrNotExist }}
	res, err := Run(context.Background(), Options{Layout: layout, TokenFile: token, HubURL: "http://127.0.0.1:1", Dir: home})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Wake) != 2 || !strings.Contains(res.Wake[0], "no Codex Iris MCP entry") || !strings.Contains(res.Wake[1], "antigravity wake: off, because Iris uses another configuration directory here") || res.ExitCode() != 1 {
		t.Fatalf("offline diagnostics changed exit behavior: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(home, "sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("offline doctor created wake state: %v", err)
	}
	text := res.Format()
	if !strings.Contains(text, res.Wake[0]+"\n") {
		t.Fatal("local wake diagnosis was omitted")
	}
	if strings.Contains((Result{}).Format(), "codex wake:") {
		t.Fatal("empty local diagnostics printed a wake proof")
	}
	if code := (Result{HubUp: true, TokenOK: true, Wake: []string{"guard is unusable"}}).ExitCode(); code != 0 {
		t.Fatal("wake diagnostics changed existing offline exit grading")
	}
	stored, err := json.Marshal(res.Report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), "codex wake:") || strings.Contains(string(stored), "Wake") {
		t.Fatal("local diagnostics changed the stored hub schema")
	}
}

func TestDoctorWakeReadsActualDefaultAndRetainedGuardWithoutSecrets(t *testing.T) {
	home := t.TempDir()
	token := filepath.Join(home, "hub.token")
	layout := integrate.Layout{Home: home, Getenv: func(string) string { return "" }}
	config, err := integrate.CodexConfig(layout)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("[mcp_servers.iris]\ncommand = \"/expected/iris\"\nargs = [\"mcp\", \"--client\", \"codex\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sessions := hook.NewSessions(token)
	guard := sessions.WakePath("codex", "session")
	if err := os.MkdirAll(filepath.Dir(guard), 0700); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"version":1,"rev":1,"client":"codex","attempts":[{"id":"00000000000000000000000000000001","kind":"queue","stream":"stream","cursor":1,"slot":0,"started_ms":100,"token":"PRIVATE_TOKEN","message":"PRIVATE_PROMPT","answer":"PRIVATE_OUTCOME","answered_ms":101,"detail":"PRIVATE_DETAIL"}],"last_failure":{"at_ms":102,"detail":"PRIVATE_FAILURE"}}`)
	if err := os.WriteFile(guard, body, 0600); err != nil {
		t.Fatal(err)
	}
	lines := wakeReport(layout, token, time.Unix(1800000000, 0))
	text := strings.Join(lines, "\n")
	for _, want := range []string{"idle wake (default); current arming and delivery are unverified", strconv.Quote(guard), "old outstanding queue wake (unknown)", "permanently closing that session and stopping its MCP child"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing actual wake evidence %q: %s", want, text)
		}
	}
	if strings.Contains(text, "PRIVATE_") {
		t.Fatal("diagnostic exported guard secrets or untrusted detail")
	}
	if !strings.Contains(text, "Unrecognized wake failure") {
		t.Fatal("unknown stored failure had no safe diagnostic reason")
	}
	after, err := os.ReadFile(guard)
	if err != nil || string(after) != string(body) {
		t.Fatal("diagnostic changed retained guard")
	}
}

func TestDoctorWakeReadsExplicitDisableAfterOrdinaryReintegration(t *testing.T) {
	home := t.TempDir()
	layout := integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }}
	if err := integrate.InstallCodexWake(layout, false); err != nil {
		t.Fatal(err)
	}
	client, _ := integrate.ByName(integrate.Codex)
	if err := client.Install(layout, nil); err != nil {
		t.Fatal(err)
	}
	lines := wakeReport(layout, filepath.Join(home, "hub.token"), time.Now())
	if len(lines) != 2 || !strings.Contains(lines[0], "idle wake explicitly disabled") {
		t.Fatalf("doctor disagrees with the preserved MCP opt-out: %v", lines)
	}
}

func TestDoctorWakeLabelsClientsAndOrdersTheirDiagnostics(t *testing.T) {
	config, inspect := wakeConfiguration, inspectWakes
	t.Cleanup(func() { wakeConfiguration, inspectWakes = config, inspect })
	wakeConfiguration = func(integrate.Layout) (bool, bool, error) { return true, true, nil }
	now := time.Unix(1800000000, 0)
	inspectWakes = func(string) ([]wake.Inspection, error) {
		return []wake.Inspection{
			{Path: "antigravity", Status: "usable", Client: "antigravity", Kind: "queue", Outcome: "unknown", Outstanding: true, StartedMS: now.UnixMilli()},
			{Path: "unknown", Status: "usable", Client: "unrecognized", Kind: "queue", Outcome: "unknown", Outstanding: true, StartedMS: now.UnixMilli()},
			{Path: "codex", Status: "usable", Client: "codex", Kind: "queue", Outstanding: true, StartedMS: now.UnixMilli()},
			{Path: "old", Status: "unusable"},
		}, nil
	}
	lines := wakeReport(integrate.Layout{}, "token", now)
	if len(lines) != 7 {
		t.Fatalf("wake report lines: %v", lines)
	}
	for i, prefix := range []string{
		"codex wake: configured tier:",
		`codex wake: guard "codex":`,
		"codex wake: Configured idle wake",
		"antigravity wake: off, because Iris uses another configuration directory here",
		`antigravity wake: guard "antigravity": outstanding queue wake (unknown), age 0s; retained`,
		`wake guard: "old": unusable; client not recorded; submissions remain blocked.`,
		`wake guard: "unknown": outstanding queue wake (unknown), age 0s; client not recognized; retained`,
	} {
		if !strings.HasPrefix(lines[i], prefix) {
			t.Fatalf("line %d = %q, want prefix %q; all lines: %v", i, lines[i], prefix, lines)
		}
	}
	for _, want := range []string{"Continue that agy conversation", "notification never reached it", "conversation is permanently closed and its wake helper has stopped"} {
		if !strings.Contains(lines[4], want) {
			t.Fatalf("Antigravity recovery lacks %q: %s", want, lines[4])
		}
	}
	if !strings.Contains(lines[5], neutralWakeRecovery) || !strings.Contains(lines[5], "submissions remain blocked") || strings.Contains(lines[5], "queue entries") {
		t.Fatalf("an unusable guard blocks submissions whichever client wrote it: %s", lines[5])
	}
	if !strings.Contains(lines[6], neutralWakeRecovery) || strings.Contains(lines[6], "submissions remain blocked") || strings.Contains(lines[6], wakeRecovery) {
		t.Fatalf("a guard of an unrecognized client got a recovery it cannot support: %s", lines[6])
	}
	if !strings.Contains(lines[1], wakeRecovery) {
		t.Fatalf("Codex recovery changed: %s", lines[1])
	}
	if text := (Result{Wake: lines}).Format(); !strings.Contains(text, strings.Join(lines, "\n")+"\n") {
		t.Fatalf("doctor changed complete wake lines: %s", text)
	}
	wakeConfiguration = func(integrate.Layout) (bool, bool, error) { return true, false, nil }
	for _, line := range wakeReport(integrate.Layout{}, "token", now) {
		if strings.Contains(line, wakeLimits) {
			t.Fatalf("disabled Codex wake printed its limits: %s", line)
		}
	}
}

// Wake that was switched off looks like wake that works until a message arrives, so doctor names
// the state in every form the marker can have, and the command that changes it.
func TestDoctorNamesTheAntigravityWakePreference(t *testing.T) {
	layout := doctorLayout(t)
	dir, err := layout.IrisConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	marker := hook.AntigravityWakePath(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	pinned, pinnedErr := dir, error(nil)
	layout.PinnedConfigDir = func() (string, error) { return pinned, pinnedErr }
	report := func() string {
		t.Helper()
		for _, line := range wakeReport(layout, filepath.Join(dir, "hub.token"), time.Now()) {
			if text, ok := strings.CutPrefix(line, "antigravity wake: "); ok {
				return text
			}
		}
		t.Fatal("doctor says nothing about Antigravity wake")
		return ""
	}
	if got := report(); !strings.HasPrefix(got, "no preference recorded, so wake is off; `iris integrate antigravity` ") {
		t.Fatalf("no marker: %s", got)
	}
	for text, want := range map[string]string{
		"off\n":         "preference off, so new mail does not wake an idle session; `iris integrate antigravity --wake` ",
		"default\n":     "preference default; ",
		"on\n":          "preference on; ",
		"mcp\n":         "preference mcp; idle wake uses the background ",
		"default-mcp\n": "preference default-mcp; idle wake uses the background ",
		"PRIVATE\n":     "preference unrecognized, so wake is off; ",
	} {
		if err := os.WriteFile(marker, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := report(); !strings.HasPrefix(got, want) || strings.Contains(got, "PRIVATE") {
			t.Fatalf("%q: %s", text, got)
		}
	}
	// The hooks never ask for the helper outside the account's default directory, so a marker there
	// must not be reported as wake that is on, nor integrate be offered as the way to turn it on.
	if err := os.WriteFile(marker, []byte("on\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pinned = filepath.Join(layout.Home, "elsewhere")
	if got := report(); !strings.HasPrefix(got, "off, because Iris uses another configuration directory") || strings.Contains(got, "integrate") {
		t.Fatalf("another directory: %s", got)
	}
	pinnedErr = errors.New("PRIVATE_ERROR")
	if got := report(); got != "preference unreadable, so wake is off" {
		t.Fatalf("no default directory: %s", got)
	}
	pinned, pinnedErr = dir, nil
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := report(); got != "preference unreadable, so wake is off" {
		t.Fatalf("a directory in the marker's place: %s", got)
	}
}

func TestDoctorWakeDiagnosticsNeverEnterTheHubReport(t *testing.T) {
	layout := doctorLayout(t)
	token := filepath.Join(layout.Home, "hub.token")
	if err := os.WriteFile(token, []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	guard := hook.NewSessions(token).WakePath("codex", "session")
	if err := os.MkdirAll(filepath.Dir(guard), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(guard, []byte(`{"version":1,"rev":0,"attempts":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	var stored []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenScopePath {
			writeBoundScope(w)
			return
		}
		if r.URL.Path == "/v1/ui/doctor" {
			stored, _ = io.ReadAll(r.Body)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	res, err := Run(context.Background(), Options{Layout: layout, HubURL: srv.URL, TokenFile: token, HTTP: srv.Client()})
	if err != nil || !res.Stored {
		t.Fatalf("doctor did not store its report: %+v, %v", res, err)
	}
	if len(res.Wake) != 3 || !strings.Contains(res.Wake[2], "client not recorded") {
		t.Fatalf("local guard diagnostic missing: %v", res.Wake)
	}
	want, err := json.Marshal(res.Report)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, want) || bytes.Contains(stored, []byte("client not recorded")) || bytes.Contains(stored, []byte(guard)) {
		t.Fatalf("hub report differs from Report or contains local wake diagnostics: %s", stored)
	}
}

func TestDoctorWakeReportsDeletedAntigravityExecutableWithRestartAdvice(t *testing.T) {
	home := t.TempDir()
	token := filepath.Join(home, "hub.token")
	layout := integrate.Layout{Home: home, Getenv: func(string) string { return "" }}
	guard := hook.NewSessions(token).WakePath("antigravity", "e28a6164-6409-4810-b8ee-df8202a16a0a")
	if err := os.MkdirAll(filepath.Dir(guard), 0o700); err != nil {
		t.Fatal(err)
	}
	const wantReason = "the running agy executable was deleted, commonly by an in-place update; restart agy if wake stays unavailable"
	body := []byte(`{"version":1,"rev":1,"client":"antigravity","binary":{"path":"/home/user/.local/bin/agy.1795283135508816615.old (deleted)","checked_ms":1000},"last_failure":{"at_ms":2000,"detail":"` + wantReason + `"},"attempts":[]}`)
	if err := os.WriteFile(guard, body, 0o600); err != nil {
		t.Fatal(err)
	}
	lines := wakeReport(layout, token, time.Unix(1800000000, 0))
	text := strings.Join(lines, "\n")
	if !strings.Contains(text, `antigravity wake: guard`) || !strings.Contains(text, ": "+wantReason) {
		t.Fatalf("doctor did not render deleted-exe Antigravity wake guidance:\n%s", text)
	}
	if strings.Contains(text, "Unrecognized wake failure") {
		t.Fatalf("deleted-exe failure fell back to unrecognized:\n%s", text)
	}
}

func TestDoctorReportsRunningAntigravityHelperStatusAndRecovery(t *testing.T) {
	origInspect := inspectAntigravityHelpers
	t.Cleanup(func() { inspectAntigravityHelpers = origInspect })

	layout := doctorLayout(t)
	dir, err := layout.IrisConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook.AntigravityWakePath(dir), []byte("default\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pinned := dir
	layout.PinnedConfigDir = func() (string, error) { return pinned, nil }
	token := filepath.Join(dir, "hub.token")

	var inspectedDir string
	inspectAntigravityHelpers = func(configDir string, _ func(int) (proc.Snapshot, bool)) ([]hook.AntigravityHelperState, error) {
		inspectedDir = configDir
		return []hook.AntigravityHelperState{
			{AgyPID: 101, Status: "live", HelperPID: 201},
			{AgyPID: 102, Status: "stopped"},
			{AgyPID: 103, Status: "arm_requested"},
			{AgyPID: 104, Status: "failed"},
			{AgyPID: 105, Status: "none"},
			{AgyPID: 106, Status: "unreadable"},
			{AgyPID: 107, Status: "unrecognized"},
		}, nil
	}

	got := wakeReport(layout, token, time.Now())
	if inspectedDir != dir {
		t.Fatalf("inspected helper dir = %q, want %q", inspectedDir, dir)
	}
	var agyLines []string
	for _, line := range got {
		if text, ok := strings.CutPrefix(line, "antigravity wake: "); ok {
			agyLines = append(agyLines, text)
		}
	}
	wantPrefixes := []string{
		"preference default; ",
		"agy pid 101: helper pid 201 running; delivery is unverified",
		"agy pid 102: helper not running for the current session; the next idle turn of an interactive session asks again if wake is on",
		"agy pid 103: helper requested, not started yet",
		"agy pid 104: helper failed or was refused, so Iris will not ask again in this agy process; ask the model to run `iris watch --client antigravity --wake`, or restart agy",
		"agy pid 105: no helper running",
		"agy pid 106: helper record unreadable; restart agy if wake stays unavailable",
		"agy pid 107: helper record unrecognized; restart agy if wake stays unavailable",
	}
	if len(agyLines) != len(wantPrefixes) {
		t.Fatalf("antigravity wake lines (%d) = %v", len(agyLines), agyLines)
	}
	for i, want := range wantPrefixes {
		if !strings.HasPrefix(agyLines[i], want) {
			t.Fatalf("line %d = %q, want prefix %q", i, agyLines[i], want)
		}
	}

	// Unreadable helper directory reports a fixed message without leaking OS errors.
	inspectAntigravityHelpers = func(string, func(int) (proc.Snapshot, bool)) ([]hook.AntigravityHelperState, error) {
		return nil, errors.New("PRIVATE_DIR_ERROR")
	}
	errText := strings.Join(wakeReport(layout, token, time.Now()), "\n")
	if !strings.Contains(errText, "antigravity wake: helper records unreadable") || strings.Contains(errText, "PRIVATE_DIR_ERROR") {
		t.Fatalf("unreadable helper dir output:\n%s", errText)
	}

	// Non-default config directory skips helper inspection altogether.
	called := false
	inspectAntigravityHelpers = func(string, func(int) (proc.Snapshot, bool)) ([]hook.AntigravityHelperState, error) {
		called = true
		return []hook.AntigravityHelperState{{AgyPID: 999, Status: "failed"}}, nil
	}
	pinned = filepath.Join(layout.Home, "elsewhere")
	otherText := strings.Join(wakeReport(layout, token, time.Now()), "\n")
	if called || strings.Contains(otherText, "agy pid 999") {
		t.Fatalf("non-default directory inspected helpers: called=%v\n%s", called, otherText)
	}
}

func TestDoctorReadsOnDiskAntigravityHelperRecordWithoutLeakingSecretsOrChangingHubReport(t *testing.T) {
	selfPID := os.Getpid()
	selfSnap, ok := proc.Lookup(selfPID)
	if !ok {
		t.Fatal("proc.Lookup(os.Getpid()) failed")
	}
	layout := doctorLayout(t)
	dir, err := layout.IrisConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	helperDir := filepath.Join(dir, "antigravity-helpers")
	if err := os.MkdirAll(helperDir, 0o700); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(dir, "hub.token")
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook.AntigravityWakePath(dir), []byte("on\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	record := `{"current_session_id":"PRIVATE_SESSION","helper":{"status":"failed","session_id":"PRIVATE_SESSION","attempt_id":"PRIVATE_ATTEMPT"}}`
	recordPath := filepath.Join(helperDir, fmt.Sprintf("%d-%d.json", selfPID, selfSnap.StartMS))
	if err := os.WriteFile(recordPath, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	layout.PinnedConfigDir = func() (string, error) { return dir, nil }

	var stored []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenScopePath {
			writeBoundScope(w)
			return
		}
		if r.URL.Path == "/v1/ui/doctor" {
			stored, _ = io.ReadAll(r.Body)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	res, err := Run(context.Background(), Options{Layout: layout, HubURL: srv.URL, TokenFile: token, HTTP: srv.Client()})
	if err != nil || !res.Stored {
		t.Fatalf("doctor did not store its report: %+v, %v", res, err)
	}
	formatted := res.Format()
	want := fmt.Sprintf("antigravity wake: agy pid %d: helper failed or was refused", selfPID)
	if !strings.Contains(formatted, want) {
		t.Fatalf("formatted output lacks failed helper line %q:\n%s", want, formatted)
	}
	for _, secret := range []string{"PRIVATE_SESSION", "PRIVATE_ATTEMPT"} {
		if strings.Contains(formatted, secret) || bytes.Contains(stored, []byte(secret)) {
			t.Fatalf("helper diagnostic leaked %q", secret)
		}
	}
	if bytes.Contains(stored, []byte("helper failed")) || bytes.Contains(stored, []byte(fmt.Sprintf("agy pid %d", selfPID))) {
		t.Fatalf("local helper diagnostic entered stored hub report: %s", stored)
	}
}

func TestDoctorReportsAntigravityMCPWaitModeAndWaiterStates(t *testing.T) {
	origInspect := inspectAntigravityHelpers
	t.Cleanup(func() { inspectAntigravityHelpers = origInspect })

	layout := doctorLayout(t)
	dir, err := layout.IrisConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook.AntigravityWakePath(dir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	layout.PinnedConfigDir = func() (string, error) { return dir, nil }
	token := filepath.Join(dir, "hub.token")

	inspectAntigravityHelpers = func(string, func(int) (proc.Snapshot, bool)) ([]hook.AntigravityHelperState, error) {
		return []hook.AntigravityHelperState{
			{AgyPID: 301, Status: "none", WaiterStatus: "waiting", WaiterPID: 401},
			{AgyPID: 302, Status: "none", WaiterStatus: "ask_requested"},
			{AgyPID: 303, Status: "none", WaiterStatus: "not_waiting"},
			{AgyPID: 304, Status: "none", WaiterStatus: "none"},
			{AgyPID: 305, Status: "unreadable", WaiterStatus: "unreadable"},
			{AgyPID: 306, Status: "none", WaiterStatus: "unrecognized"},
		}, nil
	}

	var agyLines []string
	for _, line := range wakeReport(layout, token, time.Now()) {
		if text, ok := strings.CutPrefix(line, "antigravity wake: "); ok {
			agyLines = append(agyLines, text)
		}
	}
	wantPrefixes := []string{
		"preference mcp; idle wake uses the background `wait_for_attention` MCP tool instead of the detached helper; delivery is unverified",
		"agy pid 301: waiting tool active (mcp pid 401); delivery is unverified",
		"agy pid 302: waiting tool requested, not waiting yet",
		"agy pid 303: no waiting tool running (last request was not answered); ask the model to call `wait_for_attention`",
		"agy pid 304: no waiting tool running",
		"agy pid 305: helper record unreadable; restart agy if wake stays unavailable",
		"agy pid 306: waiting tool record unrecognized; restart agy if wake stays unavailable",
	}
	if len(agyLines) != len(wantPrefixes) {
		t.Fatalf("mcp wake lines (%d) = %v", len(agyLines), agyLines)
	}
	for i, want := range wantPrefixes {
		if agyLines[i] != want {
			t.Fatalf("line %d = %q, want %q", i, agyLines[i], want)
		}
	}
}
