package hub

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// shortWriteTime is how long a connector reply may take to be written once shortWrites is called.
const shortWriteTime = time.Millisecond + connectorGrace

func shortWrites(h *Hub) { h.mcpDeadline = shortWriteTime - connectorGrace }

// fill writes to a client that does not read until no more fits and the write fails. One large write
// is not enough: Windows takes a write of any size when nothing is waiting to be sent.
func fill(w io.Writer) (err error) {
	chunk := make([]byte, 1<<20)
	for err == nil {
		_, err = w.Write(chunk)
	}
	return err
}

// hubConn is the hub's end of a client's TCP connection. It records the write deadlines that the
// hub sets. Once stalled, whatever the hub writes waits behind more data than the connection can
// hold, as it does behind earlier replies that the client never read.
type hubConn struct {
	*net.TCPConn
	stalled atomic.Bool
	begun   chan string   // what the hub tried to write on the stalled connection
	ended   chan error    // how that write ended
	closed  chan struct{} // the connection's goroutine has finished

	mu        sync.Mutex
	deadlines []time.Time
}

func (c *hubConn) SetWriteDeadline(deadline time.Time) error {
	c.mu.Lock()
	c.deadlines = append(c.deadlines, deadline)
	c.mu.Unlock()
	return c.TCPConn.SetWriteDeadline(deadline)
}

// running is the write deadline in force, or the zero time.
func (c *hubConn) running() (deadline time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.deadlines) > 0 {
		deadline = c.deadlines[len(c.deadlines)-1]
	}
	return deadline
}

// started lists the write deadlines that the hub has started so far.
func (c *hubConn) started() (deadlines []time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, deadline := range c.deadlines {
		if !deadline.IsZero() {
			deadlines = append(deadlines, deadline)
		}
	}
	return deadlines
}

func (c *hubConn) Write(p []byte) (int, error) {
	if !c.stalled.Load() {
		return c.TCPConn.Write(p)
	}
	c.begun <- string(p)
	err := fill(c.TCPConn)
	c.ended <- err
	return 0, err
}

type hubListener struct {
	net.Listener
	accepted chan *hubConn
}

func (l *hubListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	c := &hubConn{TCPConn: conn.(*net.TCPConn), begun: make(chan string, 4), ended: make(chan error, 4), closed: make(chan struct{})}
	l.accepted <- c
	return c, nil
}

// serveConnector serves h on a real TCP port, over HTTP/2 with TLS or over plain HTTP/1.1. Its
// client sends the body of a request with Expect: 100-continue only when the hub asks for it.
func serveConnector(t *testing.T, h *Hub, protocol string) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(h)
	server.Listener = &hubListener{Listener: server.Listener, accepted: make(chan *hubConn, 32)}
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if c, plain := conn.(*hubConn); plain && state == http.StateClosed {
			close(c.closed)
		}
	}
	if protocol == "HTTP/2.0" {
		server.EnableHTTP2 = true
		server.StartTLS()
	} else {
		server.Start()
	}
	server.Client().Transport.(*http.Transport).ExpectContinueTimeout = 20 * time.Second
	t.Cleanup(func() {
		server.CloseClientConnections() // a failed test can leave a request behind
		server.Close()
	})
	return server
}

// requestTo is a request for the client of server. A body is sent once the hub has asked for it.
func requestTo(t *testing.T, server *httptest.Server, method, path string, credentials http.Header, body io.Reader) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	r.Host = "iris.example"
	if body != nil {
		r.Header = credentials.Clone()
		r.Header.Set("Expect", "100-continue")
	}
	return r
}

// connectorPeer is a client's HTTP/1.1 connection to the hub, seen from both ends.
type connectorPeer struct {
	net.Conn
	reader *bufio.Reader
	hub    *hubConn
}

func dialConnector(t *testing.T, server *httptest.Server) *connectorPeer {
	t.Helper()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	return &connectorPeer{Conn: conn, reader: bufio.NewReader(conn), hub: <-server.Listener.(*hubListener).accepted}
}

func (c *connectorPeer) send(t *testing.T, request string) {
	t.Helper()
	if _, err := io.WriteString(c, request); err != nil {
		t.Fatal(err)
	}
}

