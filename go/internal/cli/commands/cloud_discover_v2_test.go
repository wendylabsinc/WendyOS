package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type discoveryV2Server struct {
	cloudpbv2.UnimplementedAssetServiceServer
	t            *testing.T
	count        int32
	fail         bool
	organization string
}

func discoveryV2Auth(t *testing.T, count int32, fail bool) *config.AuthConfig {
	t.Helper()
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	cloudpbv2.RegisterAssetServiceServer(srv, &discoveryV2Server{t: t, count: count, fail: fail, organization: testOperatorTenant})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	auth := oidcEnrollmentAuth(t)
	auth.CloudGRPC = lis.Addr().String()
	// Direct PKI login carries a tenant UUID, with no legacy numeric org ID.
	auth.Certificates[0].OrganizationID = 0
	return auth
}

// Drive the actual command used by Bubble Tea against a server that registers
// only v2. JSON coverage alone missed the interactive scan's v1 RPC.
func TestCloudDiscoverInteractiveV2(t *testing.T) {
	for _, all := range []bool{false, true} {
		t.Run(fmt.Sprint("all=", all), func(t *testing.T) {
			auth := discoveryV2Auth(t, 205, false)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			m := newCloudDiscoverModel(ctx, auth, "", all, false, nil)
			updated, _ := m.Update(m.Init()())
			m = updated.(cloudDiscoverModel)
			if m.err != nil || len(m.devices) != 205 {
				t.Fatalf("interactive scan: %v, %d devices", m.err, len(m.devices))
			}
			wantName := "online-device"
			if all {
				wantName = "offline-device"
			}
			if !strings.Contains(m.View(), wantName) || strings.Contains(m.View(), "Error:") {
				t.Fatalf("unexpected view: %s", m.View())
			}
			id := m.devices[1].key
			updated, _ = m.Update(discoverUpdateDoneMsg{cloudAssetKey: id, note: "Already at the latest release.", version: &agentpb.GetAgentVersionResponse{Version: "9.9.9"}})
			m = updated.(cloudDiscoverModel)
			if m.versions[m.devices[0].key] != nil || m.versions[id].GetVersion() != "9.9.9" {
				t.Fatal("version results mixed device UUIDs")
			}

			var copied string
			oldClipboard := clipboardWriter
			clipboardWriter = func(s string) error { copied = s; return nil }
			t.Cleanup(func() { clipboardWriter = oldClipboard })
			m.table.SetCursor(1)
			updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
			m = updated.(cloudDiscoverModel)
			var info cloudDiscoverV2Info
			if err := json.Unmarshal([]byte(copied), &info); err != nil {
				t.Fatal(err)
			}
			if info.ID != id || info.Version != "9.9.9" {
				t.Fatalf("clipboard lost UUID/version: %s", copied)
			}
			updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
			m = updated.(cloudDiscoverModel)
			var infos []cloudDiscoverV2Info
			if err := json.Unmarshal([]byte(copied), &infos); err != nil {
				t.Fatal(err)
			}
			if len(infos) != 205 || infos[1].ID != id {
				t.Fatal("copy all lost devices or UUIDs")
			}

			// Subsequent refreshes must use the same Cloud API generation.
			updated, _ = m.Update(m.scanCmd()())
			m = updated.(cloudDiscoverModel)
			if m.err != nil || len(m.devices) != 205 {
				t.Fatalf("refresh failed: %v", m.err)
			}
			updated, _ = m.Update(discoverUpdateDoneMsg{cloudAssetKey: id, deviceName: wantName})
			m = updated.(cloudDiscoverModel)
			if _, exists := m.versions[id]; exists {
				t.Fatal("updated device retained stale version")
			}
			updated, _ = m.Update(discoverUpdateDoneMsg{cloudAssetKey: id, deviceName: wantName, version: &agentpb.GetAgentVersionResponse{Version: "10.0.0"}})
			m = updated.(cloudDiscoverModel)
			if m.versions[id].GetVersion() != "10.0.0" || !strings.Contains(m.View(), "10.0.0") {
				t.Fatal("updated device did not reuse the restart probe's version")
			}
		})
	}
}

