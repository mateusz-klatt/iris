package binding

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestMaintainRetriesBetweenRegularHeartbeats(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		waitForCall bool
		want        []int
		lost        bool
	}{
		{"transient transport error", 0, "", false, []int{20, 25, 40, 45, 60}, false},
		{"renewal timeouts", 0, "", true, []int{20, 35, 40, 55, 60}, false},
		{"lost", http.StatusConflict, `{"error":{"code":"lost"}}`, false, []int{20}, true},
		{"unauthorized", http.StatusUnauthorized, `{"error":{"code":"unauthorized"}}`, false, []int{20, 40, 60}, false},
		{"proxy unauthorized", http.StatusUnauthorized, "", false, []int{20, 40, 60}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var beats, deadlines []int
				r := retryTestResolver(func(req *http.Request) (*http.Response, error) {
					beats = append(beats, int(time.Since(start)/time.Second))
					if tc.waitForCall {
						deadline, _ := req.Context().Deadline()
						deadlines = append(deadlines, int(deadline.Sub(start)/time.Second))
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					if tc.status == 0 {
						return nil, errors.New("connection temporarily down")
					}
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan struct{})
				go func() {
					defer close(done)
					r.Maintain(ctx, "watch", 20*time.Second, func() bool { return true }, func() { t.Error("a renewal failed open to parent loss") })
				}()
				synctest.Wait()
				time.Sleep(60 * time.Second)
				synctest.Wait()
				cancel()
				<-done
				if !slices.Equal(beats, tc.want) || r.Lost() != tc.lost {
					t.Fatalf("beats at %v seconds, want %v; lost=%t, want %t", beats, tc.want, r.Lost(), tc.lost)
				}
				if tc.waitForCall && !slices.Equal(deadlines, []int{30, 40, 50, 60, 70}) {
					t.Fatalf("renewal retry overran the next tick: deadlines at %v seconds", deadlines)
				}
			})
		})
	}
}

func TestMaintainDoesNotRetryAnAbandonedRenewal(t *testing.T) {
	for _, cause := range []string{"parent ended", "context canceled", "binding changed"} {
		t.Run(cause, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var paths []string
				r := retryTestResolver(func(req *http.Request) (*http.Response, error) {
					paths = append(paths, req.URL.Path)
					return nil, errors.New("connection temporarily down")
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				stopped := false
				done := make(chan struct{})
				parentAlive := func() bool { return cause != "parent ended" || time.Since(start) < 23*time.Second }
				go func() {
					defer close(done)
					r.Maintain(ctx, "watch", 20*time.Second, parentAlive, func() { stopped = true })
				}()
				synctest.Wait()
				time.Sleep(22 * time.Second)
				synctest.Wait()
				want := []string{"/v1/executions/old/heartbeat"}
				switch cause {
				case "context canceled":
					cancel()
				case "binding changed":
					r.mu.Lock()
					r.keepHeld(Bound{ExecutionID: "new", Generation: 2})
					r.mu.Unlock()
					want = append(want, "/v1/executions/new/heartbeat")
				}
				time.Sleep(18 * time.Second)
				synctest.Wait()
				cancel()
				<-done
				if !slices.Equal(paths, want) || stopped != (cause == "parent ended") {
					t.Fatalf("renewals %v, want %v; parent stop=%t", paths, want, stopped)
				}
			})
		})
	}
}

func retryTestResolver(transport adoptionTransport) *Resolver {
	return &Resolver{
		Hub:   &hubclient.Client{Config: config{"http://127.0.0.1"}, HTTP: &http.Client{Transport: transport}},
		bound: Bound{ExecutionID: "old", Generation: 1},
	}
}