// ask sends a request and returns the whole reply, which must leave the connection open.
func (c *connectorPeer) ask(t *testing.T, status int, request string) []byte {
	t.Helper()
	c.send(t, request)
	response, err := http.ReadResponse(c.reader, nil)
	if err != nil {
		t.Fatalf("no reply to %.40q: %v", request, err)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != status || response.Close {
		t.Fatalf("the reply to %.40q was %d, close %t, %v; want %d on a connection that stays open", request, response.StatusCode, response.Close, err, status)
	}
	return body
}

// within returns what arrives on c. Only a hub that never delivers it makes the test wait long.
func within[T any](t *testing.T, c <-chan T, missing string) (value T) {
	t.Helper()
	select {
	case value = <-c:
	case <-time.After(20 * time.Second):
		t.Fatal(missing)
	}
	return value
}

// A client that does not read holds a connection only until the write deadline, whatever the hub
// answers it: a refusal before or after routing, or an ordinary answer. Each connection has carried
// a request before, as a reused one has.
func TestConnectorRepliesToAStalledClientEndOnTheDeadline(t *testing.T) {
	h, _ := connectorSetup(t)
	client, _ := addConnectorClient(t, h, connectorCallback, "")
	shortWrites(h)
	server := serveConnector(t, h, "HTTP/1.1")
	badResponseType := authorizeQuery(client.ID, func(q url.Values) { q.Set("response_type", "token") })
	const overQuota = "over quota"
	cases := []struct{ name, request, reply string }{
		{"wrong Host", "POST /mcp HTTP/1.1\r\nHost: other.example\r\nContent-Length: 0\r\n\r\n", "401"},
		{"control character", "GET /mcp/%00 HTTP/1.1\r\nHost: iris.example\r\n\r\n", "400"},
		{"oversized body", "POST /mcp/token HTTP/1.1\r\nHost: iris.example\r\nContent-Length: 100000\r\n\r\n", "413"},
		{"unknown route", "GET /mcp?x=1 HTTP/1.1\r\nHost: iris.example\r\n\r\n", "404"},
		{"client credentials", "POST /mcp/token HTTP/1.1\r\nHost: iris.example\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 0\r\n\r\n", "401"},
		{"refusal to the callback", "GET " + badResponseType + " HTTP/1.1\r\nHost: iris.example\r\n\r\n", "302"},
		{"ordinary answer", "GET /.well-known/oauth-protected-resource HTTP/1.1\r\nHost: iris.example\r\n\r\n", "200"},
		{"method on /mcp", "GET /mcp HTTP/1.1\r\nHost: iris.example\r\n\r\n", "405"},
		{overQuota, "GET /mcp?x=1 HTTP/1.1\r\nHost: iris.example\r\n\r\n", "429"},
	}
	stalled := make([]*hubConn, len(cases))
	for i, tc := range cases {
		c := dialConnector(t, server)
		c.ask(t, http.StatusNotFound, "GET /mcp/unknown HTTP/1.1\r\nHost: iris.example\r\n\r\n")
		if tc.name == overQuota {
			for h.sharedRate("oauth") == 0 { // spend the window
			}
		}
		c.hub.stalled.Store(true)
		c.send(t, tc.request)
		if got := within(t, c.hub.begun, tc.name+": the hub wrote nothing"); !strings.HasPrefix(got, "HTTP/1.1 "+tc.reply+" ") {
			t.Errorf("%s: the hub wrote %q, want a %s", tc.name, got, tc.reply)
		}
		stalled[i] = c.hub
	}
	for i, tc := range cases {
		if err := within(t, stalled[i].ended, tc.name+": the write went on past its deadline"); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("%s: the write ended with %v, want a passed deadline", tc.name, err)
		}
		within(t, stalled[i].closed, tc.name+": the hub kept the connection")
	}
}

// writerWithDeadline answers SetWriteDeadline with err.
type writerWithDeadline struct {
	http.ResponseWriter
	err error
}

func (w writerWithDeadline) SetWriteDeadline(time.Time) error { return w.err }

