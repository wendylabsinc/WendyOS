package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type lostJoinClient struct {
	agentpb.WendyAgentServiceClient
	calls int
}

func (c *lostJoinClient) ConnectToWiFi(context.Context, *agentpb.ConnectToWiFiRequest, ...grpc.CallOption) (*agentpb.ConnectToWiFiResponse, error) {
	c.calls++
	return nil, status.Error(codes.Unavailable, "lost reply")
}

func TestWiFiJoinValidationAndLostReply(t *testing.T) {
	client := &lostJoinClient{}
	srv := New(&config.Config{}, nil)
	srv.SetConn(&grpcclient.AgentConnection{AgentService: client})
	for _, tc := range []struct {
		ssid  string
		code  errorCode
		calls int
	}{
		{strings.Repeat("é", 17), errCodeInvalidArgument, 0},
		{"network", errCodeDeviceUnreachable, 1},
	} {
		result, err := srv.callTool(t.Context(), "wifi_connect", map[string]any{"ssid": tc.ssid})
		if err != nil {
			t.Fatal(err)
		}
		fields, _ := result.StructuredContent.(map[string]any)
		if !result.IsError || fields["error_code"] != string(tc.code) || fields["retryable"] != false || client.calls != tc.calls {
			t.Fatalf("calls=%d code=%v retryable=%v", client.calls, fields["error_code"], fields["retryable"])
		}
		if tc.calls == 1 {
			msg, _ := fields["message"].(string)
			if !strings.Contains(msg, "wifi_status") {
				t.Fatalf("missing readback guidance: %q", msg)
			}
		}
	}
}
