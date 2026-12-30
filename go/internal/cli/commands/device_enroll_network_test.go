package commands

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type enrollmentNetworkAgent struct {
	offlineDeviceAgent
	online       atomic.Bool
	probes       atomic.Int32
	wifiConnects atomic.Int32
	wifiWorks    bool
	noAdapter    bool
}

func (a *enrollmentNetworkAgent) GetBuildCapabilities(context.Context, *agentpbv2.GetBuildCapabilitiesRequest) (*agentpbv2.GetBuildCapabilitiesResponse, error) {
	a.probes.Add(1)
	return &agentpbv2.GetBuildCapabilitiesResponse{InternetCheckSupported: true, InternetReachable: a.online.Load()}, nil
}

func (a *enrollmentNetworkAgent) GetWiFiStatus(context.Context, *agentpb.GetWiFiStatusRequest) (*agentpb.GetWiFiStatusResponse, error) {
	if a.noAdapter {
		msg := "no WiFi device found"
		return &agentpb.GetWiFiStatusResponse{ErrorMessage: &msg}, nil
	}
	return &agentpb.GetWiFiStatusResponse{}, nil
}

func (a *enrollmentNetworkAgent) ConnectToWiFi(context.Context, *agentpb.ConnectToWiFiRequest) (*agentpb.ConnectToWiFiResponse, error) {
	a.wifiConnects.Add(1)
	a.online.Store(a.wifiWorks)
	return &agentpb.ConnectToWiFiResponse{Success: a.wifiWorks}, nil
}

