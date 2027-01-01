package binding

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestCodexSecondSuccessionWithNoHookSinceTheFirst(t *testing.T) {
	for _, path := range []string{"same shim", "restarted shim", "lost reply", "publication lock timeout", "post-publication admit timeout", "transient before commit", "transient server status", "structured server failure", "rate limited", "structured rate limit", "idle tick retry", "definite refusal"} {
		t.Run(path, func(t *testing.T) {
			h := newRestartableBindingHub(t)
			ancestor := proc.Ancestor{PID: 24, StartMS: 200, Name: "codex"}
			reg := store.Request{Host: "host", Client: "codex", SessionID: m2eSession, Source: "hook",
				Cwd: t.TempDir(), ClientPID: int64(ancestor.PID), ClientPIDStartMS: ancestor.StartMS}
			if path == "publication lock timeout" || path == "post-publication admit timeout" {
				reg.Worktree, reg.RootCommit = reg.Cwd, "root"
			}
			first, err := h.store.Call(t.Context(), "sessions", reg)
			if err != nil {
				t.Fatal(err)
			}
			sessions, _, token := bindingEvidenceFilesFor(t, "codex")
			sessions.SetPublicationGuards(enableResolverSuccession, func() bool { return true })
			snap, err := sessions.InspectEvidence("codex", reg.SessionID, time.Time{}, true, false)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := sessionproof.EncodeRecord(sessionproof.Record{Version: sessionproof.FormatVersion,
				Origin: sessionproof.OriginHook, Generation: 1, ExecutionID: first["execution_id"].(string)})
			if err != nil {
				t.Fatal(err)
			}
			writeBindingEvidence(t, snap.BasePath+".execution", string(raw))

			newShim := func() *Resolver {
				client := *h.srv.Client()
				r := New(&hubclient.Client{Config: config{h.srv.URL}, HTTP: &client}, "codex")
				r.Host, r.CWD, r.Evidence = reg.Host, reg.Cwd, sessions
				r.Getenv = func(string) string { return "" }
				r.SuccessionEnabled = enableResolverSuccession
				r.ParentAlive = func() bool { return true }
				r.Ancestor = func() (proc.Ancestor, error) { return ancestor, nil }
				return r
			}
			resolve := func(r *Resolver, generation int) Bound {
				t.Helper()
				b, primary, err := r.ResolveCall(t.Context(), "", reg.SessionID, reg.SessionID)
				if err != nil || !primary || b.Generation != generation || b.HookSeen != (generation == 1) {
					t.Fatalf("generation %d: admitted %+v, primary=%t, error=%v", generation, b, primary, err)
				}
				return b
			}
			r := newShim()
			resolve(r, 1)
			h.clock.Advance(16 * time.Minute)
			if err := r.Heartbeat(t.Context(), "shim"); err != nil {
				t.Fatal("first succession:", err)
			}
			second := resolve(r, 2)
			if path == "publication lock timeout" || path == "post-publication admit timeout" {
				if _, err := h.store.Call(t.Context(), "claim", store.Request{
					ExecutionID: second.ExecutionID, Generation: 2, Key: "claim-before-loss", Kind: "exact", Path: "claimed.go",
				}); err != nil {
					t.Fatal(err)
				}
			}
			h.clock.Advance(61 * time.Second)

			calls := 0
			switch path {
			case "same shim":
				if err := r.Heartbeat(t.Context(), "shim"); err != nil {
					t.Fatal("second succession:", err)
				}
			case "restarted shim":
				r = newShim()
			case "lost reply":
				base := r.Hub.HTTP.Transport
				dropped := false
				r.Hub.HTTP.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
					resp, err := base.RoundTrip(req)
					if err == nil && req.URL.Path == "/v1/sessions/succeed/exact" {
						if resp.StatusCode != http.StatusOK {
							t.Errorf("second succession did not commit: %d", resp.StatusCode)
						}
						_ = resp.Body.Close()
						dropped = true
						return nil, io.ErrUnexpectedEOF
					}
					return resp, err
				})
				if err := r.Heartbeat(t.Context(), "shim"); err == nil || !dropped {
					t.Fatalf("expected a dropped second succession reply, got %v", err)
				}
				snap, err := sessions.InspectEvidence("codex", reg.SessionID, time.Time{}, true, false)
				if err != nil || snap.Record.ExecutionID != second.ExecutionID {
					t.Fatalf("dropped reply published a new record: %+v %v", snap, err)
				}
				// A new shim can replay from G2 even though bind already finds G3.
				r = newShim()
			case "publication lock timeout":
				// Use a real deadline for the contended publisher. The evidence reader
				// keeps its pinned clock for uncontended reads before dispatch.
				publisher := hook.NewSessions(token)
				publisher.SetPublicationGuards(r.SuccessionEnabled, r.ParentAlive)
				r.Publisher = publisher
				base := r.Hub.HTTP.Transport
				var unlock func()
				var replies []hubclient.SessionResponse
				r.Hub.HTTP.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
					resp, err := base.RoundTrip(req)
					if err != nil || req.URL.Path != "/v1/sessions/succeed/exact" {
						return resp, err
					}
					body, err := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					var reply hubclient.SessionResponse
					if err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(body, &reply) != nil {
						t.Fatalf("expected successful succession response, status=%d, read error=%v", resp.StatusCode, err)
					}
					replies = append(replies, reply)
					if len(replies) == 1 {
						unlock, err = publisher.Lock(time.Second)
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() {
							if unlock != nil {
								unlock()
							}
						})
					}
					resp.Body = io.NopCloser(bytes.NewReader(body))
					return resp, nil
				})
				assertEvidenceTimeoutErr(t, r.Heartbeat(t.Context(), "shim"))
				unlock()
				unlock = nil
				r.Publisher = nil
				snap, err := sessions.InspectEvidence("codex", reg.SessionID, time.Time{}, true, false)
				if err != nil || snap.Record.ExecutionID != second.ExecutionID || snap.Generation != 2 || len(replies) != 1 {
					t.Fatalf("timed-out publication = %+v, %v, succeed calls = %d", snap, err, len(replies))
				}
				db, err := sql.Open("sqlite", h.file)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				counts := func() (children, claims, events int) {
					t.Helper()
					if err := db.QueryRow(`SELECT (SELECT count(*) FROM Execution WHERE prior_execution_id = ?),
						(SELECT count(*) FROM Claim), (SELECT count(*) FROM Event)`, second.ExecutionID).Scan(&children, &claims, &events); err != nil {
						t.Fatal(err)
					}
					return children, claims, events
				}
				children, claims, events := counts()
				if children != 1 || claims != 1 {
					t.Fatalf("after commit: %d children, %d claims", children, claims)
				}
				h.clock.Advance(time.Second)
				r.mu.Lock()
				rebound := r.lookupHeld(t.Context())
				r.mu.Unlock()
				if !rebound || len(replies) != 2 || r.bound.ExecutionID != replies[0].ExecutionID ||
					replies[1].ExecutionID != replies[0].ExecutionID || replies[1].LeaseMS != replies[0].LeaseMS-1000 {
					t.Fatalf("idle tick did not replay the committed child without renewing it: rebound=%t, bound=%+v, replies=%+v", rebound, r.bound, replies)
				}
				if gotChildren, gotClaims, gotEvents := counts(); gotChildren != children || gotClaims != claims || gotEvents != events {
					t.Fatalf("replay changed hub state: children %d -> %d, claims %d -> %d, events %d -> %d", children, gotChildren, claims, gotClaims, events, gotEvents)
				}
			case "post-publication admit timeout":
				// Use a real lock clock so the post-publication admitHeld read times out
				// after AdvanceShimEvidence has already installed G3 on disk. Publication
				// keeps the pinned clock: its files may take longer than 50 ms.
				liveSessions := hook.NewSessions(token)
				liveSessions.SetPublicationGuards(r.SuccessionEnabled, r.ParentAlive)
				var unlock func()
				r.Publisher = &afterPublishPublisher{
					inner: sessions,
					after: func() {
						r.Evidence = liveSessions
						var lockErr error
						unlock, lockErr = liveSessions.Lock(time.Second)
						if lockErr != nil {
							t.Fatal(lockErr)
						}
						t.Cleanup(func() {
							if unlock != nil {
								unlock()
							}
						})
					},
				}
				base := r.Hub.HTTP.Transport
				var replies []hubclient.SessionResponse
				r.Hub.HTTP.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
					resp, err := base.RoundTrip(req)
					if err != nil || req.URL.Path != "/v1/sessions/succeed/exact" {
						return resp, err
					}
					body, err := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					var reply hubclient.SessionResponse
					if err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(body, &reply) != nil {
						t.Fatalf("expected successful succession response, status=%d, read error=%v", resp.StatusCode, err)
					}
					replies = append(replies, reply)
					resp.Body = io.NopCloser(bytes.NewReader(body))
					return resp, nil
				})
				assertEvidenceTimeoutErr(t, r.Heartbeat(t.Context(), "shim"))
				unlock()
				unlock = nil
				r.Evidence = sessions
				r.Publisher = nil
				snap, err := sessions.InspectEvidence("codex", reg.SessionID, time.Time{}, true, false)
				if err != nil || len(replies) != 1 || snap.Record.ExecutionID != replies[0].ExecutionID || snap.Generation != 3 || r.bound.ExecutionID != "" {
					t.Fatalf("post-publication timeout state = %+v, %v, bound=%+v, succeed calls=%d", snap, err, r.bound, len(replies))
				}
				db, err := sql.Open("sqlite", h.file)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				counts := func() (children, claims, events int) {
					t.Helper()
					if err := db.QueryRow(`SELECT (SELECT count(*) FROM Execution WHERE prior_execution_id = ?),
						(SELECT count(*) FROM Claim), (SELECT count(*) FROM Event)`, second.ExecutionID).Scan(&children, &claims, &events); err != nil {
						t.Fatal(err)
					}
					return children, claims, events
				}
				children, claims, events := counts()
				if children != 1 || claims != 1 {
					t.Fatalf("after publish: %d children, %d claims", children, claims)
				}
				h.clock.Advance(time.Second)
				r.mu.Lock()
				rebound := r.lookupHeld(t.Context())
				r.mu.Unlock()
				if !rebound || len(replies) != 2 || r.bound.ExecutionID != replies[0].ExecutionID ||
					replies[1].ExecutionID != replies[0].ExecutionID || replies[1].LeaseMS != replies[0].LeaseMS-1000 {
					t.Fatalf("idle tick did not recover after post-publication admit timeout: rebound=%t, bound=%+v, replies=%+v", rebound, r.bound, replies)
				}
				if gotChildren, gotClaims, gotEvents := counts(); gotChildren != children || gotClaims != claims || gotEvents != events {
					t.Fatalf("replay changed hub state: children %d -> %d, claims %d -> %d, events %d -> %d", children, gotChildren, claims, gotClaims, events, gotEvents)
				}
			case "transient before commit", "transient server status", "structured server failure", "rate limited", "structured rate limit", "idle tick retry", "definite refusal":
				base := r.Hub.HTTP.Transport
				r.Hub.HTTP.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1/sessions/succeed/exact" {
						calls++
						if calls == 1 {
							if path == "definite refusal" {
								return &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"lost","message":"proof refused"}}`))}, nil
							}
							if path == "transient server status" {
								return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("unavailable"))}, nil
							}
							if path == "structured server failure" {
								return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"unavailable","message":"hub restarting"}}`))}, nil
							}
							if path == "rate limited" {
								return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader("rate limited"))}, nil
							}
							if path == "structured rate limit" {
								return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"rate_limited","message":"try again"}}`))}, nil
							}
							return nil, io.ErrUnexpectedEOF
						}
					}
					return base.RoundTrip(req)
				})
				if err := r.Heartbeat(t.Context(), "shim"); err == nil || calls != 1 {
					t.Fatalf("first succession attempt: %v, calls=%d", err, calls)
				}
				if path == "idle tick retry" {
					r.mu.Lock()
					rebound := r.lookupHeld(t.Context())
					r.mu.Unlock()
					if !rebound || calls != 2 {
						t.Fatalf("idle tick did not retry: rebound=%t, calls=%d", rebound, calls)
					}
				}
				if path == "definite refusal" {
					for range 2 {
						if _, _, err := r.ResolveCall(t.Context(), "", reg.SessionID, reg.SessionID); err == nil {
							t.Fatal("definite refusal acquired a binding")
						}
					}
					// Bind can discover a child made by a different shim. Without
					// a fresh local record this caller still cannot retry its refusal.
					child, err := h.store.Call(t.Context(), "succeed", store.Request{
						Host: reg.Host, Client: reg.Client, SessionID: reg.SessionID, Source: "shim",
						PriorGeneration: 2, PriorExecutionID: second.ExecutionID, PriorShimPredecessorID: first["execution_id"].(string),
						ClientPID: reg.ClientPID, ClientPIDStartMS: reg.ClientPIDStartMS,
					})
					if err != nil || child["generation"] != int64(3) {
						t.Fatalf("other shim did not succeed: %v %v", child, err)
					}
					if _, _, err := r.ResolveCall(t.Context(), "", reg.SessionID, reg.SessionID); err == nil || calls != 1 {
						t.Fatalf("definite refusal was retried after discovery: calls=%d, error=%v", calls, err)
					}
					return
				}
			}
			third := resolve(r, 3)
			if (path == "rate limited" || path == "structured rate limit") && calls != 2 {
				t.Fatalf("expected one succeed request per attempt after 429, got %d calls", calls)
			}
			if third.Class.PriorExecutionID != second.ExecutionID || third.Class.PriorGeneration != 2 {
				t.Fatalf("published successor lost its immediate lineage: %+v", third)
			}
			target, ok := r.Primary()
			if !ok {
				t.Fatal("proved successor did not make a local wake target")
			}
			if proved, err := target.ConfirmSuccessorWake(t.Context(), r.Hub); !proved || err != nil {
				t.Fatalf("third generation wake proof = %v, %v", proved, err)
			}

			noQueue := func() error {
				t.Error("queue started without current local and hub proof")
				return nil
			}
			r.ParentAlive = func() bool { return false }
			if got, ok := r.Primary(); ok {
				t.Fatalf("dead parent left a wake target: %+v", got)
			}
			r.ParentAlive = func() bool { return true }

			// A damaged exact record cannot keep the verified target armed.
			path := snap.BasePath + ".execution"
			exact, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			writeBindingEvidence(t, path, "broken")
			if got, ok := r.Primary(); ok {
				t.Fatalf("damaged evidence left a wake target: %+v", got)
			}
			writeBindingEvidence(t, path, string(exact))

			base := r.Hub.HTTP.Transport
			r.Hub.HTTP.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
				resp, err := base.RoundTrip(req)
				if err != nil {
					return resp, err
				}
				defer func() { _ = resp.Body.Close() }()
				var reply map[string]json.RawMessage
				if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
					return nil, err
				}
				delete(reply, "match") // Ordinary bind replies from older hubs omit the proof.
				raw, err := json.Marshal(reply)
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: resp.StatusCode, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})
			if started, err := r.StartIfPrimary(target, noQueue); started || err != nil {
				t.Fatalf("wake after ordinary bind reply = %v, %v", started, err)
			}
			r.Hub.HTTP.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"forbidden","message":"lost access"}}`))}, nil
			})
			if started, err := r.StartIfPrimary(target, noQueue); started || err != nil {
				t.Fatalf("wake after hub refusal = %v, %v", started, err)
			}

			// A local end observed after the final hub proof still vetoes start.
			r.Hub.HTTP.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
				resp, err := base.RoundTrip(req)
				if err == nil && req.URL.Path == "/v1/bind" && resp.StatusCode == http.StatusOK {
					writeBindingEvidence(t, snap.BasePath+".ended", "1\n")
				}
				return resp, err
			})
			if started, err := r.StartIfPrimary(target, noQueue); started || err != nil {
				t.Fatalf("final wake check = %v, %v", started, err)
			}
		})
	}
}

