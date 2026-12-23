package perception_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	systempb "github.com/wendylabsinc/wendy/go/proto/gen/systempb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type notificationCloud struct {
	calls chan *cloudpb.CreateNotificationV2Request
	code  codes.Code
}

func (c *notificationCloud) CreateNotificationV2(_ context.Context, r *cloudpb.CreateNotificationV2Request) (*cloudpb.CreateNotificationV2Response, error) {
	c.calls <- r
	if c.code != codes.OK {
		return nil, status.Error(c.code, "test response")
	}
	return &cloudpb.CreateNotificationV2Response{NotificationId: r.NotificationId}, nil
}

// Exercise the real app-facing validation and attribution without contacting
// Cloud or any recipient. This catches client/server contract mismatches.
func TestNotificationSenderUsesEntitledServiceContract(t *testing.T) {
	for _, tc := range []struct {
		code    codes.Code
		outcome string
		retry   bool
	}{{codes.OK, "accepted", false}, {codes.AlreadyExists, "unconfirmed", false}, {codes.PermissionDenied, "rejected", false}, {codes.Unavailable, "", true}} {
		t.Run(tc.code.String(), func(t *testing.T) {
			dir, err := os.MkdirTemp("", "notify-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			path := filepath.Join(dir, "s.sock")
			listener, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			cloud := &notificationCloud{calls: make(chan *cloudpb.CreateNotificationV2Request, 1), code: tc.code}
			server := grpc.NewServer()
			systempb.RegisterNotificationServiceServer(server, services.NewSystemNotificationService("dev.wendy.perception-test", cloud))
			defer server.Stop()
			go func() { _ = server.Serve(listener) }()
			n := perception.Notification{ID: uuid.NewString(), Title: "[Test] Cooling response missing", Body: "The expected response was not observed.", RuleID: "cooling", IncidentID: uuid.NewString(), Kind: "opened", Channel: perception.Channel{Origin: "simulated"}, UserIDs: []string{"test-user"}, At: time.Now()}
			outcome, err := (perception.SystemNotificationSender{Socket: path}).Send(context.Background(), n)
			if outcome != tc.outcome || (err != nil) != tc.retry {
				t.Fatalf("unexpected result %q %v", outcome, err)
			}
			select {
			case request := <-cloud.calls:
				if request.NotificationId != n.ID || request.GetAppId() != "dev.wendy.perception-test" || request.DeepLink != "wendy://live" || len(request.Audience.UserIds) != 1 || request.Metadata.Fields["origin"].GetStringValue() != "simulated" {
					t.Fatalf("lost recipient, identity or provenance: %+v", request)
				}
			default:
				t.Fatal("request rejected before reaching fake Cloud")
			}
		})
	}
}
