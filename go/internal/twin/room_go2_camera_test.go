package twin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

type previewRobotConn struct {
	grpc.ClientConnInterface
	scenario string
	t        *testing.T
}

func (c previewRobotConn) Invoke(_ context.Context, method string, _ any, out any, _ ...grpc.CallOption) error {
	if method != pb.WendyUnitreeService_ListUnitreePairings_FullMethodName {
		c.t.Fatalf("unexpected RPC: %s", method)
	}
	if c.scenario != "unpaired" {
		r := out.(*pb.ListUnitreePairingsResponse)
		r.Robots = []*pb.UnitreeRobot{{Serial: "GO2ONE", Name: "Dog", Paired: true, Connected: true}}
		if c.scenario == "ambiguous" {
			r.Robots = append(r.Robots, &pb.UnitreeRobot{Serial: "GO2TWO", Paired: true, Connected: true})
		}
	}
	return nil
}

func (c previewRobotConn) NewStream(ctx context.Context, _ *grpc.StreamDesc, method string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	if method != pb.WendyUnitreeRobotService_Stream_FullMethodName || c.scenario == "ambiguous" || c.scenario == "unpaired" {
		c.t.Fatalf("unexpected stream: %s", method)
	}
	return &previewRobotStream{conn: c, ctx: ctx}, nil
}

type previewRobotStream struct {
	grpc.ClientStream
	conn      previewRobotConn
	ctx       context.Context
	delivered bool
}

func (s *previewRobotStream) Context() context.Context { return s.ctx }
func (*previewRobotStream) CloseSend() error           { return nil }
func (s *previewRobotStream) SendMsg(msg any) error {
	q := msg.(*pb.UnitreeStreamRequest)
	if q.Serial != "GO2ONE" || !q.Video || len(q.Topics) > 0 {
		s.conn.t.Fatal("stream is not video-only", q)
	}
	return nil
}
func (s *previewRobotStream) RecvMsg(msg any) error {
	if s.delivered {
		return io.EOF
	}
	s.delivered = true
	at := time.Now()
	frame := &pb.UnitreeVideoFrame{Annexb: []byte{0, 0, 1, 0x65, 0x12}}
	switch s.conn.scenario {
	case "stale":
		at = at.Add(-5 * time.Second)
	case "future":
		at = at.Add(time.Second)
	case "non-keyframe":
		frame.Annexb[3] = 0x41
	}
	frame.ReceivedUnixNanos = at.UnixNano()
	msg.(*pb.UnitreeStreamMessage).Kind = &pb.UnitreeStreamMessage_Video{Video: frame}
	return nil
}

func TestRoomGo2CameraUsesPairedLiveKeyframeWithoutPose(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saved := room()
	saved.Model = []byte("PK\x03\x04model")
	saved, err = store.Put(saved)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"live", "unpaired", "ambiguous", "stale", "future", "non-keyframe", "bad-video"} {
		t.Run(mode, func(t *testing.T) {
			server := Server{Store: store, Conn: previewRobotConn{scenario: mode, t: t}}
			mux := http.NewServeMux()
			decode := func(context.Context, []byte) ([]byte, error) {
				if mode == "bad-video" {
					return nil, errors.New("bad video")
				}
				if mode != "live" {
					t.Fatal("unqualified video reached decoder")
				}
				return []byte{0xff, 0xd8, 0xff, 0xd9}, nil
			}
			mux.HandleFunc("GET /v1/rooms/{id}/go2/camera", server.roomGo2Camera(decode))
			out := httptest.NewRecorder()
			mux.ServeHTTP(out, httptest.NewRequest("GET", "/v1/rooms/"+saved.Site.ID+"/go2/camera", nil))
			var result roomGo2CameraPreview
			if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil || out.Code != 200 || result.Source != "physical" {
				t.Fatal(result, err)
			}
			if mode == "live" {
				if result.Status != "observing" || result.Serial != "GO2ONE" || result.Preview != "data:image/jpeg;base64,/9j/2Q==" || result.Expires-result.Observed != 4 {
					t.Fatal(result)
				}
			} else if result.Status != "unavailable" || result.Preview != "" || result.Reason == "" || result.Expires != 0 {
				t.Fatal(result)
			}
		})
	}
}
