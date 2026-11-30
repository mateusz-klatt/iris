package binding

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

func TestM2fExactReplayAfterTwoLostReplies(t *testing.T) {
	for _, client := range []string{"claude", "codex"} {
		t.Run(client, func(t *testing.T) {
			f := newLostPredecessor(t, client)
			db, err := sql.Open("sqlite", f.hub.file)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })

			var logs bytes.Buffer
			h := f.hub.serving.Load()
			h.Log = log.New(&logs, "", 0)
			dropped := errors.New("discarded committed succeed response")
			var requests []hubclient.SucceedRequest
			var responses []hubclient.SessionResponse
			var discoveries []string
			f.resolver.Hub.HTTP = &http.Client{Transport: adoptionTransport(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				switch {
				case req.URL.Path == "/v1/sessions/succeed/exact":
					if w.Code != http.StatusOK {
						t.Fatalf("succeed: %d %s", w.Code, w.Body)
					}
					body, err := req.GetBody()
					if err != nil {
						t.Fatal(err)
					}
					var request hubclient.SucceedRequest
					err = json.NewDecoder(body).Decode(&request)
					_ = body.Close()
					if err != nil {
						t.Fatal(err)
					}
					var response hubclient.SessionResponse
					if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
						t.Fatal(err)
					}
					requests = append(requests, request)
					responses = append(responses, response)
					if len(responses) <= 2 {
						return nil, dropped
					}
				case req.URL.Path == "/v1/bind" && w.Code == http.StatusOK:
					var response hubclient.SessionResponse
					if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
						t.Fatal(err)
					}
					discoveries = append(discoveries, response.ExecutionID)
				case req.URL.Path == "/v1/sessions/succeed":
					t.Fatalf("sent intermediate succeed route: %s", w.Body)
				case strings.HasSuffix(req.URL.Path, "/heartbeat") && len(responses) > 0:
					t.Fatalf("attempt tried to renew an unadmitted child or extend the replay lease: %s", req.URL.Path)
				}
				return w.Result(), nil
			})}
			f.resolver.Publisher = nil // Use the production publisher on Evidence.
			f.resolver.Evidence.(*hook.Sessions).SetPublicationGuards(f.resolver.SuccessionEnabled, f.resolver.ParentAlive)
			resolve := func(r *Resolver) (Bound, error) {
				if client == "codex" {
					b, primary, err := r.ResolveCall(t.Context(), "", f.session, f.session)
					if !primary {
						t.Fatal("Codex call lost its root identity")
					}
					return b, err
				}
				return r.Resolve(t.Context(), "")
			}
			eventCursor := func() int {
				t.Helper()
				var seq int
				if err := db.QueryRow("SELECT MAX(seq) FROM Event").Scan(&seq); err != nil {
					t.Fatal(err)
				}
				return seq
			}
			before := eventCursor()
			for i := 1; i <= 2; i++ {
				b, err := resolve(f.resolver)
				if b != (Bound{}) || !errors.Is(err, dropped) || len(responses) != i || f.resolver.bound != (Bound{}) {
					t.Fatalf("attempt %d adopted a lost reply: binding %+v, err %v, replies %+v", i, b, err, responses)
				}
				raw, err := os.ReadFile(f.proof + ".execution")
				if err != nil {
					t.Fatal(err)
				}
				record, err := sessionproof.DecodeRecord(raw)
				if err != nil || record.ExecutionID != f.prior || record.Generation != 1 || record.Origin != sessionproof.OriginHook {
					t.Fatalf("attempt %d replaced the predecessor: %+v, %v", i, record, err)
				}
				f.hub.clock.Advance(time.Second)
			}

			r := f.resolver
			var b Bound
			if client == "codex" {
				r = &Resolver{
					Hub: r.Hub, Client: r.Client, Host: r.Host, CWD: r.CWD, Getenv: r.Getenv,
					Evidence: r.Evidence, SuccessionEnabled: r.SuccessionEnabled, ParentAlive: r.ParentAlive,
				}
				b, err = resolve(r)
			} else {
				r.mu.Lock()
				r.lookupHeld(t.Context()) // The surviving shim's next tick looks up its session before renewing.
				b = r.bound
				r.mu.Unlock()
			}
			if err != nil || b.Generation != 2 || !b.Class.IsHooklessSuccession() || b.Class.PriorExecutionID != f.prior || b.ExecutionID != responses[0].ExecutionID || r.bound != b {
				t.Fatalf("third attempt did not admit the committed child: %+v, %v, replies %+v", b, err, responses)
			}
			if len(requests) != 3 || len(discoveries) != 2 {
				t.Fatalf("requests %+v, discovered Bind results %v", requests, discoveries)
			}
			for i, request := range requests {
				response := responses[i]
				if request.PriorGeneration != 1 || request.PriorExecutionID != f.prior || response.Generation != 2 || response.ExecutionID != b.ExecutionID || response.LeaseMS != 60000-int64(i)*1000 {
					t.Fatalf("attempt %d changed lineage or lease: request %+v, response %+v", i+1, request, response)
				}
			}
			for _, id := range discoveries {
				if id != b.ExecutionID {
					t.Fatalf("bind discovered %q, want admitted child %q", id, b.ExecutionID)
				}
			}
			if got := eventCursor(); got != before+1 || strings.Count(logs.String(), "session generation advanced: operation=succeed") != 1 {
				t.Fatalf("expected one creation event and generation change: cursor %d -> %d, log %s", before, got, &logs)
			}
			var children int
			if err := db.QueryRow("SELECT count(*) FROM Execution WHERE prior_execution_id=?", f.prior).Scan(&children); err != nil || children != 1 {
				t.Fatalf("committed children = %d, %v", children, err)
			}
			snap, err := r.Evidence.InspectEvidence(client, f.session, time.Time{}, true, false)
			want := shimSnap(2, b.ExecutionID, f.prior)
			if err != nil || snap.Generation != want.Generation || snap.Record != want.Record {
				t.Fatalf("published proof = %+v, %v, want %+v", snap, err, want)
			}
		})
	}
}
