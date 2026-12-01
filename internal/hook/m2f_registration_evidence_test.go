package hook

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestM2fRegistrationRechecksExactEvidenceBeforeDispatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event string
	}{
		{"ordinary discovery", "PreToolUse"},
		{"session start discovery", "SessionStart"},
		{"outside discovery", "SessionStart"},
		{"retry after refusal", "PreToolUse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			getenv := failureEnv(t)
			m := pinnedSessions(getenv)
			m.Remember("claude", "s1", 1)
			recordPath := executionPath(m.name("claude", "s1"))
			damage := func() {
				if err := os.WriteFile(recordPath, []byte("damaged"), 0o600); err != nil {
					t.Error(err)
				}
			}
			h := &m2cHub{}
			if tc.name == "retry after refusal" {
				h.regFunc = func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
					damage()
					return hubclient.SessionResponse{}, &hubclient.Error{Code: "lost", Details: json.RawMessage(`{"highest_generation":1}`)}
				}
			}
			payload := editPayload(ClientClaude, root)
			if tc.event == "SessionStart" {
				payload = `{"session_id":"s1","cwd":` + quote(root) + `,"hook_event_name":"SessionStart"}`
			}
			out := Runner{
				ClientName: "claude", EventName: tc.event, Stdin: strings.NewReader(payload),
				Getenv: getenv, Hub: h, Memory: m, SuccessionEnabled: func(context.Context) bool { return true },
				after: never, logAfter: never,
				Find: func(string) (gitinfo.Repo, error) {
					if tc.name != "retry after refusal" {
						damage()
					}
					if tc.name == "outside discovery" {
						return gitinfo.Repo{}, gitinfo.ErrNotRepo
					}
					return gitinfo.Repo{Worktree: root}, nil
				},
			}.Run()
			assertAllow(t, ClientClaude, out)
			var want []string
			if tc.name == "retry after refusal" {
				want = []string{"register:gen=1:retry=0:end=0:opt=true"}
			}
			if !slices.Equal(h.trace, want) {
				t.Fatalf("request trace = %v, want %v", h.trace, want)
			}
			observations, err := ReadRecentObservations(getenv("IRIS_TOKEN_FILE"), 10)
			if err != nil || len(observations) != 1 || observations[0].Error != DamagedGenerationProof+" at "+recordPath {
				t.Fatalf("expected damage observation naming %s, got %+v, %v", recordPath, observations, err)
			}
			if got := m.Recall("claude", "s1"); got != 1 {
				t.Fatalf("veto changed generation proof to %d", got)
			}
		})
	}
}
