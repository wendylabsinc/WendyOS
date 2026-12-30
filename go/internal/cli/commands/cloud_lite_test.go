package commands

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	wendypb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"github.com/wendylabsinc/wendy/go/proto/gen/wcomrelaypb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

const (
	liteTestTenant  = "8a53be77-2a69-464f-8f73-83643fe0beaa"
	liteTestAssetID = "7791d76e-a942-4a8e-b582-063d063b5623"
)

func liteTestAuth(cloud string) *config.AuthConfig {
	return &config.AuthConfig{CloudGRPC: cloud, Certificates: []config.CertificateInfo{{
		PrincipalURI: "spiffe://wendy.sh/tenant/" + liteTestTenant + "/operator/test",
	}}}
}

// liteCloudAsset is a Lite board as Cloud lists it once its control connection is up.
func liteCloudAsset() *cloudpbv2.Asset {
	osType, osVersion, target, deviceName := "wendy-lite", "0.9.1", "esp32c6", "6f1c2d3e-4a5b-4c6d-8e7f-901234567890"
	return &cloudpbv2.Asset{
		Id:            liteTestAssetID,
		Name:          "bench-board",
		OsType:        &osType,
		OsVersion:     &osVersion,
		DeviceType:    &target,
		PkiDeviceName: &deviceName,
	}
}

func TestCloudLiteSelectorTargetsTheLiteProvider(t *testing.T) {
	auth := liteTestAuth("cloud.example:443")
	setTempConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})
	oldFetch, oldConnect := fetchDefaultCloudAssetsV2Fn, connectDefaultCloudAssetV2Fn
	t.Cleanup(func() { fetchDefaultCloudAssetsV2Fn, connectDefaultCloudAssetV2Fn = oldFetch, oldConnect })
	fetchDefaultCloudAssetsV2Fn = func(context.Context, *config.AuthConfig, bool) ([]*cloudpbv2.Asset, error) {
		return []*cloudpbv2.Asset{liteCloudAsset()}, nil
	}
	connectDefaultCloudAssetV2Fn = func(context.Context, *config.AuthConfig, *cloudpbv2.Asset, string) (*grpcclient.AgentConnection, error) {
		t.Error("opened a WendyOS agent tunnel to a Wendy Lite asset")
		return nil, errors.New("unreachable")
	}

	selector := cloudDeviceSelector{Endpoint: auth.CloudGRPC, TenantUUID: liteTestTenant, AssetUUID: liteTestAssetID}
	selected, err := connectCloudDeviceSelector(context.Background(), selector)
	if err != nil {
		t.Fatal(err)
	}
	if selected.Agent != nil || selected.External == nil {
		t.Fatalf("selected %+v, want an external Wendy Lite device", selected)
	}
	if _, ok := selected.Provider.(*providers.MicroWendyProvider); !ok {
		t.Errorf("provider = %T, want the Wendy Lite provider", selected.Provider)
	}
	if selected.External.ProviderKey != "wendy-lite" {
		t.Errorf("provider key = %q, want wendy-lite", selected.External.ProviderKey)
	}
	want := map[string]string{
		"type":     "Cloud",
		"assetId":  liteTestAssetID,
		"cloud":    auth.CloudGRPC,
		"tenantId": liteTestTenant,
		"deviceId": "6f1c2d3e-4a5b-4c6d-8e7f-901234567890",
	}
	for key, value := range want {
		if got := selected.External.ConnectionInfo[key]; got != value {
			t.Errorf("connection info %s = %q, want %q", key, got, value)
		}
	}
	if selected.Selector != selector.String() {
		t.Errorf("default selector = %q, want %q", selected.Selector, selector.String())
	}
}

