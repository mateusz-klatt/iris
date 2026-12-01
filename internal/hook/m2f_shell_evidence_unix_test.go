//go:build !windows

package hook

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestM2fShellStatusRechecksExactEvidence(t *testing.T) {
	const register = "register:gen=1:retry=0:end=0:opt=true"
	for _, tc := range []struct {
		name     string
		reduced  bool
		combined bool
		success  []string
	}{
		{"full combined", false, true, []string{"reconcile_session:gen=1:retry=0:end=0:opt=true"}},
		{"reduced combined", true, true, []string{"reconcile_scoped_session:gen=1:retry=0:end=0:opt=true"}},
		{"full split", false, false, []string{register, "reconcile:id=" + m2cExecID(1) + ":gen=1"}},
		{"reduced split", true, false, []string{register, "reconcile_scoped:id=" + m2cExecID(1) + ":gen=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, damage := range []bool{true, false} {
				t.Run(map[bool]string{true: "damaged exact record", false: "legacy generation only"}[damage], func(t *testing.T) {
					f := newScopeFixture(t)
					frozen := time.Now()
					f.m.mono = func() time.Time { return frozen }
					f.r.Memory = f.m
					f.r.SuccessionEnabled = func(context.Context) bool { return true }
					f.m.Remember("claude", "s", 1)
					recordPath := executionPath(f.m.name("claude", "s"))
					resp := m2cClassifiedSession(m2cExecID(1), 1, "", "hook", "initial", true)
					resp.SessionID = "s"
					h := &m2cHub{
						regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
							return resp, nil
						},
						combinedFn: func(context.Context, hubclient.ShellSessionRequest) (hubclient.ShellResponse, error) {
							return hubclient.ShellResponse{Session: resp}, nil
						},
					}
					f.r.Hub = h
					if tc.reduced {
						f.reduced(time.Minute)
						f.r.Hub = m2cScopedCombinedHub{
							m2cHub: h,
							scopedCombFn: func(context.Context, hubclient.ScopedSessionRequest) (hubclient.ShellResponse, error) {
								return hubclient.ShellResponse{Session: resp}, nil
							},
						}
						if tc.combined {
							f.warm()
						}
					} else if tc.combined {
						f.r.Hub = m2cCombinedHub{h}
					}
					var gotScope gitinfo.Scope
					out, state := f.run(func(_ context.Context, _ string, scope gitinfo.Scope, _ *gitinfo.Attempt) (map[string]string, error) {
						gotScope = scope
						if damage {
							if err := os.WriteFile(recordPath, []byte("damaged"), 0o600); err != nil {
								t.Error(err)
								return nil, err
							}
						}
						return map[string]string{}, nil
					}, time.Second)
					assertAllow(t, ClientClaude, out)
					wantScope := gitinfo.FullScope
					if tc.reduced {
						wantScope = gitinfo.ReducedScope
					}
					if gotScope != wantScope {
						t.Fatalf("status scope = %v, want %v", gotScope, wantScope)
					}
					wantTrace := tc.success
					var wantObservations []string
					if damage {
						wantTrace = nil
						if !tc.combined {
							wantTrace = []string{register}
						}
						wantObservations = []string{DamagedGenerationProof + " at " + recordPath}
						rec, err := os.ReadFile(recordPath)
						if err != nil || string(rec) != "damaged" {
							t.Fatalf("local veto rewrote damaged exact record: %q, %v", rec, err)
						}
					}
					if got := state.observations(); !slices.Equal(got, wantObservations) {
						t.Fatalf("observations = %v, want %v", got, wantObservations)
					}
					if !slices.Equal(h.trace, wantTrace) {
						t.Fatalf("request trace = %v, want %v", h.trace, wantTrace)
					}
				})
			}
		})
	}
}
