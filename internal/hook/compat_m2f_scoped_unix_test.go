//go:build compat && !windows

package hook

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

func TestCompatM2fM1ScopedReplyRejected(t *testing.T) {
	for _, name := range []string{"m1", "stage1b"} {
		t.Run(name, func(t *testing.T) {
			var bin string
			if name == "m1" {
				bin = compatBuildBinary(t, compatRepoRoot(t), compatHistoricalRefs[name])
			} else {
				bin = compatBuildCurrentBinary(t)
			}
			hub := startLiveCompatHub(t, bin)
			trace := newCompatTrace(t, hub)
			f := newScopeFixture(t)
			f.env["IRIS_HUB_URL"] = trace.url
			f.env["IRIS_TOKEN_FILE"] = compatHookEnv(t, hub)("IRIS_TOKEN_FILE")
			f.r.Hub = compatClient(f.r.Getenv, nil)
			f.r.Host = func() string { return "compat-host" }
			// The fixture calls reconcile without Run, so it takes the profile Run would take.
			f.r = f.r.withHubProfile()
			f.reduced(time.Minute)
			f.m.SetCapable(trace.url, true)

			out, state := f.run(func(_ context.Context, _ string, scope gitinfo.Scope, _ *gitinfo.Attempt) (map[string]string, error) {
				if scope != gitinfo.ReducedScope {
					t.Errorf("status read %v, want reduced scope", scope)
				}
				return map[string]string{}, nil
			}, time.Second)
			assertAllow(t, ClientClaude, out)
			got := trace.snapshot()
			if len(got) != 1 || got[0].method != http.MethodPost || got[0].uri != "/v1/shell/scoped" || got[0].status != http.StatusOK {
				t.Fatalf("combined scoped hook should make exactly one successful request: %+v", got)
			}
			stage, failure := state.snapshot()
			generation := f.m.Recall("claude", f.ev.SessionID)
			if _, present := m2cReadExact(t, f.m, "claude", f.ev.SessionID); present {
				t.Fatal("OFF scoped hook published an exact record")
			}
			if name == "m1" {
				if stage != "shell session" || !errors.Is(failure, errUnusableClassification) || generation != 0 {
					t.Fatalf("M1 scoped reply should fail admission: stage=%s error=%v generation=%d", stage, failure, generation)
				}
			} else if failure != nil || generation != 1 {
				t.Fatalf("stage 1b scoped reply should publish generation 1: error=%v generation=%d", failure, generation)
			}
		})
	}
}