// If a wrapper hides the deadlines of the server's writer, no connector reply has one. The log says
// so once. It says nothing for a client that has gone, nor for the writers of net/http.
func TestConnectorLogsOnceThatItsRepliesHaveNoDeadline(t *testing.T) {
	const line = "connector replies have no write deadline"
	const metadata = "/.well-known/oauth-protected-resource"
	logged := func(h *Hub) *bytes.Buffer {
		var logs bytes.Buffer
		h.Log = log.New(&logs, "", 0)
		return &logs
	}
	for _, path := range []string{metadata, "/mcp", "/mcp/%00"} {
		h, _ := connectorSetup(t)
		logs := logged(h)
		ask := func(w http.ResponseWriter) {
			r := httptest.NewRequest("GET", "http://iris.example"+path, nil)
			r.Header.Set("X-Forwarded-Proto", "https")
			h.ServeHTTP(w, r)
		}
		ask(writerWithDeadline{httptest.NewRecorder(), nil})
		ask(writerWithDeadline{httptest.NewRecorder(), net.ErrClosed})
		if strings.Contains(logs.String(), line) {
			t.Errorf("%s: the log blames the writer for a client that has gone:\n%s", path, logs)
		}
		for range 3 {
			ask(struct{ http.ResponseWriter }{httptest.NewRecorder()})
		}
		if got := strings.Count(logs.String(), line); got != 1 {
			t.Errorf("%s: the log says %d times that replies have no deadline, want once:\n%s", path, got, logs)
		}
	}
	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		h, _ := connectorSetup(t)
		logs := logged(h)
		server := serveConnector(t, h, protocol)
		response, err := server.Client().Do(requestTo(t, server, "GET", metadata, nil, nil))
		if err != nil || response.Proto != protocol || response.StatusCode != http.StatusOK {
			t.Fatalf("%s: %v, %v", protocol, response, err)
		}
		_ = response.Body.Close()
		server.Close() // ends the goroutines that write to the log
		if strings.Contains(logs.String(), line) {
			t.Errorf("%s: Go's own writer has deadlines, but the log says otherwise:\n%s", protocol, logs)
		}
	}
}

// A client that sends requests on one connection and never reads fills it with the hub's own replies.
// The hub then closes the connection. Small buffers make the replies to these requests enough.
func TestConnectorClientThatNeverReadsLosesItsConnection(t *testing.T) {
	h, _ := connectorSetup(t)
	shortWrites(h)
	c := dialConnector(t, serveConnector(t, h, "HTTP/1.1"))
	_ = c.Conn.(*net.TCPConn).SetReadBuffer(4096)
	_ = c.hub.SetWriteBuffer(4096)
	go func() {
		_, _ = io.WriteString(c, strings.Repeat("GET /.well-known/oauth-protected-resource HTTP/1.1\r\nHost: iris.example\r\n\r\n", 5000))
	}()
	within(t, c.hub.closed, "the hub kept a connection whose client never reads")
}

// Over HTTP/2 a client can hold up one reply on a healthy connection when it takes no more data for
// that stream. /mcp/large stands in for a reply that does not fit into what the client takes.
func TestConnectorReplyToAStalledStreamEndsOnTheDeadline(t *testing.T) {
	h, _ := connectorSetup(t)
	shortWrites(h)
	ended := make(chan struct{})
	h.mux.HandleFunc("GET /mcp/large", func(w http.ResponseWriter, _ *http.Request) {
		_ = fill(w)
		close(ended)
	})
	server := serveConnector(t, h, "HTTP/2.0")
	response, err := server.Client().Do(requestTo(t, server, "GET", "/mcp/large", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	within(t, ended, "the write went on past its deadline")
	if _, err := io.Copy(io.Discard, response.Body); err == nil || response.Proto != "HTTP/2.0" {
		t.Errorf("the reply over %s was cut off, but the client took it for a complete one", response.Proto)
	}
}

// When the interim reply cannot be sent, no later reply can. The request then ends before any OAuth
// work, even with its whole body there, so the client can still use the refresh token.
func TestConnectorUnsentInterimReplySpendsNoToken(t *testing.T) {
	h, _ := connectorSetup(t)
	consoleAccount(t, h, "Person", "member")
	_, refresh, clientID, secret := connectorAccessToken(t, h, "Person")
	shortWrites(h)
	c := dialConnector(t, serveConnector(t, h, "HTTP/1.1"))
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "resource": {connectorIssuer}}.Encode()
	credentials := basicAuth(clientID, secret)
	c.hub.stalled.Store(true)
	c.send(t, fmt.Sprintf("POST /mcp/token HTTP/1.1\r\nHost: iris.example\r\nAuthorization: %s\r\nContent-Type: application/x-www-form-urlencoded\r\n"+
		"Expect: 100-continue\r\nContent-Length: %d\r\n\r\n%s", credentials.Get("Authorization"), len(form), form))
	if got := within(t, c.hub.begun, "the hub never asked for the body"); got != "HTTP/1.1 100 Continue\r\n\r\n" {
		t.Fatalf("the hub wrote %q before the body was read", got)
	}
	if err := within(t, c.hub.ended, "the interim reply went on past its deadline"); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the interim reply ended with %v, want a passed deadline", err)
	}
	within(t, c.hub.closed, "the hub kept the connection")
	if w := connectorCall(h, "POST", "/mcp/token", form, credentials); w.Code != http.StatusOK {
		t.Errorf("a request that got no answer spent the refresh token: the next one got %d %s", w.Code, w.Body.String())
	}
}