// Callers that need a WendyOS agent get a refusal for a Lite board, never a
// nil connection; resolveTarget hands the board to the Lite provider.
func TestAgentOnlyPathsRefuseACloudLiteDevice(t *testing.T) {
	auth := liteTestAuth("cloud.example:443")
	key := cloudDeviceSelector{Endpoint: auth.CloudGRPC, TenantUUID: liteTestTenant, AssetUUID: liteTestAssetID}.String()
	setTempConfig(t, &config.Config{})
	t.Setenv("WENDY_AGENT_SOCKET", "")
	oldFlag, oldJSON, oldConnect := deviceFlag, jsonOutput, connectCloudDeviceSelectorFn
	t.Cleanup(func() { deviceFlag, jsonOutput, connectCloudDeviceSelectorFn = oldFlag, oldJSON, oldConnect })
	deviceFlag, jsonOutput = key, true
	connectCloudDeviceSelectorFn = func(context.Context, cloudDeviceSelector) (*SelectedDevice, error) {
		return cloudLiteSelectedDevice(auth, liteCloudAsset(), key)
	}

	if conn, err := connectToAgent(context.Background(), NonInteractive()); conn != nil || err == nil || !strings.Contains(err.Error(), "Wendy Lite") {
		t.Errorf("connectToAgent = %v, %v; want a Wendy Lite refusal", conn, err)
	}
	if conn, err := connectMCPDevice(context.Background(), mcpStartupAddress(key)); conn != nil || err == nil || !strings.Contains(err.Error(), "Wendy Lite") {
		t.Errorf("connectMCPDevice = %v, %v; want a Wendy Lite refusal", conn, err)
	}
	target, err := resolveTargetInner(context.Background(), NonInteractive())
	if err != nil || target.External == nil || target.External.ConnectionType() != "Cloud" {
		t.Errorf("resolveTargetInner = %+v, %v; want the Cloud Lite device", target, err)
	}
}

// liteRelayStub forwards bytes to an mTLS device fixture.
type liteRelayStub struct {
	wcomrelaypb.UnimplementedWendyComRelayServiceServer
	wcomrelaypb.UnimplementedWendyComRelayDiscoveryServiceServer
	endpoint    string
	opened      chan relayStubOpen
	tlsConfig   *tls.Config
	resolveHook func() error
}

type relayStubOpen struct {
	assetID          string
	authorization    []string
	principalRequest []byte
}

