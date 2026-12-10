package hub

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// SetUI supplies the embedded static handler. The frontend package owns its files.
func (h *Hub) SetUI(handler http.Handler) { h.ui = handler }

func secret() string {
	var b [32]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func loopback(r *http.Request) bool {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	return net.ParseIP(remote).IsLoopback() && net.ParseIP(host).IsLoopback()
}

// The signed OAuth consent link budgets for this origin plus the MCP path.
const maxPublicURLBytes = 1024

// SetPublicURL opts into a trusted loopback TLS reverse proxy. Configure before serving.
func (h *Hub) SetPublicURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return errors.New("public URL must be an https origin without credentials, query or fragment")
	}
	u.Host = strings.TrimSuffix(strings.ToLower(u.Host), ":443")
	if max(len(raw), len("https://")+len(u.Host)) > maxPublicURLBytes {
		return fmt.Errorf("public URL must be at most %d bytes", maxPublicURLBytes)
	}
	h.publicURL = u
	h.hosts[u.Host] = true
	return nil
}

func (h *Hub) loginAllowed(r *http.Request) bool {
	if h.publicURL == nil {
		return loopback(r)
	}
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && net.ParseIP(remote).IsLoopback() && r.Host == h.publicURL.Host && r.Header.Get("X-Forwarded-Proto") == "https"
}