// A reply's deadline does not count the time that the hub needed for it. A refresh that waited for a
// busy store has spent the old token, so a client that got no answer would use it again and lose the
// grant. /mcp/work stands in for slow work on a request without a body.
func TestConnectorSlowWorkIsStillAnswered(t *testing.T) {
	h, file := connectorSetup(t)
	consoleAccount(t, h, "Person", "member")
	shortWrites(h)
	reached, locked, release := make(chan struct{}, 4), make(chan struct{}), make(chan struct{})
	h.mux.HandleFunc("GET /mcp/work", func(w http.ResponseWriter, _ *http.Request) {
		reached <- struct{}{}
		<-release
		writeJSON(w, map[string]string{"refresh_token": "none"})
	})
	busy, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	busy.SetMaxOpenConns(1)
	finish := sync.OnceFunc(func() {
		_ = busy.Close() // ends its transaction
		close(release)
	})
	var answers sync.WaitGroup
	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		_, refresh, clientID, secret := connectorAccessToken(t, h, "Person")
		server := serveConnector(t, h, protocol)
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "resource": {connectorIssuer}}.Encode()
		body, upload := io.Pipe()
		go func() {
			_, _ = io.WriteString(upload, form[:1]) // returns once the hub has asked for the body
			reached <- struct{}{}
			<-locked
			_, _ = io.WriteString(upload, form[1:])
			_ = upload.Close()
		}()
		for _, r := range []*http.Request{
			requestTo(t, server, "POST", "/mcp/token", basicAuth(clientID, secret), body),
			requestTo(t, server, "GET", "/mcp/work", nil, nil),
		} {
			answers.Go(func() {
				response, err := server.Client().Do(r)
				if err != nil {
					t.Errorf("%s over %s got no answer: %v", r.URL.Path, protocol, err)
					return
				}
				defer func() { _ = response.Body.Close() }()
				var answer map[string]any
				if err := json.NewDecoder(response.Body).Decode(&answer); err != nil || response.StatusCode != http.StatusOK || answer["refresh_token"] == nil || response.Proto != protocol {
					t.Errorf("%s over %s got %d %v over %s, %v", r.URL.Path, protocol, response.StatusCode, answer, response.Proto, err)
				}
			})
		}
	}
	t.Cleanup(func() {
		finish()
		answers.Wait()
	})
	for range 4 {
		within(t, reached, "a request never reached the hub")
	}
	if _, err := busy.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	close(locked)
	// A deadline that started with a request or with the end of its body passes meanwhile.
	time.Sleep(shortWriteTime + 200*time.Millisecond)
	finish()
	answers.Wait()
}

