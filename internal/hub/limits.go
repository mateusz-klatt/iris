package hub

import (
	"flag"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

// Limits are configured before serving. Zero selects the documented default.
type Limits struct{ TokenPerMinute, AddressPerMinute, WebSockets int }

func RateLimitFlags(flags *flag.FlagSet) *Limits {
	limits := &Limits{}
	flags.IntVar(&limits.TokenPerMinute, "token-rate", 6000, "requests per minute per bearer token")
	flags.IntVar(&limits.AddressPerMinute, "address-rate", 12000, "requests per minute in each of the anonymous, connector OAuth and computer enrollment buckets (forwarded headers ignored)")
	flags.IntVar(&limits.WebSockets, "token-websockets", 100, "concurrent WebSockets per bearer token")
	return limits
}
func (l Limits) Validate() error {
	if l.TokenPerMinute < 0 || l.AddressPerMinute < 0 || l.WebSockets < 0 {
		return fmt.Errorf("rate and WebSocket limits must not be negative")
	}
	return nil
}

type window struct {
	start time.Time
	count int
}

// allowRate counts one request against key's window. It returns 0 when the request is allowed,
// and otherwise the seconds to wait, which the caller answers in its own error shape.
// The windows have their own lock, held only here: other routes hold Hub.mu across store calls,
// and a quota check must not wait for them.
func (h *Hub) allowRate(key string, limit int) (retry int) {
	h.rateMu.Lock()
	defer h.rateMu.Unlock()
	now := h.now()
	bucket := h.rates[key]
	if !now.Before(bucket.start.Add(time.Minute)) {
		bucket = window{start: now}
	}
	// Bound credential cardinality. Anonymous, OAuth and enrollment traffic each use one fixed key.
	if bucket.count == 0 && len(h.rates) >= 10000 {
		for k, b := range h.rates {
			if !now.Before(b.start.Add(time.Minute)) {
				delete(h.rates, k)
			}
		}
		if len(h.rates) >= 10000 {
			return 60
		}
	}
	if bucket.count >= limit {
		return int(bucket.start.Add(time.Minute).Sub(now).Seconds()) + 1
	}
	bucket.count++
	h.rates[key] = bucket
	return 0
}

// rateLimitedError is the refusal of a request over its quota. Its answer carries Retry-After.
// Each call makes a new error, because writeError fills in its details.
func rateLimitedError() *store.Error {
	return &store.Error{Code: "rate_limited", Message: "request quota exceeded; retry later"}
}

func rateLimited(w http.ResponseWriter, retry int) {
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	writeError(w, rateLimitedError())
}
func (h *Hub) sharedRate(key string) int {
	limit := h.Limits.AddressPerMinute
	if limit == 0 {
		limit = 12000
	}
	return h.allowRate(key, limit)
}
func (h *Hub) tokenRate(p principal) int {
	limit := h.Limits.TokenPerMinute
	if limit == 0 {
		limit = 6000
	}
	return h.allowRate("token:"+p.digest, limit)
}
func (h *Hub) reserveSocket(w http.ResponseWriter, p principal) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	limit := h.Limits.WebSockets
	if limit == 0 {
		limit = 100
	}
	if h.socketCounts[p.digest] >= limit {
		rateLimited(w, 1)
		return false
	}
	h.socketCounts[p.digest]++
	return true
}
func (h *Hub) releaseSocket(p principal) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.socketCounts[p.digest]--
	if h.socketCounts[p.digest] == 0 {
		delete(h.socketCounts, p.digest)
	}
}