func TestSecondSuccessionRequiresAHookAncestorInTheReply(t *testing.T) {
	prior := shimSnap(2, m2eChild, m2ePrior)
	for _, tc := range []struct {
		name, ancestor string
		processChanged bool
		want           error
	}{
		{"missing ancestor", "", false, errInvalidCandidate},
		{"wrong ancestor", `,"hook_ancestor_generation":2`, false, errInvalidCandidate},
		{"process changed during reply", `,"hook_ancestor_generation":1`, true, errGenerationFloor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(&hubclient.Client{Config: config{"http://127.0.0.1"}}, "codex")
			r.Host = "host"
			r.Getenv = func(string) string { return "" }
			r.ParentAlive = func() bool { return true }
			r.SuccessionEnabled = enableResolverSuccession
			parent := proc.Ancestor{PID: 24, StartMS: 200, Name: "codex"}
			r.Ancestor = func() (proc.Ancestor, error) { return parent, nil }
			r.decided.Store(decide(m2eSession, m2eSession))
			r.Evidence = &seqEvidence{snaps: []sessionproof.Snapshot{prior}}
			pub := &countingPublisher{admitted: true}
			r.Publisher = pub
			r.Hub.HTTP = &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
				var in hubclient.SucceedRequest
				if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.PriorShimPredecessorID != m2ePrior {
					t.Fatalf("missing local shim lineage: %+v %v", in, err)
				}
				reply := `{"execution_id":"` + m2eOther + `","generation":3,"session_id":"` + m2eSession +
					`","capabilities":["succession_proof"],"hook_seen":false,"prior_execution_id":"` + m2eChild + `","creation_source":"shim","creation_proof":"shim_succession"` + tc.ancestor + `}`
				if tc.processChanged {
					parent.Name = "claude"
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply))}, nil
			})}
			if b, attempted, err := r.replaySuccession(context.Background(), m2eSession, prior, &lostProof{2, m2eChild}, nil); b != (Bound{}) || !attempted || !errors.Is(err, tc.want) || pub.calls != 0 {
				t.Fatalf("unproved reply advanced the local record: %+v %t %v, writes %d", b, attempted, err, pub.calls)
			}
		})
	}
}

