package hubclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Like net/http, retain request values but detach the transport's cancellation.
func detachedDialContext(req context.Context) context.Context {
	return context.WithoutCancel(context.WithValue(req, reconcileContext{}, req))
}

type dialProbe struct {
	net.Conn
	closed atomic.Bool
}

func (c *dialProbe) Close() error {
	c.closed.Store(true)
	return nil
}

func TestReconcileDialCanceledAtHandoff(t *testing.T) {
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	for _, contexts := range [][2]context.Context{{stopped, t.Context()}, {t.Context(), stopped}} {
		conn := &dialProbe{}
		if err := checkReconcileDial(contexts[0], contexts[1], conn); !errors.Is(err, context.Canceled) || !conn.closed.Load() {
			t.Fatalf("connection received during shutdown: err=%v closed=%v", err, conn.closed.Load())
		}
	}
}

func TestReconcileDialSelection(t *testing.T) {
	firstErr, secondErr := errors.New("primary refused"), errors.New("backup refused")
	const delay = 100 * time.Millisecond
	for _, tc := range []struct {
		name          string
		ordinary      bool
		first, second time.Duration
		err1, err2    error
		wantDials     int32
		winner        int // 0 for an error, 1 for the primary, 2 for the backup
		wantElapsed   time.Duration
	}{
		{"ordinary request keeps its HTTP hedge", true, 2 * delay, 0, nil, nil, 1, 1, 2 * delay},
		{"fast success", false, 0, 0, nil, nil, 1, 1, 0},
		{"fast failure", false, 0, 0, firstErr, nil, 1, 0, 0},
		{"backup wins", false, 3 * delay, 0, nil, nil, 2, 2, delay},
		{"primary wins after backup starts", false, 2 * delay, 2 * delay, nil, nil, 2, 1, 2 * delay},
		{"backup fails first", false, 2 * delay, 0, nil, secondErr, 2, 1, 2 * delay},
		{"primary fails first", false, 2 * delay, 2 * delay, firstErr, nil, 2, 2, 3 * delay},
		{"both fail, primary first", false, 2 * delay, 2 * delay, firstErr, secondErr, 2, 0, 3 * delay},
		{"both fail, backup first", false, 2 * delay, 0, firstErr, secondErr, 2, 0, 2 * delay},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var calls atomic.Int32
				var first, second dialProbe
				attempt := func(conn *dialProbe, wait, offset time.Duration, failure error) dialFunc {
					return func(_ context.Context, network, addr string) (net.Conn, error) {
						calls.Add(1)
						if network != "tcp" || addr != "hub.test:443" || time.Since(start) != offset {
							t.Errorf("dial %s %s at %s, want tcp hub.test:443 at %s", network, addr, time.Since(start), offset)
						}
						// A connection can arrive even after the other dial won.
						time.Sleep(wait)
						if failure != nil {
							return nil, failure
						}
						return conn, nil
					}
				}
				dial := reconcileDial(attempt(&first, tc.first, 0, tc.err1),
					attempt(&second, tc.second, delay, tc.err2), delay)
				ctx := t.Context()
				if !tc.ordinary {
					ctx = detachedDialContext(ctx)
				}
				got, err := dial(ctx, "tcp", "hub.test:443")
				if elapsed := time.Since(start); elapsed != tc.wantElapsed {
					t.Fatalf("dial returned at %s, want %s", elapsed, tc.wantElapsed)
				}
				synctest.Sleep(4 * delay)
				if calls.Load() != tc.wantDials {
					t.Fatalf("dials = %d, want %d", calls.Load(), tc.wantDials)
				}
				if tc.winner == 0 {
					if got != nil || !errors.Is(err, firstErr) {
						t.Fatalf("got %v, %v, want primary error", got, err)
					}
					return
				}
				winner, loser := &first, &second
				if tc.winner == 2 {
					winner, loser = loser, winner
				}
				if err != nil || got != winner || winner.closed.Load() {
					t.Fatalf("got %p, %v, want live connection %p", got, err, winner)
				}
				if tc.wantDials == 2 && tc.err1 == nil && tc.err2 == nil && !loser.closed.Load() {
					t.Fatal("late connection was left open")
				}
			})
		})
	}
}

