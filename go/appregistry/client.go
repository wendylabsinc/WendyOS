// Package appregistry creates and deletes Wendy Cloud apps. Preparing a plan
// reads the registry. Only Create and Delete commit a reviewed plan.
package appregistry

import (
	"context"
	"errors"

	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// Client uses an existing authenticated connection. Invoke signs and submits
// one mutation. Sign prepares a nested device statement for a delete batch.
// Both callbacks must use the same operator and organization as Conn.
type Client struct {
	OrganizationID string
	Conn           grpc.ClientConnInterface
	Invoke         func(context.Context, string, proto.Message, proto.Message) error
	Sign           func(context.Context, string, proto.Message) (*cloudpb.SignedRequest, error)
}

func (c Client) app(ctx context.Context, id string) (*cloudpb.App, error) {
	if c.OrganizationID == "" || id == "" || c.Conn == nil {
		return nil, errors.New("missing organization, app ID or Cloud connection")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return cloudpb.NewAppServiceClient(c.Conn).GetApp(ctx, &cloudpb.GetAppRequest{Id: id, OrganizationId: c.OrganizationID})
}

func (c Client) invoke(ctx context.Context, method string, req, resp proto.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.Invoke == nil {
		return errors.New("missing signed request handler")
	}
	return c.Invoke(ctx, method, req, resp)
}
