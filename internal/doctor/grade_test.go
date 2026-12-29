package doctor

import (
	"context"
	"encoding/json"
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

// A shell reconcile that only ran past its budget is degraded, not broken: one slow git status
// on a cold worktree must not make a healthy client silent for a day. Many of them do deserve
// attention, and any failure that shows the hook broken still makes the client silent.
func TestFailuresAreGradedByStage(t *testing.T) {
	now := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	entry := func(client, stage, err string) string {
		return fmt.Sprintf(`{"time":%q,"client":%q,"event":"pre_tool","stage":%q,"error":%q}`+"\n",
			now.Add(-time.Hour).Format(time.RFC3339), client, stage, err)
	}
	overBudget := func(client string, n int) string {
		return strings.Repeat(entry(client, "shell status", "shell reconciliation passed its deadline"), n)
	}
	cases := []struct {
		name, log, status, detail string
		exit                      int
	}{
		{"one slow git status", overBudget(integrate.Claude, 1), StatusOK, "degraded: 1 shell reconciliation(s) ran past their budget", 0},
		{"a failed shell receipt write", entry(integrate.Claude, "shell receipt", "could not save shell receipt"), StatusOK, "1 shell receipt(s) could not be saved or read in 24 h; shell edits may have gone unclaimed", 0},
		{"a failed shell receipt read beside a broken hook", entry(integrate.Claude, "shell receipt", "could not read shell receipt") + entry(integrate.Claude, "decode", "invalid JSON at byte 1"), StatusSilent, "pre_tool decode: invalid JSON at byte 1, at 11:00 UTC; 1 shell receipt(s) could not be saved or read", 1},
		{"an unrelated shell receipt diagnostic", entry(integrate.Claude, "shell receipt", "hook deadline exceeded"), StatusSilent, "shell receipt: hook deadline exceeded", 1},
		{"ten are still degraded", overBudget(integrate.Claude, slowLimit), StatusOK, "degraded: 10", 0},
		{"more than ten are slow", overBudget(integrate.Claude, slowLimit+1), StatusSlow, "11 shell reconciliations ran past their budget (1s, or 300ms for a hub on this machine) in 24 h", 1},
		{"a broken hook beside slow ones", overBudget(integrate.Claude, 3) + entry(integrate.Claude, "decode", "invalid JSON at byte 1"), StatusSilent, "hook failed open in the last 24 h; edits may have gone unclaimed: pre_tool decode: invalid JSON at byte 1", 1},
		{"a lost session without proof", entry(integrate.Claude, "shell session", "hub request failed: lost"), StatusSilent, "shell session: hub request failed: lost", 1},
		{"a repository that the member can't write to", entry(integrate.Claude, "session", "hub request failed: forbidden"), StatusSilent, "pre_tool session: hub request failed: forbidden, at 11:00 UTC; forbidden means that this computer was added by a member, who has no write access to the repository of that checkout. Hooks claim nothing there until an operator gives the account rw in the console. If the console doesn't list the repository, the hub doesn't know it yet: first a session has to start there on a computer of the hub's owner or of an operator", 1},
		{"a deadline outside a shell stage", entry(integrate.Claude, "touch", "shell reconciliation passed its deadline"), StatusSilent, "hook failed open in the last 24 h; edits may have gone unclaimed:", 1},
		// A hook that skipped a session-file operation kept its allow or deny (ADR 017).
		{"only skipped session-file operations", strings.Repeat(entry(integrate.Claude, "session files", "sessions directory lock held past its budget"), 2), StatusOK, "skipped in 24 h: 2 session-file operation(s), which may delay an attention note, a wake's consumption or the cleanup of session files; the hooks' allow or deny was unaffected", 0},
		{"a skipped one beside a slow git status", overBudget(integrate.Claude, 1) + entry(integrate.Claude, "session files", "dependency failure (*os.LinkError)"), StatusOK, "degraded: 1 shell reconciliation(s) ran past their budget in 24 h; skipped in 24 h: 1 session-file operation(s)", 0},
		{"a skipped one beside a broken hook", entry(integrate.Claude, "session files", "sessions directory lock held past its budget") + entry(integrate.Claude, "decode", "invalid JSON at byte 1"), StatusSilent, "pre_tool decode: invalid JSON at byte 1, at 11:00 UTC; skipped in 24 h: 1 session-file operation(s)", 1},
		{"too_large claim limit grouped", strings.Repeat(entry(integrate.Claude, "touch", "hub request failed: too_large (claim_limit)"), 3), StatusSilent, "pre_tool touch: hub request failed: too_large (claim_limit) ×3, last at", 1},
		{"too_large request body limit", entry(integrate.Claude, "touch", "hub request failed: too_large (request_body_limit)"), StatusSilent, "pre_tool touch: hub request failed: too_large (request_body_limit), at", 1},
		{"too_large unknown limit", entry(integrate.Claude, "shell session", "hub request failed: too_large (unknown)"), StatusSilent, "pre_tool shell session: hub request failed: too_large (unknown), at", 1},
		{"git status output exceeds cap", strings.Repeat(entry(integrate.Claude, "shell status", "git status output exceeds cap"), 12), StatusSilent, "pre_tool shell status: git status output exceeds cap ×12, last at", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			token := filepath.Join(t.TempDir(), "hub.token")
			if err := os.WriteFile(filepath.Join(filepath.Dir(token), "hook-failures.log"), []byte(tc.log), 0o600); err != nil {
				t.Fatal(err)
			}
			res := Result{HubUp: true, TokenOK: true, Report: Report{Clients: []ClientReport{
				{Client: integrate.Claude, Status: StatusOK},
				{Client: integrate.Codex, Status: StatusOK},
			}}}
			if err := applyFailures(&res, token, now); err != nil {
				t.Fatal(err)
			}
			row := res.Report.Clients[0]
			if row.Status != tc.status || !strings.Contains(row.Detail, tc.detail) || res.ExitCode() != tc.exit {
				t.Fatalf("status %s exit %d: %s", row.Status, res.ExitCode(), row.Detail)
			}
			if other := res.Report.Clients[1]; other.Status != StatusOK || other.Detail != "" {
				t.Fatalf("another client was graded: %+v", other)
			}
		})
	}
}

