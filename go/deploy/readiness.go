// Package deploy manages deployment lifecycle operations for callers that own
// target selection, authentication, progress presentation and cancellation.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Probe creates one TCP or HTTP HEAD attempt using the supplied dialer. Call
// cleanup when finished. An HTTP error status still proves the app responded.
func Probe(hostname string, port int, useHTTP bool, dialStream func(context.Context, string) (net.Conn, error)) (string, func(context.Context) error, func()) {
	addr := net.JoinHostPort(hostname, fmt.Sprintf("%d", port))
	dial := func(ctx context.Context, _, target string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return dialStream(ctx, target)
	}
	if !useHTTP {
		return addr, func(ctx context.Context) error {
			conn, err := dial(ctx, "tcp", addr)
			if err != nil {
				return err
			}
			return conn.Close()
		}, func() {}
	}

	transport := &http.Transport{
		Proxy:             nil,
		DialContext:       dial,
		DisableKeepAlives: true,
	}
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	return addr, func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, "http://"+addr, nil)
		if err != nil {
			return err
		}
		req.Close = true
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}, transport.CloseIdleConnections
}

var ErrTimeout = errors.New("readiness probe timed out")

// WaitReady tries immediately and then every half-second until success,
// cancellation or timeout. The attempt must respect context cancellation.
func WaitReady(ctx context.Context, timeout time.Duration, probe func(context.Context) error) error {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := probe(probeCtx); err == nil {
			return nil
		}
		select {
		case <-probeCtx.Done():
			if err := ctx.Err(); err != nil {
				return err
			}
			return ErrTimeout
		case <-ticker.C:
		}
	}
}