type afterPublishPublisher struct {
	inner ShimPublisher
	once  bool
	after func()
}

func (p *afterPublishPublisher) AdvanceShimEvidence(ctx context.Context, client, session string, prior sessionproof.Record, child sessionproof.Pair, genFloor, endedFloor, ancestorGeneration int, hookWinner bool) (bool, bool, bool, int, int, error) {
	admitted, veto, observed, genOut, endedOut, err := p.inner.AdvanceShimEvidence(ctx, client, session, prior, child, genFloor, endedFloor, ancestorGeneration, hookWinner)
	if !p.once && err == nil && admitted && !veto {
		p.once = true
		p.after()
	}
	return admitted, veto, observed, genOut, endedOut, err
}

func TestCodexFirstSuccessionIdleRetry(t *testing.T) {
	for _, path := range []string{
		"transient before commit",
		"transient server status",
		"structured server failure",
		"rate limited",
		"structured rate limit",
		"publication lock timeout",
		"post-publication admit timeout",
		"definite refusal",
		"transient then definite refusal",
		"ended before idle retry",
		"opt-out before idle retry",
	} {
		t.Run(path, func(t *testing.T) {
			h := newRestartableBindingHub(t)
			ancestor := proc.Ancestor{PID: 24, StartMS: 200, Name: "codex"}
			reg := store.Request{
				Host: "host", Client: "codex", SessionID: m2eSession, Source: "hook",
				Cwd: t.TempDir(), ClientPID: int64(ancestor.PID), ClientPIDStartMS: ancestor.StartMS,
			}
			if path == "publication lock timeout" || path == "post-publication admit timeout" {
				reg.Worktree, reg.RootCommit = reg.Cwd, "root"
			}
			first, err := h.store.Call(t.Context(), "sessions", reg)
			if err != nil {
				t.Fatal(err)
			}
			firstID := first["execution_id"].(string)
			sessions, _, token := bindingEvidenceFilesFor(t, "codex")
			sessions.SetPublicationGuards(enableResolverSuccession, func() bool { return true })
			snap, err := sessions.InspectEvidence("codex", reg.SessionID, time.Time{}, true, false)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := sessionproof.EncodeRecord(sessionproof.Record{
				Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
				Generation: 1, ExecutionID: firstID,
			})
			if err != nil {
				t.Fatal(err)
			}
			writeBindingEvidence(t, snap.BasePath, "1\n")
			writeBindingEvidence(t, snap.BasePath+".execution", string(raw))

			client := *h.srv.Client()
			r := New(&hubclient.Client{Config: config{h.srv.URL}, HTTP: &client}, "codex")
			r.Host, r.CWD, r.Evidence = reg.Host, reg.Cwd, sessions
			r.Getenv = func(string) string { return "" }
			r.SuccessionEnabled = enableResolverSuccession
			r.ParentAlive = func() bool { return true }
			r.Ancestor = func() (proc.Ancestor, error) { return ancestor, nil }

			b, primary, err := r.ResolveCall(t.Context(), "", reg.SessionID, reg.SessionID)
			if err != nil || !primary || b.Generation != 1 || !b.HookSeen {
				t.Fatalf("generation 1: admitted %+v, primary=%t, error=%v", b, primary, err)
			}
			if path == "publication lock timeout" || path == "post-publication admit timeout" {
				if _, err := h.store.Call(t.Context(), "claim", store.Request{
					ExecutionID: firstID, Generation: 1, Key: "claim-before-loss", Kind: "exact", Path: "claimed.go",
				}); err != nil {
					t.Fatal(err)
				}
			}
			h.clock.Advance(16 * time.Minute)

			base := r.Hub.HTTP.Transport
			calls := 0
			switch path {
			case "publication lock timeout", "post-publication admit timeout":
				liveSessions := hook.NewSessions(token)
				liveSessions.SetPublicationGuards(r.SuccessionEnabled, r.ParentAlive)
				var unlock func()
				lockSessions := func() {
					var lockErr error
					unlock, lockErr = liveSessions.Lock(time.Second)
					if lockErr != nil {
						t.Fatal(lockErr)
					}
					t.Cleanup(func() {
						if unlock != nil {
							unlock()
						}
					})
				}
				if path == "publication lock timeout" {
					r.Publisher = liveSessions
				} else {
					r.Publisher = &afterPublishPublisher{inner: sessions, after: func() {
						r.Evidence = liveSessions
						lockSessions()
					}}
				}
				var replies []hubclient.SessionResponse
				r.Hub.HTTP.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
					resp, err := base.RoundTrip(req)
					if err != nil || req.URL.Path != "/v1/sessions/succeed/exact" {
						return resp, err
					}
					body, err := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					var reply hubclient.SessionResponse
					if err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(body, &reply) != nil {
						t.Fatalf("expected successful succession response, status=%d, read error=%v", resp.StatusCode, err)
					}
					replies = append(replies, reply)
					if path == "publication lock timeout" && len(replies) == 1 {
						lockSessions()
					}
					resp.Body = io.NopCloser(bytes.NewReader(body))
					return resp, nil
				})
				assertEvidenceTimeoutErr(t, r.Heartbeat(t.Context(), "shim"))
				unlock()
				unlock = nil
				r.Evidence = sessions
				r.Publisher = nil
				gotSnap, err := sessions.InspectEvidence("codex", reg.SessionID, time.Time{}, true, false)
				if err != nil || len(replies) != 1 || r.bound.ExecutionID != "" {
					t.Fatalf("after timeout: snap=%+v, err=%v, bound=%+v, replies=%d", gotSnap, err, r.bound, len(replies))
				}
				if path == "publication lock timeout" && (gotSnap.Record.ExecutionID != firstID || gotSnap.Generation != 1) {
					t.Fatalf("publication timeout wrote child: %+v", gotSnap)
				}
				if path == "post-publication admit timeout" && (gotSnap.Record.ExecutionID != replies[0].ExecutionID || gotSnap.Generation != 2) {
					t.Fatalf("post-publication timeout did not publish G2: %+v", gotSnap)
				}
				db, err := sql.Open("sqlite", h.file)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				counts := func() (children, claims, events int) {
					t.Helper()
					if err := db.QueryRow(`SELECT (SELECT count(*) FROM Execution WHERE prior_execution_id = ?),
						(SELECT count(*) FROM Claim), (SELECT count(*) FROM Event)`, firstID).Scan(&children, &claims, &events); err != nil {
						t.Fatal(err)
					}
					return children, claims, events
				}
				children, claims, events := counts()
				if children != 1 || claims != 1 {
					t.Fatalf("after commit: %d children, %d claims", children, claims)
				}
				h.clock.Advance(time.Second)
				r.mu.Lock()
				rebound := r.lookupHeld(t.Context())
				r.mu.Unlock()
				if !rebound || len(replies) != 2 || r.bound.ExecutionID != replies[0].ExecutionID ||
					replies[1].ExecutionID != replies[0].ExecutionID || replies[1].LeaseMS != replies[0].LeaseMS-1000 {
					t.Fatalf("idle tick did not recover first succession: rebound=%t, bound=%+v, replies=%+v", rebound, r.bound, replies)
				}
				if gotChildren, gotClaims, gotEvents := counts(); gotChildren != children || gotClaims != claims || gotEvents != events {
					t.Fatalf("replay changed hub state: children %d -> %d, claims %d -> %d, events %d -> %d", children, gotChildren, claims, gotClaims, events, gotEvents)
				}
			default:
				r.Hub.HTTP.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1/sessions/succeed/exact" {
						calls++
						if calls == 1 {
							switch path {
							case "definite refusal":
								return &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"lost","message":"proof refused"}}`))}, nil
							case "transient server status", "transient then definite refusal", "ended before idle retry", "opt-out before idle retry":
								return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("unavailable"))}, nil
							case "structured server failure":
								return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"unavailable","message":"hub restarting"}}`))}, nil
							case "rate limited":
								return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader("rate limited"))}, nil
							case "structured rate limit":
								return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"rate_limited","message":"try again"}}`))}, nil
							default:
								return nil, io.ErrUnexpectedEOF
							}
						}
						if calls == 2 && path == "transient then definite refusal" {
							return &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"lost","message":"proof refused"}}`))}, nil
						}
					}
					return base.RoundTrip(req)
				})
				if err := r.Heartbeat(t.Context(), "shim"); err == nil || calls != 1 {
					t.Fatalf("first succession attempt: %v, calls=%d", err, calls)
				}
				switch path {
				case "ended before idle retry":
					writeBindingEvidence(t, snap.BasePath+".ended", "1\n")
				case "opt-out before idle retry":
					r.SuccessionEnabled = func(context.Context) bool { return false }
				}
				r.mu.Lock()
				rebound := r.lookupHeld(t.Context())
				r.mu.Unlock()
				switch path {
				case "ended before idle retry", "opt-out before idle retry":
					if rebound || calls != 1 {
						t.Fatalf("%s retried on idle tick: rebound=%t, calls=%d", path, rebound, calls)
					}
					return
				case "transient then definite refusal":
					if rebound || calls != 2 {
						t.Fatalf("transient then definite refusal first tick: rebound=%t, calls=%d", rebound, calls)
					}
					// The definite refusal cleared attempt.retry, so a second idle tick sends nothing.
					r.mu.Lock()
					rebound = r.lookupHeld(t.Context())
					r.mu.Unlock()
					if rebound || calls != 2 {
						t.Fatalf("definite refusal did not clear idle retry: rebound=%t, calls=%d", rebound, calls)
					}
					// First-hop refusal stays uncached, so a later ResolveCall can still recover.
					second, primary, err := r.ResolveCall(t.Context(), "", reg.SessionID, reg.SessionID)
					if err != nil || !primary || second.Generation != 2 || second.HookSeen || calls != 3 {
						t.Fatalf("ResolveCall after transient then definite refusal = %+v, primary=%t, err=%v, calls=%d", second, primary, err, calls)
					}
					return
				case "definite refusal":
					if rebound || calls != 1 {
						t.Fatalf("definite refusal retried on idle tick: rebound=%t, calls=%d", rebound, calls)
					}
					// First-hop definite refusals are not cached in attempt.refusal, so a later
					// ResolveCall can still recover once the hub accepts succession.
					second, primary, err := r.ResolveCall(t.Context(), "", reg.SessionID, reg.SessionID)
					if err != nil || !primary || second.Generation != 2 || second.HookSeen || calls != 2 {
						t.Fatalf("ResolveCall after first-hop refusal = %+v, primary=%t, err=%v, calls=%d", second, primary, err, calls)
					}
					return
				default:
					if !rebound || calls != 2 {
						t.Fatalf("idle tick did not retry first succession: rebound=%t, calls=%d", rebound, calls)
					}
				}
			}

			target, ok := r.Primary()
			if !ok || target.Bound.Generation != 2 || target.Bound.Class.PriorExecutionID != firstID || target.Bound.Class.PriorGeneration != 1 {
				t.Fatalf("first succession wake target = %+v, ok=%t", target, ok)
			}
			if proved, err := target.ConfirmSuccessorWake(t.Context(), r.Hub); !proved || err != nil {
				t.Fatalf("second generation wake proof = %v, %v", proved, err)
			}
		})
	}
}