func TestAntigravityConversationFailuresAreFailedOpen(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	for _, event := range []string{"SessionStart", "PreInvocation", "PostInvocation", "Stop"} {
		t.Run(event, func(t *testing.T) {
			token := filepath.Join(t.TempDir(), "hub.token")
			entry := fmt.Sprintf(`{"time":%q,"client":"antigravity","event":%q,"stage":"antigravity","error":"permission denied"}`+"\n",
				now.Add(-time.Hour).Format(time.RFC3339), event)
			if err := os.WriteFile(filepath.Join(filepath.Dir(token), "hook-failures.log"), []byte(entry), 0o600); err != nil {
				t.Fatal(err)
			}
			res := Result{HubUp: true, TokenOK: true, Report: Report{Clients: []ClientReport{
				{Client: integrate.Antigravity, Status: StatusOK},
			}}}
			if err := applyFailures(&res, token, now); err != nil {
				t.Fatal(err)
			}
			row := res.Report.Clients[0]
			wantDetail := "hook failed open in the last 24 h; edits may have gone unclaimed: " + event + " antigravity: permission denied, at 11:00 UTC"
			if row.Status != StatusSilent || row.Detail != wantDetail || res.ExitCode() != 1 {
				t.Fatalf("Antigravity failure grade = %+v, exit %d", row, res.ExitCode())
			}
		})
	}
}

