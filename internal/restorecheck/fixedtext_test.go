package restorecheck

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// The report never repeats what the hub sent: an unexpected status is its code
// with Go's own phrase, and a body that fails to read, here on a malformed
// trailer that net/http quotes, is fixed transport text.
func TestCallReportsOnlyFixedText(t *testing.T) {
	for name, tc := range map[string]struct{ response, want string }{
		"reason phrase": {"HTTP/1.1 500 see http://user:s3cret@elsewhere.example/\x01\r\nContent-Length: 0\r\n\r\n", "POST /v1/sessions: 500 Internal Server Error"},
		"trailer":       {"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: Location\r\n\r\n2\r\n{}\r\n0\r\nLocation: http://user:s3cret@elsewhere.example/\x01\r\n\r\n", "hub unreachable, or its answer was not valid HTTP"},
	} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			// Reading the whole request first means closing sends no reset.
			req, _ := http.ReadRequest(bufio.NewReader(conn))
			if req != nil {
				_ = req.Body.Close()
			}
			_, _ = conn.Write([]byte(tc.response))
		}()
		var out map[string]any
		err = call(context.Background(), "http://"+ln.Addr().String(), "t", "POST", "/v1/sessions", http.StatusOK, map[string]string{}, &out)
		var transport *hubclient.TransportError
		if err == nil || err.Error() != tc.want || strings.Contains(err.Error(), "s3cret") || (name == "trailer") != errors.As(err, &transport) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
