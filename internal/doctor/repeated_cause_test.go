package doctor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

// The hook repeats an observation about once an hour while its cause lasts, and may do so beside
// two token files. Doctor and its bundle count one cause once.
func TestALastingCauseIsCountedOnce(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	line := func(client, key string, ago time.Duration) string {
		return fmt.Sprintf(`{"time":%q,"client":%q,"event":"PostToolUse","stage":"observed","error":"shell reconcile skipped (unusable_path): 1 path(s)","key":%q}`+"\n",
			now.Add(-ago).Format(time.RFC3339), client, key)
	}
	token, fallback := filepath.Join(t.TempDir(), "hub.token"), filepath.Join(t.TempDir(), "hub.token")
	for path, log := range map[string]string{
		token: line(integrate.Claude, "cause-a", 30*time.Hour) + line(integrate.Claude, "cause-a", 5*time.Hour) + line(integrate.Claude, "cause-b", 4*time.Hour) +
			line(integrate.Claude, "cause-a", 3*time.Hour) + line(integrate.Codex, "cause-a", 2*time.Hour) + line(integrate.Codex, "", time.Hour) + line(integrate.Codex, "", time.Hour),
		fallback: line(integrate.Claude, "cause-a", time.Hour),
	} {
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), "hook-observed.log"), []byte(log), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		fallback      string
		claude, codex int
	}{
		"one log":  {"", 2, 3},
		"two logs": {fallback, 2, 3},
	} {
		t.Run(name, func(t *testing.T) {
			res := Result{tokenFile: token, fallbackTokenFile: tc.fallback, HubUp: true, TokenOK: true, Report: Report{Clients: []ClientReport{
				{Client: integrate.Claude, Status: StatusOK}, {Client: integrate.Codex, Status: StatusOK},
			}}}
			if err := applyFailuresFrom(t.Context(), &res, token, tc.fallback, now, endMarkerScanConfig{}); err != nil {
				t.Fatal(err)
			}
			bundle := NewBundle(res, "v1.0.0", now)
			for i, want := range []int{tc.claude, tc.codex} {
				row := res.Report.Clients[i]
				if !strings.Contains(row.Detail, fmt.Sprintf("shell reconcile skipped (unusable_path) (%d)", want)) ||
					!strings.Contains(row.Detail, fmt.Sprintf("shell reconcile skipped %d status path(s)", want)) {
					t.Errorf("%s: want %d: %s", row.Client, want, row.Detail)
				}
				if len(bundle.Observations) != 2 || bundle.Observations[i].Count != want {
					t.Errorf("bundle: %+v", bundle.Observations)
				}
			}
			raw, err := json.Marshal(bundle)
			if err != nil || strings.Contains(string(raw)+res.Format(), "cause-") {
				t.Fatalf("the key left the log: %v %s", err, raw)
			}
		})
	}
}

// Repeats of one cause take no place from older entries when two logs are merged.
func TestRepeatsOfACauseDoNotPushOutOtherEntries(t *testing.T) {
	at := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	merged, err := readMergedLog(filepath.Join(t.TempDir(), "hub.token"), filepath.Join(t.TempDir(), "hub.token"), func(string, int) ([]hook.Failure, error) {
		entries := []hook.Failure{{Time: at, Error: "older"}}
		for i := range failureRead - 1 {
			entries = append(entries, hook.Failure{Time: at.Add(time.Duration(i+1) * time.Second), Error: "lasting", Key: "cause"})
		}
		return entries, nil
	})
	if err != nil || len(merged) != 3 || merged[0].Error != "older" || merged[1].Error != "older" || merged[2].Time != at.Add((failureRead-1)*time.Second) {
		t.Fatalf("%d entries, %v", len(merged), err)
	}
}

// The clock fell back by more than a day and was put right. The entry written meanwhile is the last
// in the log, but not the latest.
func TestACauseStaysVisibleAfterAClockStep(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	recent := hook.Failure{Time: now.Add(-30 * time.Minute), Error: "lasting", Key: "cause"}
	stepped := recent
	stepped.Time = now.Add(-30 * time.Hour)
	got, err := readMergedLog("", "", func(string, int) ([]hook.Failure, error) { return []hook.Failure{recent, stepped}, nil })
	if err != nil || len(got) != 1 || got[0] != recent {
		t.Fatalf("%+v, %v", got, err)
	}
}