func TestLivePlansKeepReadinessDespiteFailureHistory(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	deadline := fmt.Sprintf(`{"time":%q,"client":"codex","event":"post_tool","stage":"shell status","error":"shell reconciliation passed its deadline"}`+"\n", now.Format(time.RFC3339))
	broken := fmt.Sprintf(`{"time":%q,"client":"codex","event":"pre_tool","stage":"decode","error":"invalid JSON"}`+"\n", now.Format(time.RFC3339))
	layout := integrate.Layout{LookPath: func(name string) (string, error) { return "/bin/" + name, nil }}
	for _, history := range []struct {
		grade, extra, detail string
	}{
		{grade: StatusSlow, detail: "11 shell reconciliations ran past their budget"},
		{grade: StatusSilent, extra: broken, detail: "hook failed open in the last 24 h"},
	} {
		for _, readiness := range []struct {
			name, status, detail string
			ready, override      bool
		}{
			{name: "ready", status: StatusOK, detail: "hook review recorded", ready: true},
			{name: "needs_human", status: StatusNeedsHuman, detail: "Review hooks once in /hooks", override: true},
			{name: "not_configured", status: StatusNotConfigured, detail: "configuration is absent"},
			{name: "missing_binary", status: StatusNeedsHuman, detail: "client binary not found"},
		} {
			t.Run(readiness.name+"/"+history.grade, func(t *testing.T) {
				token := filepath.Join(t.TempDir(), "hub.token")
				log := strings.Repeat(deadline, slowLimit+1) + history.extra
				if err := os.WriteFile(filepath.Join(filepath.Dir(token), "hook-failures.log"), []byte(log), 0o600); err != nil {
					t.Fatal(err)
				}
				res := Result{HubUp: true, TokenOK: true, Report: Report{Clients: []ClientReport{{Client: integrate.Codex, Status: readiness.status, Detail: readiness.detail}}}}
				// Regrading keeps both findings once and leaves readiness available to --live.
				for range 2 {
					if err := applyFailures(&res, token, now); err != nil {
						t.Fatal(err)
					}
					row := res.Report.Clients[0]
					if row.Status != history.grade || res.ExitCode() != 1 {
						t.Fatalf("history grade and plain exit must remain visible: %+v, exit %d", row, res.ExitCode())
					}
					if strings.Count(row.Detail, readiness.detail) != 1 || strings.Count(row.Detail, history.detail) != 1 {
						t.Fatalf("missing or repeated finding: %q", row.Detail)
					}
					for _, only := range []string{"", integrate.Codex} {
						plans, skipped := LivePlans(layout, res.Report.Clients, only)
						if readiness.ready || (only != "" && readiness.override) {
							want := LivePlan{Client: integrate.Codex, Binary: "/bin/codex", Model: "gpt-6.1-terra"}
							if readiness.override {
								want.Requires = readiness.detail
							}
							if len(plans) != 1 || plans[0] != want || len(skipped) != 0 {
								t.Fatalf("only %q: a ready client with %s history must run: %+v, skipped %v", only, history.grade, plans, skipped)
							}
						} else if len(plans) != 0 || strings.Join(skipped, "\n") != "codex: "+readiness.detail {
							t.Fatalf("only %q: %s with %s history must be skipped with its readiness reason: %+v, skipped %v", only, readiness.status, history.grade, plans, skipped)
						}
					}
				}
			})
		}
	}
}

// A degraded note joins what doctor already said about the row rather than replacing it.
func TestADegradedNoteKeepsTheRowsDetail(t *testing.T) {
	if got := joinDetail("hooks reviewed", "degraded: 1"); got != "hooks reviewed; degraded: 1" {
		t.Fatal(got)
	}
}

// Today's hub refuses a report with a status it does not know, so slow goes as silent and
// keeps its grade in the detail. Other rows and the local report are unchanged.
func TestTheHubIsSentSlowAsSilent(t *testing.T) {
	local := Report{Clients: []ClientReport{{Client: "claude", Status: StatusSlow, Detail: "11 shell"}, {Client: "codex", Status: StatusOK}}}
	sent := published(local)
	if sent.Clients[0].Status != StatusSilent || sent.Clients[0].Detail != "slow: 11 shell" || sent.Clients[1] != local.Clients[1] {
		t.Fatalf("%+v", sent.Clients)
	}
	if local.Clients[0].Status != StatusSlow {
		t.Fatal("publishing changed the local report")
	}
}

