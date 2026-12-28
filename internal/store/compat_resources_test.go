//go:build compat

package store

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/compattest"
)

// The way back from the version with shared resources is the older hub on the same database. It finds
// names, a reservation and a wait there, and knows none of them (ADR 056).
func TestCompatAnOlderHubKeepsTheResources(t *testing.T) {
	bin := compattest.BuildPackageDriver(t, compattest.RepoRoot(t), compattest.HistoricalRefs["v1.8.2"], "internal/store", "compat_resources_driver_test.go")
	s, clock, file := testStore(t)
	holder, registered := project(t, s, "alpha")
	waiter, _ := project(t, s, "beta")
	call(t, s, "claim_resource", makeResource(holder, "k1", "home/browser-9222"))
	call(t, s, "release", releaseAll(holder))
	call(t, s, "claim_resource", makeResource(holder, "k2", "home/heavy"))
	refusal(t, s, "claim_resource", reserve(waiter, "k1", "home/heavy"), "conflict")
	h := resourcesHandover{Database: file, WallMS: clock.Now().UnixMilli(), RepositoryID: registered["repository_id"].(string), Record: resourceRecordID(t, s),
		Holder: resourcesSession{holder.ExecutionID, holder.Generation}, Waiter: resourcesSession{waiter.ExecutionID, waiter.Generation}}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	handover := filepath.Join(t.TempDir(), "handover.json")
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(handover, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestCompatResourcesDriver$", "-test.v")
	cmd.Env = append(compattest.ScrubEnv(os.Environ()), "IRIS_COMPAT_RESOURCES_HANDOVER="+handover)
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestCompatResourcesDriver") {
		t.Fatalf("the older hub: %v\n%s", err, out)
	}
	if raw, err = os.ReadFile(handover); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}

	clock.wall = time.UnixMilli(h.WallMS)
	if s, err = Open(file, clock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	back, _ := project(t, s, "gamma")
	if got, want := resourcesFor(t, s, back), []map[string]any{{"resource": "home/browser-9222"}, {"resource": "home/heavy"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	call(t, s, "claim_resource", reserve(back, "k1", "home/heavy"))
}
