package twinclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/twin"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type containerStub struct {
	pb.WendyContainerServiceClient
	open func(context.Context) (pb.WendyContainerService_StreamMCPClient, error)
}

func (s containerStub) StreamMCP(ctx context.Context, _ ...grpc.CallOption) (pb.WendyContainerService_StreamMCPClient, error) {
	return s.open(ctx)
}

type streamStub struct {
	pb.WendyContainerService_StreamMCPClient
	data    bytes.Buffer
	receive func([]byte) ([]byte, error)
}

func (s *streamStub) Send(chunk *pb.MCPChunk) error {
	if len(chunk.Data) > 32<<10 {
		return errors.New("unbounded chunk")
	}
	_, err := s.data.Write(chunk.Data)
	return err
}

func (s *streamStub) Recv() (*pb.MCPChunk, error) {
	if s.receive == nil {
		return nil, io.EOF
	}
	f := s.receive
	s.receive = nil
	b, err := f(s.data.Bytes())
	if err != nil {
		return nil, err
	}
	return &pb.MCPChunk{Data: b}, nil
}

func callArguments(t *testing.T, wire []byte, tool string) map[string]json.RawMessage {
	t.Helper()
	r, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(wire)))
	if err != nil {
		t.Fatal(err)
	}
	if r.URL.Path != "/mcp" || r.Method != "POST" || r.Header.Get("MCP-Protocol-Version") != "2025-11-25" {
		t.Fatal(r)
	}
	var call struct {
		Method string
		Params struct {
			Name      string
			Arguments map[string]json.RawMessage
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
		t.Fatal(err)
	}
	if call.Method != "tools/call" || call.Params.Name != tool {
		t.Fatal(call)
	}
	return call.Params.Arguments
}

func toolResponse(t *testing.T, code int, body string) []byte {
	t.Helper()
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": 1, "result": map[string]any{
			"_meta":   map[string]int{"httpStatus": code},
			"isError": code >= 300,
			"content": []map[string]string{{"type": "text", "text": body}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var wire bytes.Buffer
	if err := w.Result().Write(&wire); err != nil {
		t.Fatal(err)
	}
	return wire.Bytes()
}

func TestActionReceiptThroughEntitledStream(t *testing.T) {
	const sequence = "18446744073709551600"
	const received = "1765143748663102001"
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(t.Context(), metadata.Pairs("app-name", "other-app")))
	defer cancel()
	stream := &streamStub{receive: func(b []byte) ([]byte, error) {
		args := callArguments(t, b, "robot_session")
		if string(args["Sequence"]) != sequence || string(args["PreserveRoomAlignment"]) != "true" || string(args["NativeLens"]) != `{"MeasuredAt":`+received+`}` {
			t.Fatal(args)
		}
		return toolResponse(t, 409, "robot session expired"), nil
	}}
	client := containerStub{open: func(in context.Context) (pb.WendyContainerService_StreamMCPClient, error) {
		md, _ := metadata.FromOutgoingContext(in)
		if a := md.Get("app-name"); len(a) != 1 || a[0] != AppID {
			t.Fatal(a)
		}
		return stream, nil
	}}
	req := httptest.NewRequestWithContext(ctx, "POST", "http://twin/v1/robot", strings.NewReader(`{"Operation":"fuse","Sequence":`+sequence+`,"Fusion":{"raw":"`+strings.Repeat("x", 130<<10)+`"}}`))
	req.Header.Set("Wendy-Preserve-Room-Alignment", "true")
	req.Header.Set("Wendy-Localization-Result", "confirmed-frame")
	req.Header.Set("Wendy-Go2-Native-Lens", `{"MeasuredAt":`+received+`}`)
	resp, err := (Transport{Containers: client}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 409 || string(body) != "robot session expired" {
		t.Fatal(resp, string(body))
	}
}

type originalHTTP func(*http.Request) (*http.Response, error)

func (f originalHTTP) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestActionFallbackOnlyForMissingEntitlement(t *testing.T) {
	for _, test := range []struct {
		name     string
		err      error
		fallback bool
	}{
		{"explicit old app", status.Error(codes.NotFound, `container "dev.wendy.digital-twin" has no mcp entitlement`), true},
		{"app unavailable", status.Error(codes.NotFound, "container missing"), false},
		{"lost acknowledgement", io.ErrUnexpectedEOF, false},
		{"caller canceled", context.Canceled, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			const command = `{"action":"turn","serial":"robot-a","request_id":"same-command-1"}`
			opens, legacy := 0, 0
			c := containerStub{open: func(context.Context) (pb.WendyContainerService_StreamMCPClient, error) {
				opens++
				return &streamStub{receive: func([]byte) ([]byte, error) { return nil, test.err }}, nil
			}}
			req := httptest.NewRequest("POST", "http://device/v1/robot/command", strings.NewReader(command))
			transport := Transport{Containers: c, HTTP: originalHTTP(func(req *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(req.Body)
				if string(body) != command {
					t.Fatalf("changed fallback command %q", body)
				}
				legacy++
				return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
			})}
			_, err := transport.RoundTrip(req)
			if opens != 1 || (err == nil) != test.fallback || (legacy == 1) != test.fallback {
				t.Fatal(opens, legacy, err)
			}
		})
	}
}

