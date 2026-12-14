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
	obs := fmt.Sprintf(`{"time":%q,"client":"claude","event":"PreToolUse","stage":"observed","error":%q}`+"\n",
		now.Add(-time.Minute).Format(time.RFC3339), hook.UnusableEditPath)
	if err := os.WriteFile(filepath.Join(dir, "hook-observed.log"), []byte(obs), 0o600); err != nil {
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
	if got := res.Report.Clients[0].Detail; !strings.Contains(got, "observed in 24 h: "+hook.UnusableEditPath+" (1)") {
		t.Fatalf("doctor detail = %q, want %s", got, hook.UnusableEditPath)
	}
	bundle := NewBundle(res, "v1.0.0", now)
	if len(bundle.Observations) != 1 || bundle.Observations[0].Category != hook.UnusableEditPath || bundle.Observations[0].Count != 1 {
		t.Fatalf("bundle observations = %+v, want [%s x1]", bundle.Observations, hook.UnusableEditPath)
	}
}
