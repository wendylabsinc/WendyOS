package deviceclient

import (
	"context"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

// JobHost is a verified agent connection for jobops. Close it when all
// operations, including any active observations, have finished.
type JobHost struct {
	conn   *grpc.ClientConn
	target string
}

// JobHost dials the asset using the same mTLS and identity checks as Agent.
func (c *Client) JobHost(ctx context.Context, asset string) (*JobHost, error) {
	conn, err := c.Agent(ctx, asset)
	if err != nil {
		return nil, err
	}
	return &JobHost{conn: conn, target: asset}, nil
}

func (h *JobHost) Close() error { return h.conn.Close() }

func (h *JobHost) JobTransport() (agentpb.WendyShellServiceClient, string, bool) {
	if h == nil || h.conn == nil {
		return nil, "", false
	}
	return agentpb.NewWendyShellServiceClient(h.conn), h.target, true
}