// Opening a populated picker and receiving scan results must schedule only
// another roster read, never a batch of per-device tunnel commands.
func TestCloudDiscoverSchedulesOnlyRosterRefresh(t *testing.T) {
	auth := discoveryV2Auth(t, 2, false)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	devices, err := fetchCloudDiscoveryDevices(ctx, auth, true)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		name string
		msg  tea.Msg
	}
	results := make(chan result, 6)
	for _, picker := range []bool{false, true} {
		m := newCloudDiscoverModel(ctx, auth, "", false, picker, nil)
		m.devices, m.hasResults = devices, true
		_, refresh := m.Update(cloudScanMsg{devices: devices})
		_, failedRefresh := m.Update(cloudScanMsg{err: errors.New("roster unavailable")})
		for name, cmd := range map[string]tea.Cmd{"open": m.Init(), "refresh": refresh, "failed refresh": failedRefresh} {
			go func() { results <- result{fmt.Sprintf("picker=%t/%s", picker, name), cmd()} }()
		}
	}
	for range 6 {
		select {
		case result := <-results:
			scan, ok := result.msg.(cloudScanMsg)
			if !ok {
				t.Errorf("%s scheduled %T, want only a roster refresh", result.name, result.msg)
			} else if scan.err != nil || len(scan.devices) != 2 {
				t.Errorf("%s roster refresh: %v, %d devices", result.name, scan.err, len(scan.devices))
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for roster refresh")
		}
	}
}

func TestCloudDiscoverInteractiveV2EmptyAndError(t *testing.T) {
	for _, fail := range []bool{false, true} {
		auth := discoveryV2Auth(t, int32(0), false)
		if fail {
			auth = discoveryV2Auth(t, 2, true)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		m := newCloudDiscoverModel(ctx, auth, "", false, false, nil)
		updated, _ := m.Update(m.Init()())
		cancel()
		m = updated.(cloudDiscoverModel)
		want := "No online devices found"
		if fail {
			want = "membership required"
		}
		if !m.hasResults || !strings.Contains(m.View(), want) || len(m.devices) != 0 {
			t.Fatalf("unexpected scan state: %s", m.View())
		}
	}
}

func TestDevicePickerSelectsV2UUID(t *testing.T) {
	auth := discoveryV2Auth(t, 2, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m := newDevicePickerModel(ctx, tui.NewPicker(), auth, 0, false, devicePickerCloudTab)
	if m.active != devicePickerCloudTab || !m.cloudStarted {
		t.Fatal("reopening the Cloud tab must start cloud discovery")
	}
	initial := m.Init()().(tea.BatchMsg)
	cloud := initial[1]().(tea.BatchMsg)
	updated, _ := m.Update(cloud[0]())
	m = updated.(devicePickerModel)
	m.cloud.table.SetCursor(1)
	want := m.cloud.devices[1].key
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(devicePickerModel)
	choice, ok := m.choice()
	if !ok || choice.Cloud != nil || choice.CloudV2.GetId() != want {
		t.Fatalf("picker lost v2 identity: %+v", choice)
	}
}

func TestCloudDiscoveryV2DoesNotUseRetiredRelay(t *testing.T) {
	for _, udp := range []bool{false, true} {
		for _, port := range []uint32{1, 3007, 50052, 65535} {
			t.Run(fmt.Sprintf("udp=%t/port=%d", udp, port), func(t *testing.T) { testCloudDiscoveryV2Port(t, udp, port) })
		}
	}
}

func testCloudDiscoveryV2Port(t *testing.T, udp bool, port uint32) {
	// The v2 relay path dials the live wendycloud.tunnel.v2 authorization
	// service (cloudrelay.OpenTCP → RequestTunnel); it must never dial the
	// retired wendycloud.v2.TunnelBrokerService. That retired server stub is
	// being removed from the v2 protos (WDY-3119), so this asserts the invariant
	// by capturing the method the client actually dials rather than by standing
	// up the retired stub.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dialed := make(chan string, 4)
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		if method, ok := grpc.MethodFromServerStream(stream); ok {
			select {
			case dialed <- method:
			default:
			}
		}
		return status.Error(codes.Unimplemented, "stub cloud endpoint")
	}))
	go srv.Serve(lis)
	defer srv.Stop()

	auth := oidcEnrollmentAuth(t)
	// The v2 path dials auth.CloudGRPC directly (it ignores any passed broker
	// conn), so point it at the capturing stub.
	auth.CloudGRPC = lis.Addr().String()
	seedConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id := "00000000-0000-4000-8000-000000000042"
	d := cloudDiscoveryDevice{v2: &cloudpbv2.Asset{Id: id}, key: id}

	// Before WDY-3032 a PKI login carried an EC leaf and this died at
	// cloudrelay's "ML-DSA operator request-signing certificate" refusal. The
	// operator credential is ML-DSA now, so signing succeeds and the call
	// reaches the dial — the point guarded here: whatever it dials, never the
	// retired relay.
	if udp {
		_, err = cloudtransport.OpenDatagram(ctx, d.transportAsset(), nil, auth, port)
	} else {
		_, err = d.openTunnel(ctx, nil, auth, port, cloudTCPFlow{})
	}
	if err == nil {
		t.Fatal("expected the tunnel dial to fail against the stub cloud endpoint")
	}
	if strings.Contains(err.Error(), "ML-DSA operator request-signing certificate") {
		t.Fatalf("operator session still lacks an ML-DSA signing credential: %v", err)
	}
	select {
	case method := <-dialed:
		if strings.Contains(method, "wendycloud.v2.TunnelBrokerService") {
			t.Fatalf("v2 path dialed the retired relay RPC: %s", method)
		}
		if !strings.Contains(method, "wendycloud.tunnel.v2.") {
			t.Fatalf("v2 path dialed an unexpected service, not the live relay: %s", method)
		}
	default:
		t.Fatal("v2 path made no RPC against the cloud endpoint")
	}
}