// Enforce the Lite broker's request profile before granting a relay session.
func verifyLiteRelayOpen(open *wcomrelaypb.WendyComRelayOpen) error {
	body := open.GetRequestBody()
	artifact := open.GetPrincipalRequest()
	if body == nil || artifact.GetKind() != "tunnel-principal-request+jws" {
		return errors.New("missing Lite relay request body or signed descriptor")
	}
	parts := strings.Split(string(artifact.GetValue()), ".")
	if len(parts) != 3 {
		return errors.New("invalid Lite relay request signature")
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return err
	}
	var header struct {
		Algorithm    string   `json:"alg"`
		Type         string   `json:"typ"`
		Certificates [][]byte `json:"x5c"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return err
	}
	if header.Algorithm != "ES256" || header.Type != artifact.GetKind() || len(header.Certificates) != 1 {
		return errors.New("invalid Lite relay request signing profile")
	}
	leaf, err := x509.ParseCertificate(header.Certificates[0])
	if err != nil {
		return err
	}
	key, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return errors.New("Lite relay request does not carry a P-256 operator key")
	}
	if !bytes.Equal(body.GetCallerSigningPublicKeySpkiDer(), leaf.RawSubjectPublicKeyInfo) {
		return errors.New("Lite relay caller key does not match its operator certificate")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(signature) != 64 {
		return errors.New("invalid Lite relay request signature encoding")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])) {
		return errors.New("invalid Lite relay operator signature")
	}
	descriptorJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return err
	}
	var descriptor struct {
		Audience  string `json:"aud"`
		Operation string `json:"operation"`
		BodyHash  string `json:"body_sha256"`
		Target    struct {
			AssetID string `json:"asset_id"`
			Service string `json:"service"`
		} `json:"target"`
	}
	if err := json.Unmarshal(descriptorJSON, &descriptor); err != nil {
		return err
	}
	if descriptor.Audience != "pki-core/tunnel-attestation" || descriptor.Operation != "create_lite_tunnel" {
		return fmt.Errorf("invalid Lite relay descriptor audience or operation: %q %q", descriptor.Audience, descriptor.Operation)
	}
	if body.GetService() != "wendycom" || descriptor.Target.Service != body.GetService() || descriptor.Target.AssetID != body.GetTargetAssetId() {
		return errors.New("Lite relay descriptor does not match its target or WendyCom service")
	}
	rawBody, err := proto.MarshalOptions{Deterministic: true}.Marshal(body)
	if err != nil {
		return err
	}
	bodyHash := sha256.Sum256(rawBody)
	if descriptor.BodyHash != base64.RawURLEncoding.EncodeToString(bodyHash[:]) {
		return errors.New("Lite relay descriptor does not bind its request body")
	}
	return nil
}

func (r *liteRelayStub) WendyComRelay(stream wcomrelaypb.WendyComRelayService_WendyComRelayServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if err := verifyLiteRelayOpen(first.GetOpen()); err != nil {
		return err
	}
	md, _ := metadata.FromIncomingContext(stream.Context())
	r.opened <- relayStubOpen{assetID: first.GetOpen().GetRequestBody().GetTargetAssetId(), authorization: md.Get("authorization"), principalRequest: first.GetOpen().GetPrincipalRequest().GetValue()}
	grant, err := relayGrantFixture()
	if err != nil {
		return err
	}
	if err := stream.Send(&wcomrelaypb.WendyComRelayMessage{Msg: &wcomrelaypb.WendyComRelayMessage_Grant{Grant: &wcomrelaypb.WendyComRelayGrant{Record: grant}}}); err != nil {
		return err
	}
	proxy, device := net.Pipe()
	defer proxy.Close()
	defer device.Close()
	go func() {
		defer proxy.Close()
		for {
			msg, err := stream.Recv()
			if err != nil {
				return
			}
			if msg.GetEstablished() != nil {
				continue
			}
			if _, err = proxy.Write(msg.GetPayload().GetBytes()); err != nil {
				return
			}
		}
	}()
	go func() {
		defer proxy.Close()
		buffer := make([]byte, 4096)
		for {
			n, err := proxy.Read(buffer)
			if err != nil {
				return
			}
			if err = stream.Send(&wcomrelaypb.WendyComRelayMessage{Msg: &wcomrelaypb.WendyComRelayMessage_Payload{Payload: &wcomrelaypb.WendyComRelayPayload{Bytes: buffer[:n]}}}); err != nil {
				return
			}
		}
	}()
	stop := context.AfterFunc(stream.Context(), func() { proxy.Close() })
	defer stop()
	conn := tls.Server(device, r.tlsConfig)
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := conn.Handshake(); err != nil {
		return err
	}
	received := make([]byte, len(grant))
	if _, err := io.ReadFull(conn, received); err != nil {
		return err
	}
	if !bytes.Equal(received, grant) {
		return errors.New("grant was not first TLS plaintext")
	}
	if _, err := conn.Write([]byte("WLA2")); err != nil {
		return err
	}
	for {
		header := make([]byte, 8)
		if _, err := io.ReadFull(conn, header); err != nil {
			return err
		}
		body := make([]byte, binary.BigEndian.Uint16(header[6:8]))
		if _, err := io.ReadFull(conn, body); err != nil {
			return err
		}
		req := &wendypb.WendyComMessage{}
		if err := proto.Unmarshal(body, req); err != nil {
			return err
		}

		var reply *wendypb.WendyComMessage
		switch {
		case req.GetHandshake() != nil:
			reply = req
		case req.GetCommand().GetGetDeviceInfo() != nil:
			reply = &wendypb.WendyComMessage{Msg: &wendypb.WendyComMessage_Response{Response: &wendypb.WendyComResponse{
				RequestId: req.GetCommand().GetRequestId(),
				Data: &wendypb.WendyComResponse_DeviceInfo{DeviceInfo: &wendypb.WendyComDeviceInfo{
					Os: "wendy-lite", OsVersion: "0.9.1", CpuArchitecture: "riscv32", Target: "esp32c6", Board: "esp32c6_devkit_c_1_n8",
				}},
			}}}
		case req.GetCommand().GetGetBuildInfo() != nil:
			reply = &wendypb.WendyComMessage{Msg: &wendypb.WendyComMessage_Response{Response: &wendypb.WendyComResponse{
				RequestId: req.GetCommand().GetRequestId(),
				Data: &wendypb.WendyComResponse_BuildInfo{BuildInfo: &wendypb.WendyComBuildInfo{
					OsVersion: "0.9.1", BuildProfile: `{"board":"esp32c6_devkit_c_1_n8"}`, BuildTool: "idf-v6.0.3",
				}},
			}}}
		default:
			continue
		}
		body, err = proto.Marshal(reply)
		if err != nil {
			return err
		}
		binary.BigEndian.PutUint16(header[6:8], uint16(len(body)))
		if _, err = conn.Write(append(header, body...)); err != nil {
			return err
		}

	}
}

// The whole path a picked Cloud Lite board takes: the Lite provider dials the
// relay through this package's Cloud session and runs WendyCom end-to-end.
func TestCloudLiteDeviceInfoGoesThroughTheRelayWithTheSession(t *testing.T) {
	for _, tc := range []struct {
		name               string
		includeClientChain bool
		wrongDeviceCA      bool
		missingDeviceCA    bool
	}{
		{name: "leaf-only Lite identity"},
		{name: "bundled Lite identity", includeClientChain: true},
		{name: "wrong device authority", includeClientChain: true, wrongDeviceCA: true},
		{name: "missing device authority", includeClientChain: true, missingDeviceCA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WENDY_LITE_OPERATOR_CERT", "")
			t.Setenv("WENDY_LITE_OPERATOR_KEY", "")
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			relay := &liteRelayStub{opened: make(chan relayStubOpen, 1), endpoint: "http://" + lis.Addr().String()}
			srv := grpc.NewServer()
			wcomrelaypb.RegisterWendyComRelayServiceServer(srv, relay)
			wcomrelaypb.RegisterWendyComRelayDiscoveryServiceServer(srv, relay)
			go srv.Serve(lis)
			t.Cleanup(srv.Stop)

			// A non-:443 cloud is dialled without TLS, like a local Cloud.
			auth := liteTestAuth(lis.Addr().String())
			auth.APIKey = "api-key-123"
			auth.Certificates, relay.tlsConfig = liteRelayTestPKI(t)
			// Lite operator leaves and device leaves have separate issuing authorities.
			// The primary session's CA chain trusts the device; the Lite authority
			// trusts the operator and must never replace that device trust.
			lite, liteTLS := liteRelayTestPKI(t)
			relay.tlsConfig.ClientCAs = liteTLS.ClientCAs
			auth.LiteCertificate = lite[0].PemCertificate
			if tc.includeClientChain {
				auth.LiteCertificate += lite[0].PemCertificateChain
			}
			auth.LitePrivateKey = lite[0].PemPrivateKey
			if tc.wrongDeviceCA {
				auth.Certificates[0].PemCertificateChain = lite[0].PemCertificateChain
			}
			if tc.missingDeviceCA {
				auth.Certificates[0].PemCertificateChain = ""
			}
			liteLeaf, _ := pem.Decode([]byte(lite[0].PemCertificate))
			relay.tlsConfig.VerifyConnection = func(state tls.ConnectionState) error {
				// The input may bundle its self-signed root. It remains a trust
				// anchor and is intentionally omitted from the presented chain.
				if len(state.PeerCertificates) != 1 || !bytes.Equal(state.PeerCertificates[0].Raw, liteLeaf.Bytes) {
					return fmt.Errorf("mTLS did not present the selected Lite leaf without its root")
				}
				return nil
			}
			t.Setenv("WENDY_SECRET_STORE", "file")
			setTempConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})

			selected, err := cloudLiteSelectedDevice(auth, liteCloudAsset(), "")
			if err != nil {
				t.Fatal(err)
			}
			info, err := selected.Provider.GetDeviceInfo(context.Background(), *selected.External)
			if tc.wrongDeviceCA || tc.missingDeviceCA {
				if err == nil {
					t.Fatal("connected without the device's trusted authority")
				}
				if tc.wrongDeviceCA && !strings.Contains(err.Error(), "unknown authority") {
					t.Fatalf("expected device certificate verification failure, got %v", err)
				}
				if tc.missingDeviceCA {
					if !strings.Contains(err.Error(), "no device CA chain") {
						t.Fatalf("expected missing device trust error, got %v", err)
					}
					select {
					case <-relay.opened:
						t.Fatal("opened a relay without a device trust chain")
					default:
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("GetDeviceInfo: %v", err)
			}
			if info.OS != "wendy-lite" || info.OSVersion != "0.9.1" || info.DeviceType != "esp32c6" || info.Board != "esp32c6_devkit_c_1_n8" {
				t.Errorf("device info = %+v, want the board's", info)
			}
			open := <-relay.opened
			if open.assetID != liteTestAssetID {
				t.Errorf("relay opened asset %q, want %q", open.assetID, liteTestAssetID)
			}
			if len(open.authorization) != 1 || open.authorization[0] != "Bearer api-key-123" {
				t.Errorf("relay saw authorization %q, want the Cloud session's", open.authorization)
			}
			if got := relayRequestCertificate(t, open.principalRequest); !bytes.Equal(got, liteLeaf.Bytes) {
				t.Fatal("relay request did not use the selected Lite certificate")
			}
		})
	}
}

type liteAssetServer struct {
	cloudpbv2.UnimplementedAssetServiceServer
}

func (liteAssetServer) ListAssets(_ *cloudpbv2.ListAssetsRequest, stream grpc.ServerStreamingServer[cloudpbv2.ListAssetsResponse]) error {
	asset := liteCloudAsset()
	asset.OrganizationId = liteTestTenant
	return stream.Send(&cloudpbv2.ListAssetsResponse{Asset: asset, Total: 1})
}

// A Lite board's Cloud name reaches the board like its cloud:// selector does,
// both before and after a Cloud listing has saved the name.
func TestCloudLiteNameReachesTheBoard(t *testing.T) {
	localLookups := stubKnownCloudNameLocalPath(t)
	t.Setenv("WENDY_LITE_OPERATOR_CERT", "")
	t.Setenv("WENDY_LITE_OPERATOR_KEY", "")
	t.Setenv("WENDY_SECRET_STORE", "file")
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relay := &liteRelayStub{opened: make(chan relayStubOpen, 1), endpoint: "http://" + lis.Addr().String()}
	srv := grpc.NewServer()
	cloudpbv2.RegisterAssetServiceServer(srv, liteAssetServer{})
	wcomrelaypb.RegisterWendyComRelayServiceServer(srv, relay)
	wcomrelaypb.RegisterWendyComRelayDiscoveryServiceServer(srv, relay)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	auth := liteTestAuth(lis.Addr().String())
	auth.APIKey = "api-key-123"
	auth.Certificates, relay.tlsConfig = liteRelayTestPKI(t)
	auth.LiteCertificate = auth.Certificates[0].PemCertificate
	auth.LitePrivateKey = auth.Certificates[0].PemPrivateKey
	setTempConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})
	connectCloudLookupFn = connectToCloudTargetExpecting
	oldStream := cloudLANStream
	t.Cleanup(func() { cloudLANStream = oldStream })
	cloudLANStream = func(context.Context, discovery.StreamOptions) <-chan discovery.LANEvent {
		events := make(chan discovery.LANEvent)
		close(events)
		return events
	}

	board := liteCloudAsset().GetName()
	deviceFlag = board
	options := []resolveOption{SuppressProvisioningHint(), DisableSessionBroker(), NonInteractive()}
	selector := cloudDeviceSelector{Endpoint: auth.CloudGRPC, TenantUUID: liteTestTenant, AssetUUID: liteTestAssetID}.String()
	for _, name := range []string{"unknown name", "saved name"} {
		*localLookups = 0
		target, err := resolveTarget(context.Background(), options...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !isLiteTarget(target) || target.External.ConnectionType() != "Cloud" || target.Selector != selector {
			t.Fatalf("%s: target = %+v, want the Cloud Lite board %s", name, target, selector)
		}
		info, err := target.Provider.GetDeviceInfo(context.Background(), *target.External)
		if err != nil || info.Board != "esp32c6_devkit_c_1_n8" {
			t.Fatalf("%s: device info = %+v, %v; want the board's", name, info, err)
		}
		if open := <-relay.opened; open.assetID != liteTestAssetID {
			t.Errorf("%s: relay opened asset %q, want %q", name, open.assetID, liteTestAssetID)
		}
		cfg, err := config.Load()
		if err != nil || cfg.DevicePins[board].Source != config.PinSourceCloud {
			t.Fatalf("%s: saved pin = %+v, %v; want one from Cloud", name, cfg.DevicePins[board], err)
		}
	}

	// Commands without a Lite path still refuse the board by name.
	if conn, err := connectToAgent(context.Background(), options...); conn != nil || err == nil || !strings.Contains(err.Error(), "Wendy Lite") {
		t.Errorf("connectToAgent = %v, %v; want a Wendy Lite refusal", conn, err)
	}

	// A name saved before the board got a new identity must not reach it.
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	pin := cfg.DevicePins[board]
	pin.Principal = certs.DeviceSPIFFEURI(liteTestTenant, liteTestAssetID)
	cfg.DevicePins[board] = pin
	setTempConfig(t, cfg)
	if target, err := resolveTarget(context.Background(), options...); target != nil || !errors.Is(err, errDeviceIdentityRefused) {
		t.Errorf("changed identity: target = %+v, %v; want a refusal", target, err)
	}
}

func TestCloudTabShowsLiteFirmwareWithoutAnAgentTunnel(t *testing.T) {
	asset := liteCloudAsset()
	device := cloudDiscoveryDevice{cloudAssetMetadata: asset, v2: asset, key: asset.GetId()}

	rows := cloudDiscoveryTableRows([]cloudDiscoveryDevice{device}, nil)
	if got := rows[0][1]; got != "esp32c6" {
		t.Errorf("type column = %q, want esp32c6", got)
	}
	if got := rows[0][2]; got != "0.9.1" {
		t.Errorf("version column = %q, want the firmware version", got)
	}
	info, ok := device.info(nil).(cloudDiscoverV2Info)
	if !ok || info.Type != "esp32c6" || info.Version != "0.9.1" {
		t.Errorf("info = %+v, want the Lite type and firmware version", info)
	}
	if _, err := device.connect(context.Background(), liteTestAuth("cloud.example:443"), ""); err == nil || !strings.Contains(err.Error(), "Wendy Lite") {
		t.Errorf("connect = %v, want a refusal before any agent tunnel", err)
	}
}

func liteRelayTestPKI(t *testing.T) ([]config.CertificateInfo, *tls.Config) {
	t.Helper()
	return liteRelayTestPKIForPrincipal(t, "spiffe://wendy.sh/tenant/"+liteTestTenant+"/operator/test")
}

func liteRelayTestPKIForPrincipal(t *testing.T, principal string) ([]config.CertificateInfo, *tls.Config) {
	t.Helper()
	issue := func(serial int64, principal string, parent *x509.Certificate, signer *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		template := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}}
		if parent == nil {
			template.IsCA = true
			template.KeyUsage |= x509.KeyUsageCertSign
			parent = template
			signer = key
		}
		if principal != "" {
			u, err := url.Parse(principal)
			if err != nil {
				t.Fatal(err)
			}
			template.URIs = []*url.URL{u}
		}
		der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert, key
	}
	root, rk := issue(1, "", nil, nil)
	operator, ok := issue(2, principal, root, rk)
	device, dk := issue(3, "spiffe://wendy.sh/tenant/"+liteTestTenant+"/device/6f1c2d3e-4a5b-4c6d-8e7f-901234567890", root, rk)
	key, err := x509.MarshalECPrivateKey(ok)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	return []config.CertificateInfo{{PrincipalURI: principal, PemCertificate: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: operator.Raw})), PemCertificateChain: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw})), PemPrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: key}))}}, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{device.Raw}, PrivateKey: dk}}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}
}

func (r *liteRelayStub) Resolve(ctx context.Context, req *wcomrelaypb.ResolveRequest) (*wcomrelaypb.WendyComRelayRoute, error) {
	if r.resolveHook != nil {
		if err := r.resolveHook(); err != nil {
			return nil, err
		}
	}
	return &wcomrelaypb.WendyComRelayRoute{Endpoint: r.endpoint}, nil
}

func liteRelaySigningIdentity(t *testing.T, principal string) {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	uri, err := url.Parse(principal)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(4), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "signer.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: secret}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WENDY_TUNNEL_SIGNING_CERT", certPath)
	t.Setenv("WENDY_TUNNEL_SIGNING_KEY", keyPath)
}

// Use the shared, text-reviewable vector without embedding opaque binary patches.
func relayGrantFixture() ([]byte, error) {
	data, err := os.ReadFile("../../../../Proto/conformance/lite-relay/vector.json")
	if err != nil {
		return nil, err
	}
	var vector struct {
		Record string `json:"record_hex"`
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		return nil, err
	}
	return hex.DecodeString(vector.Record)
}

func TestLiteBLEResolvesBoardIdentityBySerial(t *testing.T) {
	const hardwareID = "441bf6804824"
	const second = "fc741e8b-4098-4830-bfa5-3f35c1aa0e60"
	lite := func(id, serial string, pkiName *string) *cloudpbv2.Asset {
		return &cloudpbv2.Asset{Id: id, Name: "desk", PkiDeviceName: pkiName, OsType: proto.String(liteCloudOSType), SerialNumber: proto.String(serial), OrganizationId: testOperatorTenant}
	}
	board := lite(liteTestAssetID, hardwareID, nil)
	for _, tc := range []struct {
		name    string
		assets  []*cloudpbv2.Asset
		listErr error
		noAuth  bool
		want    string
	}{
		{name: "one", assets: []*cloudpbv2.Asset{board, lite(second, "0a0b0c0d0e0f", nil)}},
		{name: "zero", assets: []*cloudpbv2.Asset{lite(second, "0a0b0c0d0e0f", nil)}, want: "or enroll the board"},
		{name: "many", assets: []*cloudpbv2.Asset{board, lite(second, hardwareID, nil)}, want: "remove the extra ones"},
		{name: "not Lite", assets: []*cloudpbv2.Asset{{Id: second, OsType: proto.String("wendyos"), SerialNumber: proto.String(hardwareID), OrganizationId: testOperatorTenant}}, want: "or enroll the board"},
		// A pre-#873 row names the certificate's device UUID as pki_device_name.
		{name: "pre-873 shape", assets: []*cloudpbv2.Asset{lite(second, hardwareID, proto.String(liteTestAssetID))}},
		{name: "offline", listErr: errors.New("cloud down"), want: "sign in to Wendy Cloud to resolve this board's identity"},
		{name: "signed out", noAuth: true, want: "sign in to Wendy Cloud to resolve this board's identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preserveCloudUnenrollmentHooks(t)
			startUnenrollResetServer(t, &unenrollConfirmationServer{extraAssets: tc.assets, listErr: tc.listErr})
			if tc.noAuth {
				resolveCloudUnenrollAuthFn = func(string, string) (*config.AuthConfig, string, error) {
					return nil, "", errors.New("not signed in")
				}
			}
			tenant, deviceID, err := resolveLiteBoardIdentity(context.Background(), hardwareID)
			if tc.want == "" {
				if err != nil || tenant != testOperatorTenant || deviceID != liteTestAssetID {
					t.Fatalf("resolved %q/%q, %v", tenant, deviceID, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || deviceID != "" {
				t.Fatalf("want refusal %q, got %q, %v", tc.want, deviceID, err)
			}
		})
	}
}
