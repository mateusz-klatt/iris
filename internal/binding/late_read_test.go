package binding

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// lateRead can't read the session's files in time right after the process has registered itself.
type lateRead struct {
	*hook.Sessions
	due bool
}

func (e *lateRead) InspectEvidence(client, session string, deadline time.Time, opted, clean bool) (sessionproof.Snapshot, error) {
	if e.due {
		e.due = false
		return sessionproof.Snapshot{}, os.ErrDeadlineExceeded
	}
	return e.Sessions.InspectEvidence(client, session, deadline, opted, clean)
}

// The hub already has the Execution that the process registered when the read after it is late. The
// process has to know it again as its own, or it never gives it up for the hook's.
func TestAnExecutionRegisteredBeforeALateReadIsStillGivenUpForTheHooks(t *testing.T) {
	for _, patience := range []time.Duration{0, 2 * time.Second} { // the agent repeats the call, or the call itself does
		hub := newLiveHub(t)
		sessions, _, _ := bindingEvidenceFiles(t)
		evidence, client := &lateRead{Sessions: sessions}, hub.client()
		plain := client.HTTP.Transport
		client.HTTP.Transport = adoptionTransport(func(req *http.Request) (*http.Response, error) {
			evidence.due = strings.HasPrefix(req.URL.Path, "/v1/sessions")
			return plain.RoundTrip(req)
		})
		r := tickResolver(client, "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": adoptionSession}, proc.Ancestor{PID: 42, StartMS: 77})
		r.CWD, r.Patience, r.Evidence = t.TempDir(), patience, evidence
		r.SuccessionEnabled = func(context.Context) bool { return true }
		r.ParentAlive = func() bool { return true }
		if patience == 0 {
			_, _, err := r.ResolveCall(t.Context(), "", "", "")
			assertEvidenceTimeoutErr(t, err)
		}
		if b, _, err := r.ResolveCall(t.Context(), "", "", ""); err != nil || b.SessionID != "mcp-42-77" {
			t.Fatalf("no fallback: %+v, %v", b, err)
		}
		hooks := adoptionHook(t, hub, r)
		r.adopt(t.Context())
		if r.bound.ExecutionID != hooks {
			t.Errorf("patience %v: the process keeps %s after the hook registered", patience, r.bound.SessionID)
		}
	}
}