func (s *discoveryV2Server) ListAssets(req *cloudpbv2.ListAssetsRequest, stream grpc.ServerStreamingServer[cloudpbv2.ListAssetsResponse]) error {
	if req.GetOrganizationId() != testOperatorTenant || !req.GetIsComputeDevice() || req.GetLimit() != 200 {
		s.t.Errorf("unexpected request: %v", req)
	}
	md, _ := metadata.FromIncomingContext(stream.Context())
	if got := md.Get("authorization"); len(got) != 1 || got[0] != "Bearer test-access-token" {
		s.t.Error("missing bearer authentication")
	}
	if req.OnlineOnly != nil && !req.GetOnlineOnly() {
		s.t.Error("all-device queries should omit online_only")
	}
	// Cap below the requested limit to exercise server-side pagination.
	for i := req.GetOffset(); i < s.count && i < req.GetOffset()+73; i++ {
		osType, arch := "darwin", "arm64"
		name := "offline-device"
		if req.GetOnlineOnly() {
			name = "online-device"
		}
		if err := stream.Send(&cloudpbv2.ListAssetsResponse{
			Asset: &cloudpbv2.Asset{
				Id:             fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1),
				OrganizationId: s.organization,
				Name:           name, OsType: &osType, Architecture: &arch,
			}, Total: s.count,
		}); err != nil {
			return err
		}
		if s.fail {
			return status.Error(codes.PermissionDenied, "membership required")
		}
	}
	return nil
}

func TestCloudDiscoverJSONV2(t *testing.T) {
	for _, tc := range []struct {
		name      string
		count     int32
		all, fail bool
		wantErr   string
	}{
		{name: "online", count: 205},
		{name: "all", count: 1, all: true},
		{name: "empty"},
		{name: "stream failure", count: 2, fail: true, wantErr: "membership required"},
		{name: "fleet limit", count: maxCloudAssets + 1, wantErr: "more than 10000 devices"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := grpc.NewServer()
			cloudpbv2.RegisterAssetServiceServer(srv, &discoveryV2Server{t: t, count: tc.count, fail: tc.fail})
			go srv.Serve(lis)
			t.Cleanup(srv.Stop)
			auth := oidcEnrollmentAuth(t)
			auth.CloudGRPC = lis.Addr().String()
			auth.Certificates[0].OrganizationID = 0
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var callErr error
			out := captureStdout(t, func() { callErr = cloudDiscoverJSON(ctx, auth, tc.all) })
			if tc.wantErr != "" {
				if callErr == nil || !strings.Contains(callErr.Error(), tc.wantErr) {
					t.Fatalf("error = %v", callErr)
				}
				if out != "" {
					t.Fatalf("printed partial results: %s", out)
				}
				return
			}
			if callErr != nil {
				t.Fatal(callErr)
			}
			var infos []struct {
				cloudDiscoverV2Info
				Selector string `json:"selector"`
			}
			if err := json.Unmarshal([]byte(out), &infos); err != nil {
				t.Fatal(err)
			}
			if infos == nil || len(infos) != int(tc.count) {
				t.Fatalf("got %d results (nil=%v), want %d", len(infos), infos == nil, tc.count)
			}
			for i, info := range infos {
				wantID := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
				wantName := "online-device"
				if tc.all {
					wantName = "offline-device"
				}
				if info.ID != wantID || info.Type != "macOS (arm64)" || info.Name != wantName {
					t.Fatalf("unexpected info: %+v", info)
				}
				wantSelector := "cloud://" + auth.CloudGRPC + "/tenant/" + testOperatorTenant + "/asset/" + wantID
				selector, matched, err := parseCloudDeviceSelector(info.Selector)
				if info.Selector != wantSelector || err != nil || !matched || selector.String() != wantSelector {
					t.Fatalf("discovery lost scoped UUID selector: %q, %v", info.Selector, err)
				}
			}
		})
	}
}

