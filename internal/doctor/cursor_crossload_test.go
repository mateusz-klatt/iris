package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

func TestDoctorWarnsWhenCursorCrossLoadsClaude(t *testing.T) {
	mismatch := binding.ClientMismatchObservation(integrate.Claude, integrate.Cursor)
	crossLoad := "cross-load: ran in a session of cursor"
	for _, tc := range []struct {
		name         string
		observations []string
		hookWarning  bool
		mcpWarning   bool
	}{
		{name: "MCP mismatch", observations: []string{mismatch}, mcpWarning: true},
		{name: "hook cross-load", observations: []string{crossLoad}, hookWarning: true},
		{name: "both", observations: []string{mismatch, crossLoad}, hookWarning: true, mcpWarning: true},
		{name: "another mismatch", observations: []string{binding.ClientMismatchObservation(integrate.Claude, integrate.Grok)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
			token := filepath.Join(t.TempDir(), "hub.token")
			var log strings.Builder
			for _, observation := range tc.observations {
				event := "mcp"
				if observation == crossLoad {
					event = "PreToolUse"
				}
				fmt.Fprintf(&log, `{"time":%q,"client":"claude","event":%q,"stage":"observed","error":%q}`+"\n", now.Add(-time.Hour).Format(time.RFC3339), event, observation)
			}
			if err := os.WriteFile(filepath.Join(filepath.Dir(token), "hook-observed.log"), []byte(log.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			res := Result{HubUp: true, TokenOK: true, Report: Report{Clients: []ClientReport{{Client: integrate.Claude, Status: StatusOK}}}}
			if err := applyFailures(&res, token, now); err != nil {
				t.Fatal(err)
			}
			row := res.Report.Clients[0]
			if row.Status != StatusOK {
				t.Fatalf("an observation became a failing grade: %+v", row)
			}
			for _, observation := range tc.observations {
				if !strings.Contains(row.Detail, observation+" (1)") {
					t.Errorf("doctor omitted observation %q: %q", observation, row.Detail)
				}
			}
			text := res.Format()
			for _, message := range []string{"Cursor ran Claude Code hooks", "Iris skipped their work", "cannot prevent Cursor from launching them"} {
				if strings.Contains(text, message) != tc.hookWarning {
					t.Errorf("hook warning %q present = %v, want %v:\n%s", message, !tc.hookWarning, tc.hookWarning, text)
				}
			}
			for _, message := range []string{"agent mcp disable plugin-iris-iris", "~/.cursor/projects/<project>/mcp-disabled.json", "disables that server for one project", "cannot prevent Cursor from launching plugin processes"} {
				if strings.Contains(text, message) != tc.mcpWarning {
					t.Errorf("MCP warning %q present = %v, want %v:\n%s", message, !tc.mcpWarning, tc.mcpWarning, text)
				}
			}
		})
	}
}

func TestBundleClassifiesClientMismatchWithoutItsDetails(t *testing.T) {
	text := binding.ClientMismatchObservation("claude", "cursor")
	if got := observationKind(text); got != binding.ObservedClientMismatch {
		t.Fatalf("%q became %q", text, got)
	}
}

func TestDoctorWarnsWhenGrokCrossLoadsClaude(t *testing.T) {
	for _, tc := range []struct {
		observation string
		warning     bool
	}{
		{observation: "cross-load: ran in a session of grok", warning: true},
		{observation: "cross-load: ran in a session of cursor"},
	} {
		t.Run(tc.observation, func(t *testing.T) {
			now := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
			token := filepath.Join(t.TempDir(), "hub.token")
			line := fmt.Sprintf(`{"time":%q,"client":"claude","event":"PreToolUse","stage":"observed","error":%q}`+"\n", now.Add(-time.Hour).Format(time.RFC3339), tc.observation)
			if err := os.WriteFile(filepath.Join(filepath.Dir(token), "hook-observed.log"), []byte(line), 0o600); err != nil {
				t.Fatal(err)
			}
			res := Result{HubUp: true, TokenOK: true, Report: Report{Clients: []ClientReport{{Client: integrate.Claude, Status: StatusOK}}}}
			if err := applyFailures(&res, token, now); err != nil {
				t.Fatal(err)
			}
			row := res.Report.Clients[0]
			if row.Status != StatusOK || !strings.Contains(row.Detail, tc.observation+" (1)") {
				t.Fatalf("%+v", row)
			}
			text := res.Format()
			for _, message := range []string{"Grok ran Claude Code hooks", "cannot prevent Grok from launching them"} {
				if strings.Contains(text, message) != tc.warning {
					t.Errorf("warning %q present = %v, want %v:\n%s", message, !tc.warning, tc.warning, text)
				}
			}
		})
	}
}