func TestSensorReadsStayOffActionPort(t *testing.T) {
	for _, test := range []struct{ path, body string }{{"/v1/robot", `{"Operation":"video"}`}, {"/v1/robot", `{"Operation":"observe"}`}, {"/v1/robot/camera-target", `{"operation":"snapshot"}`}, {"/v1/rooms", `{}`}} {
		req := httptest.NewRequest("POST", test.path, strings.NewReader(test.body))
		c := containerStub{open: func(context.Context) (pb.WendyContainerService_StreamMCPClient, error) {
			t.Fatal(test.path)
			return nil, nil
		}}
		hit := false
		_, err := (Transport{Containers: c, HTTP: originalHTTP(func(*http.Request) (*http.Response, error) {
			hit = true
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})}).RoundTrip(req)
		if err != nil || !hit {
			t.Fatal(test.path, err)
		}
	}
}

func TestRoomScopedActionRoutes(t *testing.T) {
	const room = "175d3276-9ef3-423d-90f2-4c4677ce5223"
	const seq = "18446744073709551600"
	store, err := twin.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server := (&twin.Server{Store: store}).ActionMCPHandler()
	for _, tc := range []struct {
		route, tool, args string
		status            int
		want              string
	}{
		{"control", "room_go2_control", `{"action":"stop","sequence":` + seq + `}`, 200, `{"status":"blocked","terminal":true,"reason":"Controller session expired. Select Go2 again."}`},
		{"registration", "room_go2_registration", `{"serial":"go2","frame":"room/1","room_sha256":"stale","odometry_sample_id":"` + seq + `","x_m":1.25,"y_m":-1.25,"heading_rad":0}`, 409, `{"reason":"The saved scan has changed.","status":"unavailable"}`},
	} {
		t.Run(tc.route, func(t *testing.T) {
			client := containerStub{open: func(context.Context) (pb.WendyContainerService_StreamMCPClient, error) {
				return &streamStub{receive: func(wire []byte) ([]byte, error) {
					args := callArguments(t, wire, tc.tool)
					if string(args["room_id"]) != `"`+room+`"` {
						t.Fatal(args)
					}
					if tc.route == "control" && string(args["sequence"]) != seq || tc.route == "registration" && string(args["odometry_sample_id"]) != `"`+seq+`"` {
						t.Fatal(args)
					}
					req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(wire)))
					if err != nil {
						return nil, err
					}
					w := httptest.NewRecorder()
					server.ServeHTTP(w, req)
					var out bytes.Buffer
					err = w.Result().Write(&out)
					return out.Bytes(), err
				}}, nil
			}}
			req := httptest.NewRequest("POST", "/v1/rooms/"+room+"/go2/"+tc.route, strings.NewReader(tc.args))
			resp, err := (Transport{Containers: client}).RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != tc.status || strings.TrimSpace(string(got)) != tc.want {
				t.Fatal(resp, string(got), err)
			}
		})
	}
}

func TestStructuredActionResultThroughHTTPAdapter(t *testing.T) {
	const number = "18446744073709551600"
	for _, test := range []struct {
		name       string
		structured string
		status     int
		want       string
		code       string
	}{
		{"exact sequence", `{"ok":true,"result":{"sequence":` + number + `}}`, 200, `{"sequence":` + number + `}`, ""},
		{"no content", `{"ok":true,"result":null}`, 204, "", ""},
		{"typed failure", `{"ok":false,"error":{"code":"robot_busy","message":"Robot is controlled by another session."}}`, 409, "Robot is controlled by another session.", "robot_busy"},
		{"structured refusal", `{"ok":false,"error":{"code":"conflict","message":"The scan changed."},"result":{"status":"unavailable","reason":"The scan changed."}}`, 409, `{"status":"unavailable","reason":"The scan changed."}`, "conflict"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// A new client uses structured content even when the text fallback differs.
			reply := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"_meta":{"httpStatus":%d},"isError":%t,"structuredContent":%s,"content":[{"type":"text","text":"old representation"}]}}`, test.status, test.status >= 300, test.structured)
			response, err := actionResult([]byte(reply))
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(response.Body)
			if err != nil || string(data) != test.want || response.Header.Get("Wendy-Action-Error-Code") != test.code {
				t.Fatalf("status %d, headers %v, body %s, error %v", response.StatusCode, response.Header, data, err)
			}
		})
	}
}

func TestMalformedStructuredReplyDoesNotFallBackToText(t *testing.T) {
	for _, structured := range []string{`null`, `{}`, `{"ok":true}`, `{"ok":true,"result":{},"error":{"code":"bad","message":"bad"}}`, `{"ok":false,"error":{"code":"bad","message":"bad"}}`} {
		reply := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"_meta":{"httpStatus":200},"structuredContent":%s,"content":[{"type":"text","text":"success"}]}}`, structured)
		if _, err := actionResult([]byte(reply)); err == nil {
			t.Fatal("accepted", structured)
		}
	}
}