func TestCloudDiscoveryJSONPreservesPKIDeviceBinding(t *testing.T) {
	const assetID = "00000000-0000-4000-8000-000000000001"
	const deviceID = "00000000-0000-4000-8000-000000000002"
	for _, bound := range []bool{false, true} {
		t.Run(fmt.Sprint(bound), func(t *testing.T) {
			asset := &cloudpbv2.Asset{Id: assetID, Name: "Cloud Thor"}
			if bound {
				deviceName := deviceID
				asset.PkiDeviceName = &deviceName
			}
			row := cloudDiscoveryDevice{cloudAssetMetadata: asset, v2: asset, key: assetID}
			encoded, err := json.Marshal(row.info(nil))
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			if fields["id"] != assetID {
				t.Fatalf("PKI binding changed the Cloud routing ID: %s", encoded)
			}
			if bound && fields["pkiDeviceName"] != deviceID {
				t.Fatalf("Cloud row lost its different PKI device identity: %s", encoded)
			}
			if !bound && fields["pkiDeviceName"] != nil {
				t.Fatalf("older row invented an explicit PKI binding: %s", encoded)
			}
		})
	}
}

type discoveryV1Server struct {
	cloudpb.UnimplementedAssetServiceServer
}

func (s *discoveryV1Server) ListAssets(req *cloudpb.ListAssetsRequest, stream grpc.ServerStreamingServer[cloudpb.ListAssetsResponse]) error {
	return stream.Send(&cloudpb.ListAssetsResponse{Asset: &cloudpb.Asset{Id: 77}, Total: 1})
}

func TestCloudDiscoverJSONLegacy(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	cloudpb.RegisterAssetServiceServer(srv, &discoveryV1Server{})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	auth := fakeAuth(t)
	auth.CloudGRPC = lis.Addr().String()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var callErr error
	out := captureStdout(t, func() { callErr = cloudDiscoverJSON(ctx, auth, false) })
	if callErr != nil {
		t.Fatal(callErr)
	}
	var infos []struct {
		discoverDeviceInfo
		Selector string `json:"selector"`
	}
	if err := json.Unmarshal([]byte(out), &infos); err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].ID != 77 {
		t.Fatalf("unexpected legacy results: %s", out)
	}
	wantSelector := "cloud://" + auth.CloudGRPC + "/org/7/asset/77"
	selector, matched, err := parseCloudDeviceSelector(infos[0].Selector)
	if infos[0].Selector != wantSelector || err != nil || !matched || selector.String() != wantSelector {
		t.Fatalf("discovery lost scoped legacy selector: %q, %v", infos[0].Selector, err)
	}
}

func TestCloudPickerUsesV2AndPreservesUUID(t *testing.T) {
	auth := discoveryV2Auth(t, 1, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	devices, err := fetchCloudDiscoveryDevices(ctx, auth, true)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := pickCloudDiscoveryDevice(ctx, auth, devices[0].key, "")
	if err != nil {
		t.Fatal(err)
	}
	if selected.v2 == nil || selected.key != devices[0].key || selected.legacy != nil {
		t.Fatal("lost UUID or selected legacy API")
	}
	_, err = pickCloudDiscoveryDevice(ctx, auth, "unknown", "")
	if err == nil {
		t.Fatal("selected unrelated asset")
	}
	duplicates := []cloudDiscoveryDevice{selected, selected}
	duplicates[1].key = "other"
	if _, err = resolveCloudDiscoveryDevice(duplicates, selected.GetName()); err == nil {
		t.Fatal("accepted ambiguous name")
	}
	if got, err := resolveCloudDiscoveryDevice(duplicates, selected.key); err != nil || got.key != selected.key {
		t.Fatal("exact UUID did not resolve")
	}
}

// The offline re-query only explains a miss. The legacy path skips seeding
// there too (pickCloudDeviceFromRoster).
func TestUUIDOfflineRequeryDoesNotSeedPins(t *testing.T) {
	auth := discoveryV2Auth(t, 1, false)
	if _, err := pickCloudDiscoveryDevice(context.Background(), auth, "offline-device", ""); !errors.Is(err, errDeviceOffline) {
		t.Fatalf("want an offline device error, got %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.DevicePinFor("online-device"); !ok {
		t.Fatal("online lookup did not seed its roster")
	}
	if pin, ok := cfg.DevicePinFor("offline-device"); ok {
		t.Fatalf("offline re-query seeded a pin: %+v", pin)
	}
}
