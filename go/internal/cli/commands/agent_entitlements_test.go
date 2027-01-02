package commands

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func agentKnowing(types ...string) *agentpb.GetAgentVersionResponse {
	return &agentpb.GetAgentVersionResponse{Version: "2026.10.01-120000", Os: "linux", CpuArchitecture: "arm64", EntitlementTypes: types}
}

func appUsing(types ...string) *appconfig.AppConfig {
	cfg := &appconfig.AppConfig{AppID: "app", Platform: "linux"}
	for _, t := range types {
		cfg.Entitlements = append(cfg.Entitlements, appconfig.Entitlement{Type: t})
	}
	return cfg
}

func TestAgentEntitlementsRefusesATypeTheAgentDoesNotKnow(t *testing.T) {
	err := checkAgentEntitlements(agentKnowing("network", "camera"), appUsing("network", "episode-write"))
	if ErrorClass(err) != "project_target_mismatch" {
		t.Fatalf("err = %v (class %q), want a project_target_mismatch refusal", err, ErrorClass(err))
	}
	msg := err.Error()
	if !strings.Contains(msg, `"episode-write"`) || strings.Contains(msg, `"network"`) || !strings.Contains(msg, "2026.10.01-120000") {
		t.Fatalf("message should name only the unknown type and the agent version: %q", msg)
	}
	// The MCP run tool recognizes the refusal by this phrase (runRefusals in
	// package mcp).
	if !strings.HasPrefix(msg, "the device's agent does not support") {
		t.Fatalf("message no longer starts with the phrase the MCP run tool matches: %q", msg)
	}
	if steps := strings.Join(NextSteps(err), "\n"); !strings.Contains(steps, "wendy device update") {
		t.Fatalf("next steps = %q, want the device update", steps)
	}
}

func TestCheckAgentEntitlementsDeviceNeedsNewImage(t *testing.T) {
	err := checkAgentEntitlements(agentKnowing("network"), appUsing(appconfig.EntitlementDevice))
	if err == nil || !strings.Contains(err.Error(), "needs a WendyOS image with driver device support") {
		t.Fatalf("err = %v, want the driver device support refusal", err)
	}
	if steps := strings.Join(NextSteps(err), "\n"); !strings.Contains(steps, "wendy os update") || strings.Contains(steps, "wendy device update") {
		t.Fatalf("next steps = %q, want the OS update and no agent update", steps)
	}
}

func TestAgentEntitlementsArduinoBridgeNamesTheBoardNotTheAgent(t *testing.T) {
	for _, tc := range []struct{ deviceType, reason, fix string }{
		{"raspberrypi5", "needs an Arduino UNO Q", "Run it on an Arduino UNO Q"},
		{arduinoUnoQDeviceType, "needs a WendyOS with Arduino's router", "wendy os update"},
	} {
		resp := agentKnowing("network")
		resp.DeviceType = &tc.deviceType
		err := checkAgentEntitlements(resp, appUsing(appconfig.EntitlementArduinoBridge))
		if err == nil || !strings.HasPrefix(err.Error(), "the device's agent does not support") || !strings.Contains(err.Error(), tc.reason) {
			t.Fatalf("%s: err = %v, want the MCP-matched refusal saying %q", tc.deviceType, err, tc.reason)
		}
		steps := strings.Join(NextSteps(err), "\n")
		if !strings.Contains(steps, tc.fix) || strings.Contains(steps, "wendy device update") {
			t.Fatalf("%s: next steps = %q, want %q and no agent update", tc.deviceType, steps, tc.fix)
		}
	}
}

func TestAgentEntitlementsArduinoBridgeWithAnotherUnknownTypeSuggestsTheUpdate(t *testing.T) {
	resp := agentKnowing("network")
	pi := "raspberrypi5"
	resp.DeviceType = &pi
	err := checkAgentEntitlements(resp, appUsing(appconfig.EntitlementArduinoBridge, "episode-write"))
	if steps := strings.Join(NextSteps(err), "\n"); !strings.Contains(steps, "wendy device update") {
		t.Fatalf("next steps = %q, want the device update for episode-write", steps)
	}
}

