package hubclient

import (
	"bytes"
	"io"
	"net/http"
	"time"
)

// A pooled connection to the hub can die without a word: the hub restarts, a laptop sleeps, a
// NAT forgets the flow. Go's default transport then keeps it, and the next call on it waits for
// the operating system to give up on TCP, which takes minutes. Every hub client therefore pings
// an HTTP/2 connection that has been quiet, drops one that does not answer, and closes idle
// connections soon, so the next call dials afresh.
//
// Pings exist only in HTTP/2, so only a TLS hub gets them. A plain-HTTP/1.1 path, such as a
// loopback hub or a proxy without h2, relies on the idle timeout and the caller's deadline. The
// watch socket is an HTTP/1.1 upgrade, kept alive by the hub's websocket pings, not by these.
var (
	// pingAfter is how long an HTTP/2 connection may receive nothing before it is pinged.
	pingAfter = 15 * time.Second
	// pingTimeout is how long a ping may go unanswered before the connection is closed.
	pingTimeout = 5 * time.Second
	// idleTimeout closes a pooled connection no call has used for that long.
	idleTimeout = 30 * time.Second
)

// newTransport is the transport every hub client uses. It keeps no HTTP/1.1 connection alive:
// Go reads an idle pooled connection in the background and logs any bytes that arrive there,
// such as a malformed trailer sent after a response, to stderr through the log package, where
// Iris cannot render them. Iris makes few hub calls, so a fresh connection each costs little.
// Protocol upgrades such as the watch socket are not affected.
func newTransport() *http.Transport {
	return &http.Transport{
		DisableKeepAlives:   true,
		Proxy:               http.ProxyFromEnvironment,
		ForceAttemptHTTP2:   true,
		IdleConnTimeout:     idleTimeout,
		TLSHandshakeTimeout: 10 * time.Second,
		HTTP2:               &http.HTTP2Config{SendPingTimeout: pingAfter, PingTimeout: pingTimeout},
	}
}

// IdleLogFilter is the standard logger's output in the iris process. net/http logs the bytes
// a peer sends on a connection with no request waiting for them, quoted, through the log
// package. That happens on an idle kept-alive connection, which hub clients never leave, and
// also in the moment between a fresh connection's reader starting and its first request
// being registered, which no transport setting closes. Those bytes can hold a header with a
// URL and its credentials, so the filter replaces such a line with fixed text. Other lines
// pass unchanged. It relies on Go's wording of that message; a Go release that rewords it
// would get past the filter.
type IdleLogFilter struct{ W io.Writer }

var unsolicited = []byte("Unsolicited response received on idle HTTP channel")

// Write keeps what the logger put before the message, its time stamp and prefix, and replaces
// the rest. log writes each message in a single call.
func (f IdleLogFilter) Write(p []byte) (int, error) {
	i := bytes.Index(p, unsolicited)
	if i < 0 {
		return f.W.Write(p)
	}
	_, err := f.W.Write(append(p[:i:i], "hub sent an unexpected response\n"...))
	return len(p), err
}

// defaultClient replaces http.DefaultClient for every Client without its own HTTP client:
// iris mcp, iris watch and doctor.
var defaultClient = &http.Client{Transport: newTransport()}

// HTTPClient is the shared client with that transport, for code that calls the hub without a
// Client, such as doctor's probes.
func HTTPClient() *http.Client { return defaultClient }
