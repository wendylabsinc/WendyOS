package commands

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/remotehost"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

// TestServiceBuildSpecRepositoryMatchesDeployedImage is the contract that makes
// a remote multi-service build a deploy rather than a build.
//
// The build host pushes to PushTarget.Repository; runMultiServiceWithAgent then
// creates the container from localhost:<port>/<app>-<service>:latest. Nothing
// checks that those two agree at run time — a mismatch builds successfully,
// delivers an image nobody reads, and starts the container from whatever older
// image still holds the expected name. So they are asserted to agree here,
// against the literal format createService uses.
func TestServiceBuildSpecRepositoryMatchesDeployedImage(t *testing.T) {
	const (
		appID   = "CokeDetector"
		service = "Inference"
		regPort = 5000
	)
	base := &agentpbv2.PushTarget{AssetUuid: "00000000-0000-4000-8000-000000000041", RegistryPort: regPort, AgentPort: 50052}

	spec := remotehost.ServiceSpec(base, serviceImageRepo(appID, service), "linux/arm64", "Dockerfile.generated", nil, chunkingAuto, nil)

	deployed := fmt.Sprintf("localhost:%d/%s-%s:latest", regPort,
		strings.ToLower(appID), strings.ToLower(service))
	pushed := fmt.Sprintf("localhost:%d/%s", spec.GetPushTarget().GetRegistryPort(), spec.GetPushTarget().GetRepository())
	if pushed != deployed {
		t.Fatalf("build host pushes %q but the deploy creates from %q", pushed, deployed)
	}
}

// The push target's identity must be copied from the one resolved target, not
// re-derived: a wrong asset id delivers someone else's device, and a zero agent
// port makes the build host fall back to its own configured default.
func TestServiceBuildSpecCarriesTargetIdentity(t *testing.T) {
	base := &agentpbv2.PushTarget{AssetUuid: "00000000-0000-4000-8000-000000000007", RegistryPort: 5000, AgentPort: 50052}

	spec := remotehost.ServiceSpec(base, "app-web", "linux/arm64", "Dockerfile", nil, chunkingAuto, nil)

	got := spec.GetPushTarget()
	if got.GetAssetUuid() != base.GetAssetUuid() || got.GetAgentPort() != base.GetAgentPort() || got.GetRegistryPort() != base.GetRegistryPort() {
		t.Fatalf("push target = %+v, want the resolved target's identity %+v", got, base)
	}
	// One service, one target: push_targets is the fleet field and an agent that
	// predates it would see an empty spec and deliver nowhere.
	if len(spec.GetPushTargets()) != 0 {
		t.Fatalf("push_targets = %v, want the single-target field only", spec.GetPushTargets())
	}
}

// Each service must get its OWN build-context directory on the build host.
// AppId is the only thing that selects it, BuildImage clears and re-extracts it
// under a lock, so a group sharing one id would serialise its services and
// re-transfer every context on every build.
func TestServiceBuildSpecScopesContextPerService(t *testing.T) {
	base := &agentpbv2.PushTarget{AssetUuid: "00000000-0000-4000-8000-000000000001"}

	web := remotehost.ServiceSpec(base, "app-web", "linux/arm64", "Dockerfile", nil, chunkingAuto, nil)
	worker := remotehost.ServiceSpec(base, "app-worker", "linux/arm64", "Dockerfile", nil, chunkingAuto, nil)

	if web.GetAppId() == worker.GetAppId() {
		t.Fatalf("both services build under app id %q; each needs its own context directory", web.GetAppId())
	}
	if web.GetAppId() != "app-web" {
		t.Fatalf("app id = %q, want the per-service repo", web.GetAppId())
	}
}

// --chunking must mean the same thing for a service of a group as it does for a
// single-service app: the flag is carried to the build host, not reinterpreted.
func TestServiceBuildSpecCarriesChunkingMode(t *testing.T) {
	base := &agentpbv2.PushTarget{AssetUuid: "00000000-0000-4000-8000-000000000001"}
	for _, mode := range []string{chunkingAuto, chunkingForce, chunkingOff, ""} {
		spec := remotehost.ServiceSpec(base, "app-web", "linux/arm64", "Dockerfile", nil, mode, nil)
		if got, want := spec.GetChunking(), remotehost.ChunkingMode(mode); got != want {
			t.Fatalf("--chunking=%q sent as %v, want %v", mode, got, want)
		}
	}
}