// Exercise the enrollment command's transport decision through the agent RPCs.
// Drive the real picker model so its sorting, default row, and Escape all count.
func TestEnrollmentNetworkSelection(t *testing.T) {
	for _, tc := range []struct {
		name                                                              string
		usbErr                                                            error
		online, unknown, oldAgent, noAdapter, noninteractive, json, force bool
		prompt                                                            string
		row                                                               int
		decline, escape, wifiWorks                                        bool
		wantUSB, wantHint                                                 bool
		wantReason                                                        string
		wantErr                                                           error
		probes, connects                                                  int32
	}{
		{name: "device already online", online: true, probes: 1},
		{name: "uncertain older agent keeps optional Wi-Fi", unknown: true, prompt: "wifi", decline: true},
		{name: "USB is the first row", prompt: "menu", wantUSB: true, probes: 1},
		{name: "Wi-Fi connects directly after one choice", prompt: "menu", row: 1, wifiWorks: true, connects: 1, probes: 2},
		{name: "Wi-Fi failed and still offline", prompt: "menu", row: 1, connects: 1, probes: 2, wantErr: cloudenroll.ErrDeviceOffline},
		{name: "cancel row", prompt: "menu", row: 2, probes: 1, wantErr: ErrUserCancelled},
		{name: "escape menu", prompt: "menu", escape: true, probes: 1, wantErr: ErrUserCancelled},
		{name: "only USB", noAdapter: true, prompt: "usb", wantUSB: true, probes: 1},
		{name: "decline USB", noAdapter: true, prompt: "usb", decline: true, probes: 1, wantErr: ErrUserCancelled},
		{name: "no USB capability", oldAgent: true, prompt: "wifi", wifiWorks: true, probes: 2, connects: 1},
		{name: "script sees USB hint", noninteractive: true, wantHint: true, probes: 1, wantErr: cloudenroll.ErrDeviceOffline},
		{name: "JSON never opens picker", json: true, wantHint: true, probes: 1, wantErr: cloudenroll.ErrDeviceOffline},
		{name: "USB-capable agent over LAN", usbErr: status.Error(codes.PermissionDenied, "requires USB"), noninteractive: true, probes: 1, wantErr: cloudenroll.ErrDeviceOffline},
		{name: "no USB hint on old agent", noninteractive: true, oldAgent: true, probes: 1, wantErr: cloudenroll.ErrDeviceOffline},
		{name: "force USB even when online", force: true, online: true, wantUSB: true},
		{name: "agent refuses USB, Wi-Fi offered", usbErr: status.Error(codes.FailedPrecondition, "previous attempt requires coordinated recovery"), prompt: "wifi", wifiWorks: true, probes: 2, connects: 1},
		{name: "agent refuses USB in a script", usbErr: status.Error(codes.FailedPrecondition, "invalid baked ACME enrollment file retained"), noninteractive: true, probes: 1, wantErr: cloudenroll.ErrDeviceOffline, wantReason: "USB enrollment is unavailable: invalid baked ACME enrollment file retained"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setInteractive(t, !tc.noninteractive)
			oldJSON := jsonOutput
			t.Cleanup(func() { jsonOutput = oldJSON })
			jsonOutput = tc.json

			board := &enrollmentNetworkAgent{wifiWorks: tc.wifiWorks, noAdapter: tc.noAdapter}
			board.online.Store(tc.online)
			conn, _ := enrollmentServers(t, &oidcEnrollmentServer{}, &acmeProvisioningServer{usb: !tc.oldAgent, preflightErr: tc.usbErr}, func(s *grpc.Server) {
				if !tc.unknown {
					agentpbv2.RegisterWendyBuildServiceServer(s, board)
				}
				agentpb.RegisterWendyAgentServiceServer(s, board)
			})
			conn.AgentService = agentpb.NewWendyAgentServiceClient(conn.Conn)

			pick, confirm, wifi, ssid, password := pickEnrollmentNetwork, confirmEnrollmentUSB, confirmEnrollmentWifiFn, pickEnrollmentWifiFn, promptWifiPassword
			t.Cleanup(func() {
				pickEnrollmentNetwork, confirmEnrollmentUSB, confirmEnrollmentWifiFn, pickEnrollmentWifiFn, promptWifiPassword = pick, confirm, wifi, ssid, password
			})
			var prompts []string
			pickEnrollmentNetwork = func(title string, items []tui.PickerItem) (string, error) {
				prompts = append(prompts, "menu")
				var model tea.Model = tui.NewPickerWithTitle(title)
				model, _ = model.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
				model, _ = model.Update(tui.PickerAddMsg{Items: items})
				model, _ = model.Update(tui.PickerDoneMsg{})
				view := model.View()
				for _, item := range items {
					if !strings.Contains(view, item.Name) {
						t.Fatalf("menu label %q is cut off:\n%s", item.Name, view)
					}
				}
				t.Logf("Enrollment menu:\n%s", strings.TrimSpace(view))
				for range tc.row {
					model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
				}
				key := tea.KeyEnter
				if tc.escape {
					key = tea.KeyEsc
				}
				model, _ = model.Update(tea.KeyMsg{Type: key})
				picker := model.(tui.PickerModel)
				if picker.Cancelled() {
					return "", ErrUserCancelled
				}
				return picker.Selected().Value.(string), nil
			}
			confirmEnrollmentUSB = func() (bool, error) { prompts = append(prompts, "usb"); return !tc.decline, nil }
			confirmEnrollmentWifiFn = func() (bool, error) { prompts = append(prompts, "wifi"); return !tc.decline, nil }
			pickEnrollmentWifiFn = func(context.Context, *SelectedDevice) (string, error) { return "lab-wifi", nil }
			promptWifiPassword = func(string) (string, error) { return "", nil }

			network := &enrollmentNetwork{useUSB: tc.force}
			ctx := context.WithValue(t.Context(), enrollmentNetworkKey{}, network)
			route, err := resolveEnrollmentNetwork(ctx, conn, "https://203.0.113.10/"+testOperatorTenant+"/acme/directory")
			if !errors.Is(err, tc.wantErr) || (route != nil) != tc.wantUSB || network.useUSB != tc.wantUSB {
				t.Fatalf("route=%v, selected USB=%v, err=%v", route, network.useUSB, err)
			}
			if !slices.Equal(prompts, strings.Fields(tc.prompt)) || board.probes.Load() != tc.probes || board.wifiConnects.Load() != tc.connects {
				t.Fatalf("prompts=%v, probes=%d, Wi-Fi attempts=%d", prompts, board.probes.Load(), board.wifiConnects.Load())
			}
			if got := err != nil && strings.Contains(err.Error(), "--offline"); got != tc.wantHint {
				t.Fatalf("USB hint = %v in %v", got, err)
			}
			if tc.wantReason != "" && !strings.Contains(err.Error(), tc.wantReason) {
				t.Fatalf("error %q does not explain %q", err, tc.wantReason)
			}
		})
	}
}
