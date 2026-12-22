// Package hardware provides device operations on caller-owned Wendy clients.
package hardware

import (
	"context"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Capabilities returns all hardware when category is empty.
func Capabilities(ctx context.Context, client pb.WendyAgentServiceClient, category string) ([]*pb.ListHardwareCapabilitiesResponse_HardwareCapability, error) {
	req := &pb.ListHardwareCapabilitiesRequest{}
	if category != "" {
		req.CategoryFilter = &category
	}
	result, err := client.ListHardwareCapabilities(ctx, req)
	if err != nil {
		return nil, err
	}
	return result.GetCapabilities(), nil
}
