package fleet

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	invite "github.com/wendylabsinc/wendy/go/proto/gen/cloudinvitepb"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type inboxTestConn struct {
	grpc.ClientConnInterface
	stream *inboxTestStream
	calls  int
}

func (c *inboxTestConn) NewStream(ctx context.Context, _ *grpc.StreamDesc, method string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	c.calls++
	if method != pb.NotificationService_ListNotifications_FullMethodName {
		return nil, errors.New("wrong RPC")
	}
	return c.stream, nil
}

type inboxTestStream struct {
	grpc.ClientStream
	rows    []*pb.Notification
	err     error
	request *pb.ListNotificationsRequest
}

func (s *inboxTestStream) SendMsg(m any) error {
	s.request = m.(*pb.ListNotificationsRequest)
	return nil
}
func (s *inboxTestStream) CloseSend() error { return nil }
func (s *inboxTestStream) RecvMsg(m any) error {
	if len(s.rows) == 0 {
		if s.err != nil {
			return s.err
		}
		return io.EOF
	}
	m.(*pb.ListNotificationsResponse).Notification = s.rows[0]
	s.rows = s.rows[1:]
	return nil
}
func TestDesktopInboxReadOnlyScopeAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []*pb.Notification
		err  error
		want int
		fail bool
	}{
		{name: "empty"},
		{name: "inbox", rows: []*pb.Notification{{OrganizationId: "org", Title: "Thermal camera above 30°C"}}, want: 1},
		{name: "deleted", rows: []*pb.Notification{{OrganizationId: "org", DeletedAt: timestamppb.Now()}}},
		{name: "wrong organization", rows: []*pb.Notification{{OrganizationId: "other"}}, fail: true},
		{name: "partial stream failure", rows: []*pb.Notification{{OrganizationId: "org"}}, err: errors.New("offline"), fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := &inboxTestStream{rows: tc.rows, err: tc.err}
			conn := &inboxTestConn{stream: stream}
			rows, err := readInbox(context.Background(), conn, "org")
			if (err != nil) != tc.fail || len(rows) != tc.want {
				t.Fatalf("rows=%d err=%v", len(rows), err)
			}
			r := stream.request
			if r.GetOrganizationId() != "org" || r.GetUserId() != "" || r.GetLimit() != 100 || r.GetIncludeDeleted() {
				t.Fatalf("incorrect request: %v", r)
			}
		})
	}
}
func TestDesktopInboxCancellationAndMissingTenant(t *testing.T) {
	conn := &inboxTestConn{}
	if _, err := readInbox(context.Background(), conn, ""); err == nil {
		t.Fatal("accepted empty tenant")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readInbox(ctx, conn, "org"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if conn.calls != 0 {
		t.Fatal("request issued")
	}
}

func TestScopeMismatchFailsBeforeCloudWrite(t *testing.T) {
	var connections, writes int
	session := &Session{
		Tenant: "other",
		WithCloud: func(ctx context.Context, call func(context.Context, grpc.ClientConnInterface) error) error {
			connections++
			return call(ctx, nil)
		},
		Invoke: func(_ context.Context, _ grpc.ClientConnInterface, method string, req, _ proto.Message) error {
			writes++
			if method != pb.OrganizationService_RemoveMember_FullMethodName || !proto.Equal(req, &pb.RemoveMemberRequest{OrganizationId: "org", UserId: "user"}) {
				t.Fatalf("unexpected write %s %v", method, req)
			}
			return nil
		},
	}
	c := Client{Resolve: func(account, org string) (*Session, error) { return session, nil }}
	if err := c.RemoveMember(t.Context(), "selected", "org", "user"); err == nil || connections != 0 || writes != 0 {
		t.Fatalf("cross-tenant write: connections=%d writes=%d err=%v", connections, writes, err)
	}
	session.Tenant = "org"
	if err := c.RemoveMember(t.Context(), "selected", "org", "user"); err != nil || connections != 1 || writes != 1 {
		t.Fatalf("matching tenant: connections=%d writes=%d err=%v", connections, writes, err)
	}
}

type revokeConn struct {
	grpc.ClientConnInterface
	calls int
}

func (c *revokeConn) Invoke(_ context.Context, method string, req, _ any, _ ...grpc.CallOption) error {
	c.calls++
	want := &invite.RevokeOrganizationInviteRequest{OrganizationId: "org", Id: "invite"}
	if method != invite.OrganizationInviteService_RevokeOrganizationInvite_FullMethodName || !proto.Equal(req.(proto.Message), want) {
		return errors.New("unexpected revoke RPC")
	}
	return nil
}

func TestRevokeInviteNeedsConnectionButNoSigner(t *testing.T) {
	conn := &revokeConn{}
	session := &Session{Tenant: "org", Dashboard: "https://example.org"}
	c := Client{Resolve: func(account, org string) (*Session, error) { return session, nil }}
	if err := c.RevokeInvite(t.Context(), "selected", "org", "invite"); err == nil {
		t.Fatal("accepted missing connection")
	}
	session.WithCloud = func(ctx context.Context, call func(context.Context, grpc.ClientConnInterface) error) error {
		return call(ctx, conn)
	}
	if err := c.RevokeInvite(t.Context(), "selected", "other", "invite"); err == nil || conn.calls != 0 {
		t.Fatalf("cross-tenant revoke: calls=%d err=%v", conn.calls, err)
	}
	if err := c.RevokeInvite(t.Context(), "selected", "org", "invite"); err != nil || conn.calls != 1 {
		t.Fatalf("revoke: calls=%d err=%v", conn.calls, err)
	}
	if _, err := c.CreateInvite(t.Context(), "selected", "org", "member", time.Now().Add(time.Hour).Unix()); err == nil || conn.calls != 1 {
		t.Fatalf("unsigned create: calls=%d err=%v", conn.calls, err)
	}
}

func TestReadOnlyInboxNeedsNoWriterOrInventory(t *testing.T) {
	c := Client{Resolve: func(account, org string) (*Session, error) {
		return &Session{Tenant: "selected", WithCloud: func(ctx context.Context, call func(context.Context, grpc.ClientConnInterface) error) error {
			return context.Canceled
		}}, nil
	}}
	if _, err := c.Inbox(t.Context(), "account"); !errors.Is(err, context.Canceled) {
		t.Fatalf("missing reader result: %v", err)
	}
}