// A fleet deploy of a service group must be refused rather than narrowed to the
// primary: the group lifecycle is orchestrated against one connection, so the
// extra devices would be silently dropped after a successful-looking run.
func TestRejectMultiServiceFleetRun(t *testing.T) {
	if err := rejectMultiServiceFleetRun(runOptions{}); err != nil {
		t.Fatalf("single-device run refused: %v", err)
	}
	err := rejectMultiServiceFleetRun(runOptions{fleetDevices: []string{"ccr2", "ccr3"}})
	if err == nil {
		t.Fatal("fleet run of a service group accepted; the extra devices would be dropped")
	}
	for _, name := range []string{"ccr2", "ccr3"} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("got %v, want the dropped device %s named", err, name)
		}
	}
}

// appRepository is what a single-service app's remote build pushes to, and it
// must keep matching localRegistryReference's <app>:latest — the same
// build-pushes-here/deploy-reads-there pair asserted above, for the path that
// already worked.
func TestAppRepositoryIsLowercasedAppLatest(t *testing.T) {
	if got, want := remotehost.Repository("MyApp"), "myapp:latest"; got != want {
		t.Fatalf("appRepository = %q, want %q", got, want)
	}
}

// A fingerprint recorded by an earlier local build must not silently bypass a
// requested build host. Watch-mode preservation is added after this decision,
// so returning an independent empty map also lets watch add its own skips
// without mutating the persistent set.
func TestServiceBuildSkipsRemoteDiscardsPersistentFingerprints(t *testing.T) {
	persistent := map[string]bool{"api": true}
	if got := serviceBuildSkips("", persistent); !got["api"] {
		t.Fatal("local build lost its content-verified skip")
	}

	remote := serviceBuildSkips("spark-office", persistent)
	if remote["api"] {
		t.Fatal("remote build reused a fingerprint from an earlier local build")
	}
	remote["watch-preserved"] = true
	if persistent["watch-preserved"] {
		t.Fatal("remote watch skip map aliases the persistent skip map")
	}
}

// Once a remote build is attempted, the preceding local-build fingerprint no
// longer proves what :latest refers to. A failed RPC may have delivered content
// before reporting its error, so only watch-preserved services are safe to keep.
func TestInvalidateRemoteServiceDeployFingerprints(t *testing.T) {
	isolateFingerprintCache(t)

	const (
		appID     = "group"
		deviceKey = "device"
	)
	services := map[string]*appconfig.ServiceConfig{
		"delivered": {},
		"failed":    {},
		"preserved": {},
	}
	for _, name := range []string{"delivered", "failed", "preserved"} {
		imagebuild.SaveDeployFingerprint(serviceFingerprintKey(appID, name), deviceKey, imagebuild.DeployFingerprint{
			InputHash:    name + "-hash",
			LayerDiffIDs: []string{"sha256:" + name},
		})
	}

	invalidateRemoteServiceDeployFingerprints(
		appID,
		deviceKey,
		services,
		map[string]bool{"preserved": true},
	)

	for _, name := range []string{"delivered", "failed"} {
		if _, ok := imagebuild.LoadDeployFingerprint(serviceFingerprintKey(appID, name), deviceKey); ok {
			t.Fatalf("remote build attempt for %s retained the preceding local fingerprint", name)
		}
	}
	for _, name := range []string{"preserved"} {
		fp, ok := imagebuild.LoadDeployFingerprint(serviceFingerprintKey(appID, name), deviceKey)
		if !ok || fp.InputHash != name+"-hash" || !slices.Equal(fp.LayerDiffIDs, []string{"sha256:" + name}) {
			t.Fatalf("%s fingerprint = %+v, present %v; want last known-good fingerprint retained", name, fp, ok)
		}
	}
}

