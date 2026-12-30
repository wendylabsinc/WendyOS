package commands

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type enrollmentTokenServer struct {
	cloudpb.UnimplementedCertificateServiceServer
	request *cloudpb.CreateAssetEnrollmentTokenRequest
	headers metadata.MD
	err     error
}

func (s *enrollmentTokenServer) CreateAssetEnrollmentToken(ctx context.Context, req *cloudpb.CreateAssetEnrollmentTokenRequest) (*cloudpb.CreateAssetEnrollmentTokenResponse, error) {
	s.request = req
	s.headers, _ = metadata.FromIncomingContext(ctx)
	if s.err != nil {
		return nil, s.err
	}
	return &cloudpb.CreateAssetEnrollmentTokenResponse{
		OrganizationId: 42, AssetId: 99, EnrollmentToken: "enrollment-token",
	}, nil
}

func TestRunEnrollDeviceUnsupportedLegacyAPIExplainsOIDCLogin(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	cloudpb.RegisterCertificateServiceServer(server, &enrollmentTokenServer{
		err: status.Error(codes.Unimplemented, "Requested RPC isn't implemented by this server."),
	})
	go server.Serve(lis) //nolint:errcheck
	t.Cleanup(server.Stop)
	auth := fakeAuth(t)
	auth.CloudGRPC = lis.Addr().String()
	provisioning := &enrollmentProvisioningClient{}
	conn := &grpcclient.AgentConnection{ProvisioningService: provisioning}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = runEnrollDevice(ctx, conn, auth, "sim", 0)
	if status.Code(err) != codes.Unimplemented || !strings.Contains(err.Error(), "wendy auth login --email <your-email>") {
		t.Fatalf("expected actionable legacy API error, got %v", err)
	}
	if provisioning.request != nil {
		t.Fatal("must not provision after Cloud rejects enrollment")
	}
}

type enrollmentProvisioningClient struct {
	agentpb.WendyProvisioningServiceClient
	request *agentpb.StartProvisioningRequest
}

func (c *enrollmentProvisioningClient) StartProvisioning(_ context.Context, req *agentpb.StartProvisioningRequest, _ ...grpc.CallOption) (*agentpb.StartProvisioningResponse, error) {
	c.request = req
	return &agentpb.StartProvisioningResponse{}, nil
}

func TestRunEnrollDeviceUsesSessionOrganization(t *testing.T) {
	for _, tc := range []struct {
		name     string
		org      int
		override int32
		operator bool
		want     int32
	}{
		{name: "session org", org: 7, want: 7},
		{name: "explicit override", org: 7, override: 9, want: 9},
		{name: "operator tenant without legacy org ID", operator: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := resolveOrgFn
			resolveOrgFn = func(context.Context, *config.AuthConfig, bool) (OrgResolution, error) {
				t.Fatal("enrollment must not list or pick organizations")
				return OrgResolution{}, nil
			}
			t.Cleanup(func() { resolveOrgFn = orig })

			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			svc := &enrollmentTokenServer{}
			server := grpc.NewServer()
			cloudpb.RegisterCertificateServiceServer(server, svc)
			go server.Serve(lis) //nolint:errcheck
			t.Cleanup(server.Stop)

			auth := fakeAuth(t)
			auth.CloudGRPC = lis.Addr().String()
			auth.Certificates[0].OrganizationID = tc.org
			if tc.operator {
				// An operator session is ML-DSA-65 since WDY-3032; fakeAuth
				// still mints the EC device key, so swap it here.
				keyPEM, err := certs.GenerateMLDSAKeyPair()
				if err != nil {
					t.Fatal(err)
				}
				key, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
				if err != nil {
					t.Fatal(err)
				}
				auth.Certificates[0].PemPrivateKey = keyPEM
				auth.Certificates[0].PemCertificate = testLeafPEM(t, key)
				auth.Certificates[0].PemCertificateChain = ""
				auth.Certificates[0].PrincipalURI = "spiffe://wendy.sh/tenant/" + testOperatorTenant + "/operator/" + testOperatorSubject
			}
			provisioning := &enrollmentProvisioningClient{}
			conn := &grpcclient.AgentConnection{ProvisioningService: provisioning}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, _, err := runEnrollDeviceIdentity(ctx, conn, auth, "simulator", tc.override); err != nil {
				t.Fatal(err)
			}
			if svc.request.GetOrganizationId() != tc.want || svc.request.GetName() != "simulator" {
				t.Fatalf("unexpected token request: %v", svc.request)
			}
			if tc.operator && len(svc.headers.Get("x-wendy-client-cert"))+len(svc.headers.Get("x-forwarded-client-cert")) != 0 {
				t.Fatal("PKI-principal session sent a client-cert identity header")
			}
			if provisioning.request.GetOrganizationId() != 42 || provisioning.request.GetAssetId() != 99 || provisioning.request.GetEnrollmentToken() != "enrollment-token" || provisioning.request.GetCloudHost() != auth.CloudGRPC {
				t.Fatalf("unexpected provisioning request: %v", provisioning.request)
			}
		})
	}
}
