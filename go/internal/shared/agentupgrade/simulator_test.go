package agentupgrade

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

type releaseTransport func(*http.Request) (*http.Response, error)

func (f releaseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type repairClient struct {
	agentpb.WendyAgentServiceClient
	stream  repairStream
	running *agentpb.GetAgentVersionResponse
	probes  int
}

func (c *repairClient) UpdateAgent(context.Context, ...grpc.CallOption) (agentpb.WendyAgentService_UpdateAgentClient, error) {
	return &c.stream, nil
}

func (c *repairClient) GetAgentVersion(context.Context, *agentpb.GetAgentVersionRequest, ...grpc.CallOption) (*agentpb.GetAgentVersionResponse, error) {
	c.probes++
	return c.running, nil
}

type repairStream struct {
	agentpb.WendyAgentService_UpdateAgentClient
	body      []byte
	digest    string
	signature []byte
}

func (s *repairStream) Send(req *agentpb.UpdateAgentRequest) error {
	s.body = append(s.body, req.GetChunk().GetData()...)
	if update := req.GetControl().GetUpdate(); update != nil {
		s.digest, s.signature = update.GetSha256(), update.GetSignature()
	}
	return nil
}

func (s *repairStream) CloseSend() error { return nil }
func (s *repairStream) Recv() (*agentpb.UpdateAgentResponse, error) {
	// The previous agent can restart before it acknowledges the upload.
	return nil, io.EOF
}

func TestSimulatorRepairUsesAnonymousFallbackAndVerifiesRestart(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "cli-only")
	t.Setenv("WENDY_AGENT_SIGNATURE_PATH", t.TempDir()) // would fail if read
	artifact := makeELFHeader(183)
	archive := makeAgentTarGz(t, "wendy-agent", artifact)
	digest := fmt.Sprintf("%x", sha256.Sum256(artifact))
	downloaded := false
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "" {
			t.Fatal("native repair inherited CLI credentials")
		}
		var body []byte
		code := http.StatusOK
		switch req.URL.Path {
		case "/repos/wendylabsinc/wendy-agent/releases/latest":
			body = []byte(`{"tag_name":"v1","assets":[{"name":"wendy-agent-linux-arm64-v1.tar.gz","browser_download_url":"https://example.invalid/artifact"}]}`)
		case "/artifact":
			body = archive
			downloaded = true
		default:
			code = http.StatusNotFound
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Header: make(http.Header)}, nil
	})
	old := new(repairClient)
	fresh := &repairClient{running: &agentpb.GetAgentVersionResponse{Version: "v1", BinarySha256: digest, Supervision: &agentpb.AgentSupervision{
		UpdateState: agentpb.AgentUpdateState_AGENT_UPDATE_STATE_APPROVED, UpdateSha256: digest,
	}}}
	next := &grpcclient.AgentConnection{SimulatorName: "robot", AgentService: fresh}
	checked := false
	got, version, err := InstallSimulatorAgent(t.Context(), managedvm.AgentRepair{
		Connection: &grpcclient.AgentConnection{SimulatorName: "robot", AgentService: old},
		Info:       &agentpb.GetAgentVersionResponse{CpuArchitecture: "arm64", Os: "wendyos"},
		CheckTarget: func() error {
			if !downloaded || len(old.stream.body) != 0 {
				t.Fatal("expected ownership check between download and upload")
			}
			checked = true
			return nil
		},
		Reconnect: func(context.Context) (*grpcclient.AgentConnection, error) { return next, nil },
	})
	if err != nil || version != "v1" || got != next || !checked || fresh.probes != 2 {
		t.Fatalf("repair version %q, err %v, checked %t, probes %d", version, err, checked, fresh.probes)
	}
	if old.stream.digest != digest || !bytes.Equal(old.stream.body, artifact) || len(old.stream.signature) != 0 {
		t.Fatal("uploaded payload, digest or signature did not match the resolved artifact")
	}
}

func TestSimulatorRepairAbortsBeforeUploadOnLostOwnershipOrCancellation(t *testing.T) {
	lost := errors.New("ownership changed")
	for _, want := range []error{lost, context.Canceled} {
		t.Run(want.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := new(repairClient)
			i := SimulatorInstaller{Resolve: func(context.Context, string, string, bool) ([]byte, string, string, error) {
				return makeELFHeader(183), "v1", "gcs", nil
			}}
			_, _, err := i.Install(ctx, managedvm.AgentRepair{
				Connection: &grpcclient.AgentConnection{SimulatorName: "robot", AgentService: client},
				Info:       &agentpb.GetAgentVersionResponse{CpuArchitecture: "arm64", Os: "wendyos"},
				CheckTarget: func() error {
					if want == lost {
						return lost
					}
					cancel()
					return nil
				},
				Reconnect: func(context.Context) (*grpcclient.AgentConnection, error) {
					t.Fatal("unexpected reconnect")
					return nil, nil
				},
			})
			if !errors.Is(err, want) || len(client.stream.body) != 0 {
				t.Fatalf("upload not stopped: %v", err)
			}
		})
	}
}