func TestAgentEntitlementsNamesEachUnknownTypeOnce(t *testing.T) {
	err := checkAgentEntitlements(agentKnowing("network"),
		appUsing("episode-write", "network"), appUsing("data-read", "episode-write"))
	if err == nil {
		t.Fatal("no refusal")
	}
	msg := err.Error()
	if !strings.Contains(msg, `"data-read", "episode-write"`) || strings.Count(msg, "episode-write") != 1 {
		t.Fatalf("want each unknown type once, in order: %q", msg)
	}
}

func TestAgentEntitlementsPassesWhenTheAgentKnowsEveryType(t *testing.T) {
	if err := checkAgentEntitlements(agentKnowing("network", "camera"), appUsing("camera"), appUsing()); err != nil {
		t.Fatalf("refused: %v", err)
	}
}

// Agents predating the report list nothing; they cannot be checked.
func TestAgentEntitlementsSkipsAnAgentThatDoesNotReportThem(t *testing.T) {
	if err := checkAgentEntitlements(agentKnowing(), appUsing("episode-write")); err != nil {
		t.Fatalf("refused on an agent with no report: %v", err)
	}
}

func TestRunRefusesAnEntitlementTheAgentDoesNotKnow(t *testing.T) {
	isolateFingerprintCache(t)
	fakeAllBuildDisks(t, 100<<30)
	failDockerUse(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := appUsing("camera")
	opts := runOptions{detach: true}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn := &grpcclient.AgentConnection{ContainerService: &fastPathContainerClient{appName: cfg.AppID, state: agentpb.AppRunningState_STOPPED}}
	conn.CacheAgentVersion(agentKnowing("network"))

	err := runWithAgentRecorded(ctx, conn, dir, cfg, opts, newDeployMetrics(opts))
	if ErrorClass(err) != "project_target_mismatch" || !strings.Contains(err.Error(), `"camera"`) {
		t.Fatalf("err = %v (class %q), want a refusal naming camera", err, ErrorClass(err))
	}
	cfg.Entitlements = []appconfig.Entitlement{{Type: "network", Mode: "virtual"}}
	err = runWithAgentRecorded(ctx, conn, dir, cfg, opts, newDeployMetrics(opts))
	if ErrorClass(err) != "project_target_mismatch" || !strings.Contains(err.Error(), "Update the agent on that device") {
		t.Fatalf("virtual on an older target must fail before a build: %v", err)
	}
	if err := checkFleetTarget(ctx, "second", conn, "linux/arm64", cfg); ErrorClass(err) != "project_target_mismatch" || !strings.Contains(strings.Join(NextSteps(err), " "), "--device second device update") {
		t.Fatalf("missing update advice for additional deployment target: %v", err)
	}

}

func TestRunNetworkMigrationDiagnostics(t *testing.T) {
	cfg := func(name, mode string) *appconfig.AppConfig {
		return &appconfig.AppConfig{AppID: "app", ServiceName: name, Entitlements: []appconfig.Entitlement{{Type: "network", Mode: mode}}}
	}
	old := agentKnowing("network")
	err := checkRunNetworkModes(old, "test-target", cfg("api", "virtual"))
	if ErrorClass(err) != "project_target_mismatch" || !strings.Contains(err.Error(), "app_api") || !strings.Contains(err.Error(), old.Version) || !strings.Contains(strings.Join(NextSteps(err), " "), "wendy --device test-target device update") {
		t.Fatalf("old target: %v %v", err, NextSteps(err))
	}
	oldWarning := captureStderr(t, func() { err = checkRunNetworkModes(old, "", cfg("api", "mesh"), cfg("client", "bridge")) })
	if err != nil || oldWarning != "" {
		t.Fatalf("legacy agent: %v %q", err, oldWarning)
	}
	capable := agentKnowing("network")
	capable.Featureset = []string{appconfig.VirtualNetworkFeature}
	warnings := captureStderr(t, func() {
		err = checkRunNetworkModes(capable, "", cfg("new", "virtual"), cfg("api", "mesh"), cfg("client", "bridge"), cfg("other", "bridge"))
	})
	if err != nil || strings.Contains(warnings, "app_new") || strings.Count(warnings, "deprecated") != 2 {
		t.Fatalf("%v %s", err, warnings)
	}
	for _, fragment := range []string{`"mesh"`, `"bridge"`, `"mode": "virtual"`, `"internet": true`, `"internet": false`, "app_client", "app_api", "app_other"} {
		if !strings.Contains(warnings, fragment) {
			t.Errorf("missing %q in %s", fragment, warnings)
		}
	}
}

func TestComposeVirtualCompanionOwnsPublication(t *testing.T) {
	companion := &appconfig.AppConfig{AppID: "app", Entitlements: []appconfig.Entitlement{{Type: "network", Mode: "virtual"}}}
	for _, svc := range []composeService{{NetworkMode: "bridge"}, {Ports: []string{"8080:80"}}} {
		cfgs, _, err := buildComposeServiceConfigs("app", &composeConfig{Services: map[string]composeService{"api": svc}}, companion)
		if err != nil {
			t.Fatal(err)
		}
		ents := cfgs["api"].Entitlements
		if len(ents) != 1 || ents[0].Mode != "virtual" || len(ents[0].Ports) != 0 {
			t.Fatalf("%+v", ents)
		}
	}
	_, _, err := buildComposeServiceConfigs("app", &composeConfig{Services: map[string]composeService{"api": {NetworkMode: "host"}}}, companion)
	if err == nil {
		t.Fatal("conflicting host and virtual accepted")
	}
}

// An agent that supports virtual networks but not publish, browse or host
// exposure would ignore those rules; the CLI refuses before building.
func TestRunNetworkRulesNeedServiceDiscoveryAgent(t *testing.T) {
	ruled := func(network appconfig.Entitlement) *appconfig.AppConfig {
		network.Type, network.Mode = "network", "virtual"
		return &appconfig.AppConfig{AppID: "app", Entitlements: []appconfig.Entitlement{network}}
	}
	browse := appconfig.Entitlement{}
	browse.Browse = []appconfig.BrowseRule{{Service: "_http._tcp"}}
	publish := appconfig.Entitlement{}
	publish.Publish = []appconfig.PublishRule{{Service: "_http._tcp"}}
	exposed := appconfig.Entitlement{Ports: []appconfig.PortMapping{{Host: 18080, Container: 8080, Expose: []string{"host"}}}}
	bound := appconfig.Entitlement{Ports: []appconfig.PortMapping{{Host: 18080, Container: 8080, BindAddress: "0.0.0.0", Expose: []string{"host"}}}}
	plain := appconfig.Entitlement{Ports: []appconfig.PortMapping{{Host: 18080, Container: 8080}}}

	virtualOnly := agentKnowing("network")
	virtualOnly.Featureset = []string{appconfig.VirtualNetworkFeature}
	for name, network := range map[string]appconfig.Entitlement{"browse": browse, "publish": publish, "expose": exposed, "bindAddress": bound} {
		err := checkRunNetworkModes(virtualOnly, "test-target", ruled(network))
		if ErrorClass(err) != "project_target_mismatch" || !strings.Contains(strings.Join(NextSteps(err), " "), "wendy --device test-target device update") {
			t.Errorf("%s on an agent without service discovery: %v %v", name, err, NextSteps(err))
		}
	}
	if err := checkRunNetworkModes(virtualOnly, "", ruled(plain)); err != nil {
		t.Fatalf("plain virtual ports refused: %v", err)
	}
	full := agentKnowing("network")
	full.Featureset = []string{appconfig.VirtualNetworkFeature, appconfig.ServiceDiscoveryFeature}
	for name, network := range map[string]appconfig.Entitlement{"browse": browse, "publish": publish, "expose": exposed} {
		if err := checkRunNetworkModes(full, "", ruled(network)); err != nil {
			t.Errorf("%s refused on a capable agent: %v", name, err)
		}
	}
}