// A fatal remote-build error must invalidate fingerprints before the run
// returns, while retaining services the run never selected for rebuilding.
func TestRunMultiServiceRemoteBuildErrorInvalidatesFingerprints(t *testing.T) {
	for _, buildErr := range []error{context.Canceled, errors.New("build host disconnected")} {
		t.Run(buildErr.Error(), func(t *testing.T) {
			setTempConfig(t, &config.Config{})
			isolateFingerprintCache(t)
			t.Setenv("WENDY_AGENT_SOCKET", "")
			t.Setenv("WENDY_PUSH_SKIP", "1")

			const appID = "group"
			appCfg := &appconfig.AppConfig{
				AppID: appID,
				Services: map[string]*appconfig.ServiceConfig{
					"selected":   {Context: "selected", DependsOn: []string{"preserved"}},
					"preserved":  {Context: "preserved"},
					"unselected": {Context: "unselected"},
				},
			}
			cwd := t.TempDir()
			for name := range appCfg.Services {
				writeFile(t, cwd, name+"/Dockerfile", "FROM scratch\n")
			}
			originalHasher := cliBuilder.Hash
			t.Cleanup(func() { cliBuilder.Hash = originalHasher })
			cliBuilder.Hash = func(_, _, _, _ string, _ map[string]string, _ []string) (string, error) {
				return "current-build-input", nil
			}

			publicKey := "target-device"
			version := &agentpb.GetAgentVersionResponse{Os: "linux", CpuArchitecture: "arm64", PublicKey: &publicKey}
			deviceKey := deviceFingerprintKey(version)
			conn := &grpcclient.AgentConnection{
				ProvisioningService: unprovisionedDevice{},
				ContainerService: &fastPathContainerClient{
					appName: multiServiceContainerName(appID, "preserved"),
					state:   agentpb.AppRunningState_RUNNING,
				},
			}
			conn.CacheAgentVersion(version)
			for name := range appCfg.Services {
				imagebuild.SaveDeployFingerprint(serviceFingerprintKey(appID, name), deviceKey, imagebuild.DeployFingerprint{
					InputHash:    name + "-previous-input",
					LayerDiffIDs: []string{"sha256:" + name},
				})
			}

			opts := runOptions{
				buildHost:  "cloud://cloud.example:443/org/7/asset/42",
				service:    "selected",
				watchState: &watchDeployState{hashes: map[string]string{}},
			}
			envs := effectiveServiceEnvs(appCfg, appCfg.Services, opts.env)
			desiredHash, err := multiServiceWatchHash("current-build-input",
				multiServiceCreateConfig(appCfg, "preserved", appCfg.Services["preserved"]),
				envs["preserved"], resolveRestartPolicy(opts))
			if err != nil {
				t.Fatal(err)
			}
			opts.watchState.record(watchServiceKey(deviceKey, appID, "preserved"), desiredHash)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			originalConnect := connectCloudDeviceSelectorFn
			t.Cleanup(func() { connectCloudDeviceSelectorFn = originalConnect })
			attempted := false
			connectCloudDeviceSelectorFn = func(context.Context, cloudDeviceSelector) (*SelectedDevice, error) {
				attempted = true
				if errors.Is(buildErr, context.Canceled) {
					cancel()
				}
				return nil, buildErr
			}

			if err := runMultiServiceWithAgent(ctx, conn, cwd, appCfg, opts); !errors.Is(err, buildErr) {
				t.Fatalf("run error = %v, want %v", err, buildErr)
			}
			if !attempted {
				t.Fatal("run did not attempt the remote build")
			}
			if _, ok := imagebuild.LoadDeployFingerprint(serviceFingerprintKey(appID, "selected"), deviceKey); ok {
				t.Fatal("fatal remote build error retained the selected service's old fingerprint")
			}
			for _, name := range []string{"preserved", "unselected"} {
				fp, ok := imagebuild.LoadDeployFingerprint(serviceFingerprintKey(appID, name), deviceKey)
				if !ok || fp.InputHash != name+"-previous-input" || !slices.Equal(fp.LayerDiffIDs, []string{"sha256:" + name}) {
					t.Fatalf("%s fingerprint = %+v, present %v; want previous fingerprint retained", name, fp, ok)
				}
			}
		})
	}
}

// unprovisionedDevice reports a device without Cloud enrollment, so a deploy
// needs no registry client certificate.
type unprovisionedDevice struct {
	agentpb.WendyProvisioningServiceClient
}

func (unprovisionedDevice) IsProvisioned(context.Context, *agentpb.IsProvisionedRequest, ...grpc.CallOption) (*agentpb.IsProvisionedResponse, error) {
	return &agentpb.IsProvisionedResponse{}, nil
}
