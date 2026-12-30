package camera

import (
	"context"
	"errors"
	"slices"
	"testing"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type inventoryStub struct {
	pb.WendyVideoServiceClient
	rows             []*pb.VideoDevice
	lists, refreshes int
	include          bool
	refreshErr       error
}

func (c *inventoryStub) ListVideoDevices(_ context.Context, req *pb.ListVideoDevicesRequest, _ ...grpc.CallOption) (*pb.ListVideoDevicesResponse, error) {
	c.lists++
	c.include = req.GetIncludeUnpaired()
	// Simulate an older agent ignoring IncludeUnpaired.
	return &pb.ListVideoDevicesResponse{Devices: c.rows}, nil
}

func (c *inventoryStub) RefreshCameras(context.Context, *pb.RefreshCamerasRequest, ...grpc.CallOption) (*pb.RefreshCamerasResponse, error) {
	c.refreshes++
	return &pb.RefreshCamerasResponse{Devices: c.rows}, c.refreshErr
}

func TestListCameraVisibility(t *testing.T) {
	rows := []*pb.VideoDevice{
		{Id: 8, Transport: pb.VideoTransport_VIDEO_TRANSPORT_IP},
		{Id: 0},
		{Id: 7, Transport: pb.VideoTransport_VIDEO_TRANSPORT_IP, HasCredentials: true},
	}
	for _, opts := range []ListOptions{{}, {Refresh: true}, {IncludeUnpaired: true}, {Refresh: true, IncludeUnpaired: true}} {
		c := &inventoryStub{rows: slices.Clone(rows)}
		got, err := List(t.Context(), c, opts)
		want := rows[1:]
		if opts.IncludeUnpaired {
			want = rows
		}
		if err != nil || !slices.Equal(got, want) || !slices.Equal(c.rows, rows) {
			t.Fatalf("List(%+v) = %v, %v, inventory = %v", opts, got, err, c.rows)
		}
		if c.lists+c.refreshes != 1 || (c.refreshes == 1) != opts.Refresh || (!opts.Refresh && c.include != opts.IncludeUnpaired) {
			t.Fatalf("List(%+v) requests = %+v", opts, c)
		}
	}
}

func TestListCameraRefreshFallbackOnlyForPairing(t *testing.T) {
	c := &inventoryStub{refreshErr: status.Error(codes.Unimplemented, "legacy agent")}
	if _, err := List(t.Context(), c, ListOptions{Refresh: true}); err != c.refreshErr || c.lists != 0 {
		t.Fatalf("explicit refresh = %v, lists = %d", err, c.lists)
	}
	if _, err := DiscoverForPairing(t.Context(), c); err != nil || c.lists != 1 || !c.include {
		t.Fatalf("pairing fallback = %v, requests = %+v", err, c)
	}
	c.refreshErr = status.Error(codes.Unavailable, "offline")
	if _, err := DiscoverForPairing(t.Context(), c); err != c.refreshErr || c.lists != 1 {
		t.Fatalf("offline refresh = %v, lists = %d", err, c.lists)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := List(ctx, c, ListOptions{}); !errors.Is(err, context.Canceled) || c.lists != 1 {
		t.Fatalf("cancelled list = %v, lists = %d", err, c.lists)
	}
}
