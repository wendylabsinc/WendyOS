package deploy_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/wendylabsinc/wendy/go/deploy"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

type uploadConnection struct{ closed int }

func (c *uploadConnection) Close() error { c.closed++; return nil }

func TestLayerUploadOwnership(t *testing.T) {
	dialErr := errors.New("dial failed")
	for _, tc := range []struct {
		name                   string
		attempts, last, closed int
		want                   error
	}{
		{"complete", 3, 2, 1, nil},
		{"exhausted", 3, 2, 1, io.ErrUnexpectedEOF},
		{"reconnect failed", 2, 1, 0, dialErr},
		{"in place repair", 3, 1, 0, nil},
		{"cancel before upload", 0, 0, 0, context.Canceled},
		{"cancel after push", 1, 0, 0, io.ErrUnexpectedEOF},
		{"cancel after reconnect", 2, 2, 1, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conns := []*uploadConnection{{}, {}, {}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.name == "cancel before upload" {
				cancel()
			}
			attempts := 0
			u := deploy.LayerUpload[*uploadConnection]{
				Push: func(_ context.Context, c *uploadConnection) ([]*pb.RunContainerLayerHeader, error) {
					attempts++
					if c.closed != 0 {
						t.Fatal("used a closed connection")
					}
					if tc.name == "cancel after push" {
						cancel()
					}
					if attempts == 3 && tc.want == nil {
						return []*pb.RunContainerLayerHeader{{}}, nil
					}
					return nil, io.ErrUnexpectedEOF
				},
				Retryable: func(_ *uploadConnection, err error) bool { return deploy.TransportDrop(err) },
				Reconnect: func(_ context.Context, c *uploadConnection, err error, attempt int) (*uploadConnection, error) {
					if !errors.Is(err, io.ErrUnexpectedEOF) || attempt != attempts+1 {
						t.Fatalf("attempt %d, cause %v", attempt, err)
					}
					if attempt == 3 {
						switch tc.name {
						case "reconnect failed":
							return nil, dialErr
						case "in place repair":
							return c, nil
						case "cancel after reconnect":
							cancel()
						}
					}
					return conns[attempt-1], nil
				},
			}
			got, headers, err := u.Upload(ctx, conns[0])
			if got != conns[tc.last] || !errors.Is(err, tc.want) || attempts != tc.attempts || (len(headers) == 1) != (tc.want == nil) {
				t.Fatalf("connection %p, attempts %d, headers %v, err %v", got, attempts, headers, err)
			}
			if conns[0].closed != 0 || conns[1].closed != tc.closed || conns[2].closed != 0 {
				t.Fatalf("close counts %d %d %d", conns[0].closed, conns[1].closed, conns[2].closed)
			}
		})
	}
}
