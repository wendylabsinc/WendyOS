package ros2inspection

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type lidarClientStub struct {
	pb.ROS2ServiceClient
	request  *pb.EchoROS2TopicRequest
	metadata metadata.MD
}

func (c *lidarClientStub) EchoTopic(ctx context.Context, req *pb.EchoROS2TopicRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.ROS2Message], error) {
	c.request = req
	c.metadata, _ = metadata.FromOutgoingContext(ctx)
	return &lidarStreamStub{}, nil
}

type lidarStreamStub struct {
	grpc.ServerStreamingClient[pb.ROS2Message]
	headers metadata.MD
	err     error
	calls   int
	payload string
}

func (s *lidarStreamStub) Header() (metadata.MD, error) { return s.headers, nil }
func (s *lidarStreamStub) Recv() (*pb.ROS2Message, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return &pb.ROS2Message{Yaml: s.payload}, nil
}

func TestLidarRequestMetadataAndScope(t *testing.T) {
	opts := DefaultLidarOptions()
	opts.Topic = "/cloud"
	c := &lidarClientStub{}
	ctx := metadata.AppendToOutgoingContext(context.Background(), "preserve", "value", LidarMetadata, "old", ScopeMetadata, AppScope)
	if _, err := OpenLidar(ctx, c, HostScope, nil, opts); err == nil || c.request != nil {
		t.Fatal("host request without domain reached the agent")
	}
	domain := int32(0)
	if _, err := OpenLidar(ctx, c, HostScope, &domain, opts); err != nil {
		t.Fatal(err)
	}
	if c.request.DomainId == nil || c.request.GetDomainId() != domain || c.request.GetTopic() != opts.Topic || int(c.request.Count) != opts.Count {
		t.Fatalf("request = %v", c.request)
	}
	encoded, _ := json.Marshal(opts)
	for key, want := range map[string]string{"preserve": "value", ScopeMetadata: HostScope, LidarMetadata: LidarVersion, LidarOptionsMetadata: string(encoded)} {
		if got := c.metadata.Get(key); len(got) != 1 || got[0] != want {
			t.Fatalf("%s = %v, want only %q", key, got, want)
		}
	}
}

const lidarPayload = `{"schema_version":1,"topic":"/cloud","message_type":"sensor_msgs/msg/PointCloud2","status":"observed"}`

func TestLidarHandshakeFailsClosed(t *testing.T) {
	opts := DefaultLidarOptions()
	opts.Topic = "/cloud"
	version := metadata.Pairs(LidarMetadata, LidarVersion)
	for _, tc := range []struct {
		name        string
		headers     metadata.MD
		failure     error
		wantCode    codes.Code
		hostFailure bool
	}{
		{"legacy", nil, nil, codes.Unknown, false},
		{"version conflict", metadata.Join(version, version), nil, codes.Unknown, false},
		{"unknown version", metadata.Pairs(LidarMetadata, "2"), io.EOF, codes.Unknown, false},
		{"oversized raw", nil, status.Error(codes.ResourceExhausted, "limit"), codes.ResourceExhausted, false},
		{"unavailable", nil, status.Error(codes.Unavailable, "retry"), codes.Unavailable, false},
		{"missing host", version, nil, codes.Unknown, true},
		{"wrong scope", metadata.Join(version, metadata.Pairs(ScopeMetadata, AppScope)), nil, codes.Unknown, true},
		{"duplicate scope", metadata.Join(version, metadata.Pairs(ScopeMetadata, HostScope, ScopeMetadata, HostScope)), nil, codes.Unknown, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := &lidarStreamStub{headers: tc.headers, err: tc.failure, payload: lidarPayload}
			reader, err := NewLidarReader(stream, HostScope, opts)
			if reader != nil || err == nil || status.Code(err) != tc.wantCode {
				t.Fatalf("reader=%v, error=%v", reader, err)
			}
			var ack *LidarAcknowledgementError
			if errors.As(err, &ack) != (!tc.hostFailure && tc.wantCode != codes.Unavailable) {
				t.Fatalf("ack error = %v", err)
			}
			if errors.Is(err, ErrHostNotAcknowledged) != tc.hostFailure || (tc.hostFailure && stream.calls != 0) {
				t.Fatalf("scope error=%v, reads=%d", err, stream.calls)
			}
		})
	}
}

func TestLidarSummaryLimitsAndIdentity(t *testing.T) {
	opts := DefaultLidarOptions()
	opts.Topic = "/cloud"
	atLimit := lidarPayload + strings.Repeat(" ", LidarMaxSummaryBytes-len(lidarPayload))
	for _, tc := range []struct {
		name, payload string
		valid         bool
	}{
		{"at limit", atLimit, true},
		{"above limit", atLimit + " ", false},
		{"unknown", strings.Replace(lidarPayload, "observed", "unknown", 1), true},
		{"status", strings.Replace(lidarPayload, "observed", "other", 1), false},
		{"schema", strings.Replace(lidarPayload, ":1", ":2", 1), false},
		{"fractional schema", strings.Replace(lidarPayload, ":1", ":1.00000000000000001", 1), false},
		{"wrong topic", strings.Replace(lidarPayload, "cloud", "other", 1), false},
		{"wrong type", strings.Replace(lidarPayload, "PointCloud2", "LaserScan", 1), false},
		{"malformed", lidarPayload + "{}", false},
		{"trailing null", lidarPayload + " null", false},
		{"trailing whitespace", lidarPayload + " \n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := &lidarStreamStub{headers: metadata.Pairs(LidarMetadata, LidarVersion), payload: tc.payload}
			reader, err := NewLidarReader(stream, AppScope, opts)
			if err != nil {
				t.Fatal(err)
			}
			sample, err := reader.Next()
			if tc.valid {
				if err != nil || sample.Payload != tc.payload || sample.Fields["topic"] != opts.Topic {
					t.Fatalf("changed or rejected summary: %v", err)
				}
			} else if !errors.Is(err, ErrInvalidLidarSummary) || sample.Payload != "" || sample.Fields != nil {
				t.Fatalf("invalid summary exposed: %v", err)
			}
			if _, err := reader.Next(); err != io.EOF || stream.calls != 1 {
				t.Fatalf("terminal read = %v, calls=%d", err, stream.calls)
			}
		})
	}
}