func TestNonCodexFirstSuccessionDoesNotArmIdleRetry(t *testing.T) {
	for _, path := range []string{"transient server status", "post-publication admit timeout"} {
		t.Run(path, func(t *testing.T) {
			h := newRestartableBindingHub(t)
			ancestor := proc.Ancestor{PID: 24, StartMS: 200, Name: "claude"}
			reg := store.Request{
				Host: "host", Client: "claude", SessionID: m2eSession, Source: "hook",
				Cwd: t.TempDir(), ClientPID: int64(ancestor.PID), ClientPIDStartMS: ancestor.StartMS,
			}
			first, err := h.store.Call(t.Context(), "sessions", reg)
			if err != nil {
				t.Fatal(err)
			}
			firstID := first["execution_id"].(string)
			sessions, _, token := bindingEvidenceFilesFor(t, "claude")
			sessions.SetPublicationGuards(enableResolverSuccession, func() bool { return true })
			snap, err := sessions.InspectEvidence("claude", reg.SessionID, time.Time{}, true, false)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := sessionproof.EncodeRecord(sessionproof.Record{
				Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
				Generation: 1, ExecutionID: firstID,
			})
			if err != nil {
				t.Fatal(err)
			}
			writeBindingEvidence(t, snap.BasePath, "1\n")
			writeBindingEvidence(t, snap.BasePath+".execution", string(raw))

			client := *h.srv.Client()
			r := New(&hubclient.Client{Config: config{h.srv.URL}, HTTP: &client}, "claude")
			r.Host, r.CWD, r.Evidence = reg.Host, reg.Cwd, sessions
			r.Getenv = func(key string) string {
				if key == "CLAUDE_CODE_SESSION_ID" {
					return reg.SessionID
				}
				return ""
			}
			r.SuccessionEnabled = enableResolverSuccession
			r.ParentAlive = func() bool { return true }
			r.Ancestor = func() (proc.Ancestor, error) { return ancestor, nil }

			b, err := r.Resolve(t.Context(), "")
			if err != nil || b.Generation != 1 || !b.HookSeen {
				t.Fatalf("generation 1: admitted %+v, error=%v", b, err)
			}
			h.clock.Advance(16 * time.Minute)

			base := r.Hub.HTTP.Transport
			succeedCalls := 0
			if path == "transient server status" {
				r.Hub.HTTP.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1/sessions/succeed/exact" {
						succeedCalls++
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("unavailable"))}, nil
					}
					return base.RoundTrip(req)
				})
				if err := r.Heartbeat(t.Context(), "shim"); err == nil || succeedCalls != 1 {
					t.Fatalf("claude first succession transient fault: err=%v, calls=%d", err, succeedCalls)
				}
				if r.succession == nil || r.succession.retry || r.succession.refusal != nil {
					t.Fatalf("claude first succession attempt = %+v, want retry=false and refusal=nil", r.succession)
				}
				return
			}

			liveSessions := hook.NewSessions(token)
			liveSessions.SetPublicationGuards(r.SuccessionEnabled, r.ParentAlive)
			var unlock func()
			r.Publisher = &afterPublishPublisher{
				inner: sessions,
				after: func() {
					r.Evidence = liveSessions
					var lockErr error
					unlock, lockErr = liveSessions.Lock(time.Second)
					if lockErr != nil {
						t.Fatal(lockErr)
					}
					t.Cleanup(func() {
						if unlock != nil {
							unlock()
						}
					})
				},
			}
			r.Hub.HTTP.Transport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/v1/sessions/succeed/exact" {
					succeedCalls++
				}
				return base.RoundTrip(req)
			})
			assertEvidenceTimeoutErr(t, r.Heartbeat(t.Context(), "shim"))
			unlock()
			unlock = nil
			r.Evidence = sessions
			r.Publisher = nil
			if succeedCalls != 1 || r.succession == nil || r.succession.retry {
				t.Fatalf("claude post-publication admit timeout: calls=%d, attempt=%+v", succeedCalls, r.succession)
			}
			// Non-Codex lookupHeld recovers the published G2 record via ordinary reattach
			// rather than replaying /v1/sessions/succeed/exact through attempt.retry.
			r.mu.Lock()
			rebound := r.lookupHeld(t.Context())
			r.mu.Unlock()
			if !rebound || succeedCalls != 1 || r.bound.Generation != 2 || r.bound.Class.PriorExecutionID != firstID {
				t.Fatalf("claude lookupHeld after post-publication admit timeout: rebound=%t, calls=%d, bound=%+v", rebound, succeedCalls, r.bound)
			}
		})
	}
}
