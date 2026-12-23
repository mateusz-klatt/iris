//go:build compat

package hook

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type compatExchange struct {
	method, uri, body string
	status            int
}

// compatTrace records wire bytes while forwarding each request to the current live hub.
// The proxy address stays fixed while the hub process and its ephemeral port change.
type compatTrace struct {
	url      string
	target   atomic.Pointer[url.URL]
	mu       sync.Mutex
	idle     sync.Cond
	pending  int
	exchange []compatExchange
	faults   []error
	changed  chan struct{}
}

func newCompatTrace(t *testing.T, h *liveCompatHub) *compatTrace {
	t.Helper()
	return newCompatTraceWithBindGate(t, h, nil)
}

func newCompatTraceWithBindGate(t *testing.T, h *liveCompatHub, releaseBind <-chan struct{}) *compatTrace {
	t.Helper()
	return newCompatTraceWithGates(t, h, releaseBind, nil, nil)
}

func newCompatTraceWithGates(t *testing.T, h *liveCompatHub, releaseBind <-chan struct{}, beforeForward, afterRecord func(*http.Request)) *compatTrace {
	t.Helper()
	trace := &compatTrace{changed: make(chan struct{})}
	trace.idle.L = &trace.mu
	trace.useHub(t, h)
	base := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(base.CloseIdleConnections)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(trace.target.Load())
			r.Out.Host = "historical.iris.test"
		},
		Transport: compatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			trace.mu.Lock()
			trace.pending++
			trace.mu.Unlock()
			defer func() {
				trace.mu.Lock()
				trace.pending--
				if trace.pending == 0 {
					trace.idle.Broadcast()
				}
				trace.mu.Unlock()
			}()
			// At this point the proxy has set the upstream host and address. The URI
			// still has the client's path and query, including the original encoding.
			var raw []byte
			if req.Body != nil {
				var err error
				raw, err = io.ReadAll(req.Body)
				_ = req.Body.Close()
				if err != nil {
					return nil, err
				}
				req.Body = io.NopCloser(bytes.NewReader(raw))
			}
			record := compatExchange{method: req.Method, uri: req.URL.RequestURI(), body: string(raw)}
			if beforeForward != nil {
				beforeForward(req)
			}
			res, err := base.RoundTrip(req)
			if err == nil {
				record.status = res.StatusCode
			}
			fault := err
			gated := releaseBind != nil && record.uri == "/v1/bind" && record.status == http.StatusOK
			if gated {
				// A test may stop the upstream process as soon as it sees this trace.
				// Finish reading the bind reply before publishing that signal.
				body, err := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if err != nil {
					return nil, err
				}
				res.Body = io.NopCloser(bytes.NewReader(body))
			}
			trace.mu.Lock()
			at := len(trace.exchange)
			trace.exchange = append(trace.exchange, record)
			trace.faults = append(trace.faults, fault)
			close(trace.changed)
			trace.changed = make(chan struct{})
			trace.mu.Unlock()
			if afterRecord != nil {
				afterRecord(req)
			}
			if gated {
				select {
				case <-releaseBind:
				case <-req.Context().Done():
					// The hub has answered, but the client gave up before this reply reached it.
					trace.mu.Lock()
					trace.exchange[at].status, trace.faults[at] = 0, req.Context().Err()
					trace.mu.Unlock()
				}
			}
			return res, err
		}),
	}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	trace.url = server.URL
	return trace
}

func (p *compatTrace) useHub(t *testing.T, h *liveCompatHub) {
	t.Helper()
	u, err := url.Parse(h.baseURL)
	if err != nil {
		t.Fatal(err)
	}
	p.target.Store(u)
}

func (p *compatTrace) snapshot() []compatExchange {
	exchanges, _ := p.recorded()
	return exchanges
}

// A losing hedge can still be unwinding in the proxy after the hook exits.
func (p *compatTrace) settledSnapshot() []compatExchange {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.pending > 0 {
		p.idle.Wait()
	}
	return slices.Clone(p.exchange)
}

// recorded returns the exchanges and the round-trip error for each, in order.
// A canceled round trip can leave status 0 and a context.Canceled fault; the
// exchange itself stays the bytes that were compared.
func (p *compatTrace) recorded() ([]compatExchange, []error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.exchange), slices.Clone(p.faults)
}

// clientCanceled reports a round trip at or after from that ended with
// status 0 and a cancellation error.
func (p *compatTrace) clientCanceled(from int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := from; i < len(p.exchange) && i < len(p.faults); i++ {
		req := p.exchange[i]
		if req.status == 0 && replayClientCanceled(p.faults[i]) {
			return true
		}
	}
	return false
}

func (p *compatTrace) wait(t *testing.T, accept func([]compatExchange) bool) []compatExchange {
	t.Helper()
	timeout := time.NewTimer(40 * time.Second)
	defer timeout.Stop()
	for {
		p.mu.Lock()
		trace, changed := slices.Clone(p.exchange), p.changed
		p.mu.Unlock()
		if accept(trace) {
			return trace
		}
		select {
		case <-changed:
		case <-timeout.C:
			t.Fatalf("timed out waiting for hub traffic; got %+v", trace)
		case <-t.Context().Done():
			t.Fatalf("waiting for hub traffic: %v", t.Context().Err())
		}
	}
}

func assertCompatNoSucceed(t *testing.T, trace []compatExchange) {
	t.Helper()
	for _, req := range trace {
		if strings.Contains(req.uri, "/succeed") {
			t.Errorf("unexpected succession request: %+v", req)
		}
	}
}
