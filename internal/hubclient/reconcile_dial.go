package hubclient

import (
	"context"
	"net"
	"time"
)

// net/http detaches a dial from request cancellation but keeps context values.
// Carry the traced reconcile context so both dials respect its shorter budget.
type reconcileContext struct{}

type dialFunc func(context.Context, string, string) (net.Conn, error)

// A timer or a completed dial can win the select alongside cancellation.
// Once received, the socket is ours to close before returning an error.
func checkReconcileDial(transport, request context.Context, conn net.Conn) error {
	err := transport.Err()
	if err == nil {
		err = request.Err()
	}
	if err != nil && conn != nil {
		_ = conn.Close()
	}
	return err
}

// reconcileDial races only DNS and TCP, using the same address net/http chose
// (possibly a proxy). Only one connection reaches the transport, which handles
// any proxy handshake, TLS and the HTTP request as usual.
func reconcileDial(primary, backup dialFunc, delay time.Duration) dialFunc {
	return func(transport context.Context, network, addr string) (net.Conn, error) {
		request, ok := transport.Value(reconcileContext{}).(context.Context)
		if !ok {
			return primary(transport, network, addr)
		}
		if err := checkReconcileDial(transport, request, nil); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithCancel(request)
		defer cancel()
		type result struct {
			conn    net.Conn
			err     error
			primary bool
		}
		// With no buffer, a late connection stays with its dialer until closed.
		results := make(chan result)
		start := func(dial dialFunc, first bool) {
			conn, err := dial(ctx, network, addr)
			select {
			case results <- result{conn, err, first}:
			case <-ctx.Done():
				if conn != nil {
					_ = conn.Close()
				}
			}
		}
		go start(primary, true)
		var retry <-chan time.Time
		if end, ok := ctx.Deadline(); !ok || time.Until(end) > delay {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			retry = timer.C
		}
		pending := 1
		var failure error
		for {
			var r result
			var launchBackup bool
			select {
			case <-transport.Done():
			case <-ctx.Done():
			case <-retry:
				launchBackup = true
			case r = <-results:
			}
			if err := checkReconcileDial(transport, request, r.conn); err != nil {
				return nil, err
			}
			if launchBackup {
				pending++
				go start(backup, false)
				continue
			}
			if r.err == nil {
				return r.conn, nil
			}
			if r.primary {
				failure = r.err
			}
			pending--
			if pending == 0 {
				return nil, failure
			}
		}
	}
}
