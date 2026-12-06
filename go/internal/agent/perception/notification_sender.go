package perception

import (
	"context"
	"errors"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/systempb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// SystemNotificationSender uses only the app-specific entitled socket. The
// Agent supplies trusted app/device attribution and checks the audience.
type SystemNotificationSender struct{ Socket string }

func (s SystemNotificationSender) Send(ctx context.Context, n Notification) (string, error) {
	if s.Socket == "" {
		return "", errors.New("notification system socket unavailable")
	}
	conn, err := grpc.NewClient("unix://"+s.Socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	metadata, err := structpb.NewStruct(map[string]any{"rule_id": n.RuleID, "incident_id": n.IncidentID, "kind": n.Kind, "timeline_id": n.TimelineID, "origin": n.Channel.Origin, "event_at": n.At.Format(time.RFC3339Nano)})
	if err != nil {
		return "", err
	}
	severity := pb.NotificationSeverity_NOTIFICATION_SEVERITY_WARNING
	if n.Kind == "recovered" {
		severity = pb.NotificationSeverity_NOTIFICATION_SEVERITY_INFO
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	response, err := pb.NewNotificationServiceClient(conn).Send(ctx, &pb.SendRequest{NotificationId: n.ID, Title: n.Title, Body: n.Body, Severity: severity, DeepLink: "wendy://live", Audience: &pb.NotificationAudience{UserIds: n.UserIDs}, Metadata: metadata})
	if err != nil {
		switch status.Code(err) {
		case codes.AlreadyExists:
			return "unconfirmed", nil
		case codes.PermissionDenied, codes.Unauthenticated, codes.InvalidArgument, codes.FailedPrecondition:
			return "rejected", nil
		default:
			return "", err
		}
	}
	if response.GetNotificationId() != n.ID {
		return "", errors.New("notification acknowledgement ID mismatch")
	}
	return "accepted", nil
}
