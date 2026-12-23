//go:build compat

package store

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/compattest"
)

// A rollback runs an older hub on the schema of the retry clock. It finds the messages of this hub,
// sends the same words again when its own ten minutes are over, and sweeps by its own clocks. Back
// on this hub, a repeat is answered with the older hub's message, and that record ages here too.
func TestCompatAnOlderHubSendsAndSweepsOnTheRetryClockSchema(t *testing.T) {
	bin := compattest.BuildPackageDriver(t, compattest.RepoRoot(t), compattest.HistoricalRefs["v1.0.0"], "internal/store", "compat_retry_clock_driver_test.go")
	r := newRepeater(t)
	r.sendAll(t, "a day ago")
	r.clock.advance(aDayAndMore)
	first := r.sendAll(t, "once")
	if err := r.s.SaveClocks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Close(); err != nil {
		t.Fatal(err)
	}
	mail := r.mail("once")
	h := retryClockHandover{
		Database: r.file, WallMS: r.clock.wall.Add(time.Minute).UnixMilli(), AccessToken: r.tokens.AccessToken,
		RepositoryID: mail.RepositoryID, Agent: mail.To[0], Subject: mail.Subject, Body: mail.Body,
	}
	handover := filepath.Join(t.TempDir(), "handover.json")
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(handover, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestCompatRetryClockDriver$", "-test.v")
	cmd.Env = append(compattest.ScrubEnv(os.Environ()), "IRIS_COMPAT_RETRY_HANDOVER="+handover)
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestCompatRetryClockDriver") {
		t.Fatalf("the older hub: %v\n%s", err, out)
	}
	if raw, err = os.ReadFile(handover); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	if h.Swept != 3 {
		t.Errorf("the older hub's sweep removed %d of the three records that were a day old", h.Swept)
	}
	if h.AtOnce != first["connector"] || h.Later == first["connector"] {
		t.Fatalf("this hub sent %s; the older hub answered %s at once and %s ten minutes later", first["connector"], h.AtOnce, h.Later)
	}

	reopened, err := Open(r.file, r.clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	reopened.EnableConnectorSend()
	r.s, r.clock.wall = reopened, time.UnixMilli(h.WallMS)
	// The agent cannot repeat its send: its session ended in the older hub's ten minutes.
	if console, connector := r.consoleSend(t, "once"), r.connectorSend(t, "once"); console != first["console"] || connector != h.Later {
		t.Fatalf("a console's repeat of %s was answered with %s, and a connector's of %s with %s", first["console"], console, h.Later, connector)
	}
	r.clock.advance(operationHorizon)
	sweep(t, r.s)
	if n := r.records(t); n != 4 {
		t.Fatal("records left a day after the return, before its last millisecond:", n)
	}
	r.clock.advance(time.Millisecond)
	sweep(t, r.s)
	if n := r.records(t); n != 0 {
		t.Fatal("records left more than a day after the return:", n)
	}
}
