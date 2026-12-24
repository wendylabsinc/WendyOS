package agentroute

import (
	"context"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

const (
	RestartBudget      = time.Minute
	RestartProbeBudget = 15 * time.Second
)

// AfterRestart waits for shutdown before redialling the selected identity.
// A lazy channel alone is not evidence of recovery. Give the probe enough
// time for authorization, relay admission and the verified TLS handshake.
func AfterRestart(ctx context.Context, budget, probeTimeout, delay time.Duration, dial func(context.Context) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attempt, done := context.WithTimeout(ctx, probeTimeout)
		conn, err := dial(attempt)
		if err == nil {
			e := Probe(attempt, conn)
			if e == nil && attempt.Err() == nil {
				done()
				return conn, nil
			}
		}
		done()
		if conn != nil {
			conn.Close()
		}
	}
}
