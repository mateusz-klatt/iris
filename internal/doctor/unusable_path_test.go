package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

func TestUnusableEditPathObservationInDoctorAndBundle(t *testing.T) {
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	token := filepath.Join(dir, "hub.token")
	if err := os.WriteFile(token, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	var obs strings.Builder
	for i, reason := range []string{hook.UnusableEditPath, hook.EscapedEditPath, hook.EscapedEditPath} {
		fmt.Fprintf(&obs, `{"time":%q,"client":"claude","event":"PreToolUse","stage":"observed","error":%q}`+"\n",
			now.Add(time.Duration(i-3)*time.Minute).Format(time.RFC3339), reason)
	}
	if err := os.WriteFile(filepath.Join(dir, "hook-observed.log"), []byte(obs.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	res := Result{
		tokenFile: token,
		Report: Report{Clients: []ClientReport{
			{Client: integrate.Claude, Status: StatusOK},
		}},
	}
	if err := applyFailures(&res, token, now); err != nil {
		t.Fatal(err)
	}
	detail := res.Report.Clients[0].Detail
	if !strings.Contains(detail, hook.UnusableEditPath+" (1)") || !strings.Contains(detail, hook.EscapedEditPath+" (2)") {
		t.Fatalf("doctor detail = %q, want %s and %s", detail, hook.UnusableEditPath, hook.EscapedEditPath)
	}
	bundle := NewBundle(res, "v1.0.0", now)
	if len(bundle.Observations) != 2 || bundle.Observations[0].Category != hook.EscapedEditPath || bundle.Observations[0].Count != 2 || bundle.Observations[1].Category != hook.UnusableEditPath || bundle.Observations[1].Count != 1 {
		t.Fatalf("bundle observations = %+v, want two %q and one %q", bundle.Observations, hook.EscapedEditPath, hook.UnusableEditPath)
	}
}