// A body may take longer than the interim reply's deadline. The answer or the refusal that follows
// it is still sent over HTTP/1.1, and over HTTP/2 the stream is not reset while the body arrives.
func TestConnectorLateBodyStillGetsItsReply(t *testing.T) {
	h, _ := connectorSetup(t)
	client, secret := addConnectorClient(t, h, connectorCallback, "")
	shortWrites(h)
	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		server := serveConnector(t, h, protocol)
		for _, tc := range []struct {
			name, body string
			status     int
		}{
			{"answer", "token=unknown", http.StatusOK},
			{"refusal", strings.Repeat("x", 64<<10+1), http.StatusRequestEntityTooLarge},
		} {
			t.Run(protocol+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				body, upload := io.Pipe()
				go func() {
					// The client sends the first byte once the hub has asked for the body.
					_, _ = io.WriteString(upload, tc.body[:1])
					time.Sleep(shortWriteTime + 200*time.Millisecond)
					_, _ = io.WriteString(upload, tc.body[1:])
					_ = upload.Close()
				}()
				response, err := server.Client().Do(requestTo(t, server, "POST", "/mcp/revoke", basicAuth(client.ID, secret), body))
				if err != nil {
					t.Fatalf("no reply after a late body: %v", err)
				}
				defer func() { _ = response.Body.Close() }()
				if _, err := io.Copy(io.Discard, response.Body); err != nil || response.StatusCode != tc.status || response.Proto != protocol {
					t.Errorf("got %d over %s, %v; want %d", response.StatusCode, response.Proto, err, tc.status)
				}
			})
		}
	}
}

// On a healthy connection no write deadline runs while the hub works on a request, with or without a
// body, and the deadline of one reply does not reach the next request.
func TestConnectorWriteDeadlineCoversOnlyItsReply(t *testing.T) {
	h, _ := connectorSetup(t)
	shortWrites(h)
	c := dialConnector(t, serveConnector(t, h, "HTTP/1.1"))
	atWork := make(chan time.Time, 2)
	h.mux.HandleFunc("/mcp/work", func(w http.ResponseWriter, _ *http.Request) {
		atWork <- c.hub.running()
		writeJSON(w, map[string]any{})
	})
	for _, request := range []string{
		"GET /mcp/work HTTP/1.1\r\nHost: iris.example\r\n\r\n",
		"POST /mcp/work HTTP/1.1\r\nHost: iris.example\r\nContent-Length: 4\r\n\r\nbody",
	} {
		c.ask(t, http.StatusOK, request)
		if deadline := within(t, atWork, "the hub never worked on the request"); !deadline.IsZero() {
			t.Errorf("%.20q: a write deadline was running during the work", request)
		}
	}
	deadlines := c.hub.started()
	if len(deadlines) == 0 {
		t.Fatal("the hub sent two connector replies without a write deadline")
	}
	time.Sleep(time.Until(deadlines[len(deadlines)-1]) + 100*time.Millisecond)
	c.ask(t, http.StatusOK, "GET /v1/status HTTP/1.1\r\nHost: iris.example\r\n\r\n")
	c.ask(t, http.StatusOK, "GET /.well-known/oauth-protected-resource HTTP/1.1\r\nHost: iris.example\r\n\r\n")
}

// /mcp sets its own write deadlines: 31 seconds from the request, then 32 seconds from its body. The
// largest answer goes out under the second one and starts none of its own.
func TestConnectorMCPKeepsItsOwnWriteDeadlines(t *testing.T) {
	h, _ := connectorSetup(t)
	consoleAccount(t, h, "Person", "member")
	access, _, _, _ := connectorAccessToken(t, h, "Person")
	h.mcpEndpoint = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), connectorResponseLimit))
	})
	c := dialConnector(t, serveConnector(t, h, "HTTP/1.1"))
	body := mcpRequest("initialize", 1, nil)
	before := time.Now()
	reply := c.ask(t, http.StatusOK, fmt.Sprintf("POST /mcp HTTP/1.1\r\nHost: iris.example\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", access, len(body), body))
	after := time.Now()
	if len(reply) != connectorResponseLimit {
		t.Errorf("the largest answer arrived with %d of its %d bytes", len(reply), connectorResponseLimit)
	}
	want := []time.Duration{31 * time.Second, 32 * time.Second}
	deadlines := c.hub.started()
	if len(deadlines) != len(want) {
		t.Fatalf("the hub started %d write deadlines for one /mcp request, want %d", len(deadlines), len(want))
	}
	for i, deadline := range deadlines {
		if deadline.Before(before.Add(want[i])) || deadline.After(after.Add(want[i])) {
			t.Errorf("write deadline %d is %v after the request was sent, want %v", i+1, deadline.Sub(before), want[i])
		}
	}
}