// A hub that knows "slow" gets it as is. One from before it answers 400, and doctor then
// sends the report again with slow as silent, so the report is still stored.
func TestSlowIsSentAsIsAndAsSilentToAnOlderHub(t *testing.T) {
	report := Report{Clients: []ClientReport{{Client: "claude", Status: StatusSlow, Detail: "11 shell"}}}
	for _, old := range []bool{false, true} {
		var got []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in Report
			_ = json.NewDecoder(r.Body).Decode(&in)
			got = append(got, in.Clients[0].Status)
			if old && in.Clients[0].Status == StatusSlow {
				http.Error(w, `{"error":{"code":"bad_request"}}`, http.StatusBadRequest)
			}
		}))
		err := storeReport(context.Background(), srv.URL, "t", report, srv.Client())
		srv.Close()
		want := []string{StatusSlow}
		if old {
			want = []string{StatusSlow, StatusSilent}
		}
		if err != nil || strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("old %v: sent %v, err %v", old, got, err)
		}
	}
	if hasSlow(Report{Clients: []ClientReport{{Status: StatusOK}}}) {
		t.Fatal("a report without slow reads as slow")
	}
}

func TestReconcileReserveObservationIsReportedAndStaysOK(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	token := filepath.Join(t.TempDir(), "hub.token")
	obsLine := func(client, text string) string {
		return fmt.Sprintf(`{"time":%q,"client":%q,"event":"PostToolUse","stage":"observed","error":%q}`+"\n",
			now.Add(-time.Hour).Format(time.RFC3339), client, text)
	}
	log := obsLine(integrate.Claude, "shell reconcile skipped (claim_reserve): 120 path(s)") +
		obsLine(integrate.Claude, "shell reconcile skipped (claim_reserve): 5 path(s)") +
		obsLine(integrate.Claude, "shell reconcile skipped (unusable_path): 2 path(s)") +
		obsLine(integrate.Codex, "shell reconcile skipped (unknown): 7 path(s)")
	if err := os.WriteFile(filepath.Join(filepath.Dir(token), "hook-observed.log"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	res := Result{
		HubUp: true, TokenOK: true,
		Report: Report{Clients: []ClientReport{
			{Client: integrate.Claude, Status: StatusOK},
			{Client: integrate.Codex, Status: StatusOK},
		}},
	}
	if err := applyFailures(&res, token, now); err != nil {
		t.Fatal(err)
	}
	if res.ExitCode() != 0 {
		t.Fatalf("reserve observation should not fail doctor: exit %d\n%s", res.ExitCode(), res.Format())
	}
	claude := res.Report.Clients[0]
	for _, want := range []string{
		"observed in 24 h: shell reconcile skipped (claim_reserve) (2); shell reconcile skipped (unusable_path) (1)",
		"shell reconcile skipped 125 path(s) due to the claim_reserve reserve",
		"shell reconcile skipped 2 status path(s) whose names cannot be compared or claimed",
		".gitignore",
	} {
		if !strings.Contains(claude.Detail, want) {
			t.Fatalf("claude detail missing %q: %s", want, claude.Detail)
		}
	}
	codex := res.Report.Clients[1]
	if codex.Status != StatusOK || !strings.Contains(codex.Detail, "shell reconcile skipped 7 path(s) for an unrecognized reason") {
		t.Fatalf("codex = %+v", codex)
	}
	if formatted := res.Format(); !strings.Contains(formatted, "125 path(s) due to the claim_reserve reserve") {
		t.Fatalf("formatted report missing reserve detail:\n%s", formatted)
	}
}