func TestReconcileDialCancellation(t *testing.T) {
	const delay = 100 * time.Millisecond
	for _, tc := range []struct {
		name             string
		budget, cancelAt time.Duration
		transport        bool
		wantDials        int32
	}{
		{"request already canceled", time.Second, 0, false, 0},
		{"transport already canceled", time.Second, 0, true, 0},
		{"request canceled before backup", time.Second, delay / 2, false, 1},
		{"transport canceled during both", time.Second, 2 * delay, true, 2},
		{"request canceled during both", time.Second, 2 * delay, false, 2},
		{"deadline at backup threshold", delay, -1, false, 1},
		{"deadline during both", 2 * delay, -1, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				req, cancelRequest := context.WithTimeout(t.Context(), tc.budget)
				defer cancelRequest()
				ctx, cancelTransport := context.WithCancel(detachedDialContext(req))
				defer cancelTransport()
				cancel := cancelRequest
				if tc.transport {
					cancel = cancelTransport
				}
				wantErr, elapsed := context.Canceled, tc.cancelAt
				switch {
				case tc.cancelAt < 0:
					wantErr, elapsed = context.DeadlineExceeded, tc.budget
				case tc.cancelAt == 0:
					cancel()
				default:
					time.AfterFunc(tc.cancelAt, cancel)
				}
				var started, stopped atomic.Int32
				block := func(ctx context.Context, _, _ string) (net.Conn, error) {
					started.Add(1)
					<-ctx.Done()
					stopped.Add(1)
					return nil, ctx.Err()
				}
				start := time.Now()
				conn, err := reconcileDial(block, block, delay)(ctx, "tcp", "hub.test:443")
				synctest.Wait()
				if conn != nil || !errors.Is(err, wantErr) || time.Since(start) != elapsed {
					t.Fatalf("got %v, %v after %v, want %v after %v", conn, err, time.Since(start), wantErr, elapsed)
				}
				if started.Load() != tc.wantDials || stopped.Load() != tc.wantDials {
					t.Fatalf("started %d, stopped %d, want %d each", started.Load(), stopped.Load(), tc.wantDials)
				}
			})
		})
	}
}

// The proxy accepts the whole snapshot. Whether the warning reaches the
// caller or the reply is lost, the proxy must see only one HTTP request.
func TestReconcileDialProxyReceivesOneSnapshot(t *testing.T) {
	t.Run("warning returned", func(t *testing.T) { checkReconcileProxy(t, true) })
	t.Run("reply lost", func(t *testing.T) { checkReconcileProxy(t, false) })
}

func checkReconcileProxy(t *testing.T, reply bool) {
	synctest.Test(t, func(t *testing.T) {
		const proxy = "proxy.test:8080"
		const delay = hedgeDelay
		var dials, requests, backups atomic.Int32
		var canceled atomic.Bool
		attempt := func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != proxy {
				t.Errorf("dialed %s %s, want tcp %s", network, addr, proxy)
			}
			if dials.Add(1) == 1 {
				<-ctx.Done()
				canceled.Store(true)
				return nil, ctx.Err()
			}
			client, peer := net.Pipe()
			go func() {
				defer func() { _ = peer.Close() }()
				r, err := http.ReadRequest(bufio.NewReader(peer))
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = r.Body.Close() }()
				raw, err := io.ReadAll(r.Body)
				var snapshot ReconcileRequest
				if err != nil || json.Unmarshal(raw, &snapshot) != nil || snapshot.ExecutionID != "ex" ||
					r.Method != "POST" || r.URL.String() != "http://127.0.0.1/iris"+reconcilePath {
					t.Errorf("unexpected snapshot: %s %s %q (%v)", r.Method, r.URL, raw, err)
				}
				requests.Add(1)
				time.Sleep(2 * delay)
				if reply {
					if _, err := io.WriteString(peer, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"+`{"message":"overlap"}`); err != nil {
						t.Error(err)
					}
				}
			}()
			return client, nil
		}
		tr := newTransport()
		tr.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: proxy})
		tr.DialContext = reconcileDial(attempt, attempt, delay)
		backup := tripFunc(func(*http.Request) (*http.Response, error) {
			backups.Add(1)
			return answer("{}"), nil
		})
		h := hedge{primary: tr, backup: backup, delay: delay}
		c := &Client{Config: staticConfig{url: "http://127.0.0.1/iris"}, HTTP: &http.Client{Transport: h}}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		out, err := c.Reconcile(ctx, ReconcileRequest{ExecutionID: "ex"})
		synctest.Wait()
		var transportErr *TransportError
		if reply {
			if err != nil || out.Message != "overlap" {
				t.Fatalf("expected the first snapshot's warning, got %q, %v", out.Message, err)
			}
		} else if !errors.As(err, &transportErr) {
			t.Fatalf("expected a transport error for a lost reply, got %v", err)
		}
		if elapsed := time.Since(start); elapsed != 3*delay {
			t.Fatalf("reconcile took %v, want %v", elapsed, 3*delay)
		}
		if ctx.Err() != nil || !canceled.Load() ||
			dials.Load() != 2 || requests.Load() != 1 || backups.Load() != 0 {
			t.Fatalf("error %v, canceled %t, dials %d, requests %d, HTTP backups %d",
				err, canceled.Load(), dials.Load(), requests.Load(), backups.Load())
		}
	})
}
