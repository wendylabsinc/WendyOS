package ros2inspection

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

var (
	ErrHostNotAcknowledged = errors.New("agent did not acknowledge host inspection")
	ErrInvalidLidarSummary = errors.New("agent returned an invalid LiDAR summary")
)

// ScopeAcknowledged permits legacy app inspection. Host inspection requires
// exactly one explicit acknowledgement to prevent silent fallback to an app.
func ScopeAcknowledged(headers metadata.MD, scope string) bool {
	if scope == AppScope {
		return true
	}
	scopes := headers.Get(ScopeMetadata)
	return scope == HostScope && len(scopes) == 1 && scopes[0] == HostScope
}

// LidarStream is the portion of EchoTopic used by the summary protocol.
type LidarStream interface {
	Header() (metadata.MD, error)
	Recv() (*pb.ROS2Message, error)
}

// OpenLidar starts a bounded summary request. Callers own the observation
// deadline and must cancel ctx when they finish reading, including early exits.
func OpenLidar(ctx context.Context, client pb.ROS2ServiceClient, scope string, domain *int32, opts LidarOptions) (LidarStream, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if scope != HostScope && scope != AppScope {
		return nil, errors.New("scope must be app or host")
	}
	if scope == HostScope && domain == nil {
		return nil, errors.New("host inspection requires an explicit domain")
	}
	if domain != nil {
		if err := (HostOptions{DomainID: int(*domain)}).Validate(); err != nil {
			return nil, err
		}
	}
	encoded, err := json.Marshal(opts)
	if err != nil {
		return nil, err
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set(ScopeMetadata, scope)
	md.Set(LidarMetadata, LidarVersion)
	md.Set(LidarOptionsMetadata, string(encoded))
	return client.EchoTopic(metadata.NewOutgoingContext(ctx, md), &pb.EchoROS2TopicRequest{
		Topic: opts.Topic, Count: int32(opts.Count), DomainId: domain,
	}, grpc.MaxCallRecvMsgSize(LidarMaxSummaryBytes+1024))
}

// LidarAcknowledgementError retains a receive limit error if an unacknowledged
// agent tried to send raw data larger than the summary transport permits.
type LidarAcknowledgementError struct{ Cause error }

func (*LidarAcknowledgementError) Error() string {
	return "agent did not acknowledge LiDAR sampling; update the device agent"
}
func (e *LidarAcknowledgementError) Unwrap() error { return e.Cause }

// LidarReader checks each summary against the original request.
type LidarReader struct {
	stream    LidarStream
	opts      LidarOptions
	remaining int
}

// NewLidarReader verifies both acknowledgements before exposing any data.
func NewLidarReader(stream LidarStream, scope string, opts LidarOptions) (*LidarReader, error) {
	headers, err := stream.Header()
	if err != nil {
		return nil, err
	}
	if versions := headers.Get(LidarMetadata); len(versions) != 1 || versions[0] != LidarVersion {
		// A failed RPC can have empty headers. Surface its terminal status and
		// discard any unacknowledged message, even if it looks like a summary.
		_, err := stream.Recv()
		switch {
		case err == nil || err == io.EOF:
			return nil, &LidarAcknowledgementError{}
		case status.Code(err) == codes.ResourceExhausted:
			return nil, &LidarAcknowledgementError{Cause: err}
		default:
			return nil, err
		}
	}
	if !ScopeAcknowledged(headers, scope) {
		return nil, ErrHostNotAcknowledged
	}
	return &LidarReader{stream: stream, opts: opts, remaining: opts.Count}, nil
}

// LidarSample retains the original JSON for lossless output alongside its
// decoded fields for consumers that combine summaries into a larger result.
type LidarSample struct {
	Payload string
	Fields  map[string]any
}

// Next returns io.EOF after the requested count or once the stream ends.
// A malformed summary terminates the reader without exposing its contents.
func (r *LidarReader) Next() (LidarSample, error) {
	if r.remaining <= 0 {
		return LidarSample{}, io.EOF
	}
	msg, err := r.stream.Recv()
	if err != nil {
		r.remaining = 0
		return LidarSample{}, err
	}
	payload := msg.GetYaml()
	// Preserve integer timestamps and require the exact schema version.
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.UseNumber()
	var fields map[string]any
	if len(payload) > LidarMaxSummaryBytes || decoder.Decode(&fields) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		fields["schema_version"] != json.Number("1") || fields["topic"] != r.opts.Topic || fields["message_type"] != r.opts.MessageType ||
		(fields["status"] != "observed" && fields["status"] != "unknown") {
		r.remaining = 0
		return LidarSample{}, ErrInvalidLidarSummary
	}
	r.remaining--
	return LidarSample{Payload: payload, Fields: fields}, nil
}
