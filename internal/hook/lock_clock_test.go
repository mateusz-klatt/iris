package hook

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

type endingHub struct{ ended int }

func (h *endingHub) RegisterSession(_ context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	return hubclient.SessionResponse{ExecutionID: "ex_clock", Generation: req.Generation}, nil
}

func (h *endingHub) Touch(context.Context, hubclient.TouchRequest) (hubclient.TouchResponse, error) {
	return hubclient.TouchResponse{}, nil
}

func (h *endingHub) EndExecution(_ context.Context, _ string, generation int) error {
	h.ended = generation
	return nil
}

// With no other holder, the lock clock alone decides whether SessionEnd can replace the end marker.
// A clock that spends the whole hold between two steps gives what a slow machine gives.
func TestLockClockDecidesAnUncontendedSessionEnd(t *testing.T) {
	start := time.Now()
	for _, tc := range []struct {
		name                  string
		step                  time.Duration
		wantMarker, wantEnded int
		wantTimeout           bool
	}{
		{"a clock that stands still", 0, 2, 2, false},
		{"a clock that outruns the hold", hookLockBudget + time.Millisecond, 1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getenv := failureEnv(t)
			token := getenv("IRIS_TOKEN_FILE")
			root := filepath.Dir(token)
			sessions := NewSessions(token)
			if err := sessions.Protect(); err != nil {
				t.Fatal(err)
			}
			proof := sessions.memory.name("claude", "s1")
			for path, body := range map[string]string{proof: "2\n", endedMarkerPath(proof): "1\n"} {
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var reads atomic.Int64
			hub := &endingHub{}
			runner := Runner{
				ClientName: "claude", EventName: "SessionEnd", Getenv: getenv, Hub: hub,
				Stdin:    strings.NewReader(`{"session_id":"s1","cwd":"/workspace/project"}`),
				Find:     func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
				Host:     func() string { return "host" },
				Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			}.WithTestTimeStopped()
			if tc.step > 0 {
				runner = runner.WithTestLockClock(func() time.Time {
					return start.Add(time.Duration(reads.Add(1)) * tc.step)
				})
			}
			out := runner.Run()
			assertAllow(t, ClientClaude, out)
			if got, err := ReadGeneration(endedMarkerPath(proof)); got != tc.wantMarker || err != nil {
				t.Errorf("end marker = G%d, %v; want G%d", got, err, tc.wantMarker)
			}
			if hub.ended != tc.wantEnded {
				t.Errorf("ended G%d, want G%d", hub.ended, tc.wantEnded)
			}
			observed, err := ReadRecentObservations(token, 10)
			if err != nil {
				t.Fatal(err)
			}
			if timedOut := len(observed) == 1 && observed[0].Error == SessionsLockTimeout; timedOut != tc.wantTimeout {
				t.Errorf("observations = %+v, want a lock timeout: %v", observed, tc.wantTimeout)
			}
		})
	}
}
