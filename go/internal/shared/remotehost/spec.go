package remotehost

import (
	"fmt"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// CheckFleet refuses a fleet build against a build host that
// would silently drop the extra devices.
//
// proto3 discards unknown fields, so an agent predating push_targets receives a
// spec whose fleet it cannot see and whose single target is empty. It would
// build and deliver nowhere while this CLI reported a fleet deploy. Refusing is
// the only safe answer: degrading to the first device would deploy to one
// machine and claim several, which is worse than an error and invisible.
func CheckFleet(host string, resp *agentpbv2.GetBuildCapabilitiesResponse, deviceCount int) error {
	if deviceCount <= 1 || resp.GetMultiTargetDelivery() {
		return nil
	}
	return fmt.Errorf("build host %s cannot deliver one build to several devices; update its agent, or deploy to one device at a time", host)
}

// CheckChunking refuses force and auto against a build host
// whose agent predates chunked delivery.
//
// force would be silently discarded there — the host would push through the
// registry, the exact fallback force exists to forbid. auto used to accept
// that fallback with a notice, but the registry route rarely completes from a
// build host: the mesh cannot reach the device's registry port, so the build
// succeeded and every delivery failed with an error naming the device
// (WDY-3093). Refusing up front replaces that dead end with the command that
// fixes it. off stays allowed: it is an explicit request for the registry
// route, which can work when the host reaches the device directly rather
// than over the mesh.
func CheckChunking(host string, resp *agentpbv2.GetBuildCapabilitiesResponse, mode string) error {
	if resp.GetChunkDelivery() || mode == "off" {
		return nil
	}
	if mode == "force" {
		return fmt.Errorf("build host %s predates chunked delivery, so --chunking=force cannot be honoured there; update its agent (wendy device update --device %s)", host, host)
	}
	return fmt.Errorf("build host %s predates chunked delivery, which remote builds need: its registry fallback cannot reach the device over the wendy net, so the build would succeed and the delivery fail; update its agent (wendy device update --device %s), or pass --chunking=off to attempt the registry route anyway", host, host)
}

// ChunkingMode carries --chunking to the build host, so the flag means the
// same thing whichever machine delivers the image. Empty is auto, as locally.
func ChunkingMode(mode string) agentpbv2.ChunkingMode {
	switch mode {
	case "force":
		return agentpbv2.ChunkingMode_CHUNKING_MODE_FORCE
	case "off":
		return agentpbv2.ChunkingMode_CHUNKING_MODE_OFF
	default:
		return agentpbv2.ChunkingMode_CHUNKING_MODE_AUTO
	}
}

// ServiceSpec is one service's build, addressed to the build host.
//
// Split out as a pure function because the two names in it are the ones that
// go wrong silently. The repository must be the reference the deploy path then
// creates the container from, or the build succeeds, the image lands under a
// name nobody reads, and the container starts from whatever stale image still
// holds the expected one.
//
// AppId carries the per-service repo rather than the app id. On the build host
// AppId selects nothing but the stable context directory, which BuildImage
// clears and re-extracts under a per-directory lock: one id for the whole group
// would serialise every service behind the others and hand each build a
// directory the previous service had just overwritten, so BuildKit's
// local-source cache would be invalidated on every single build. A name per
// service gives each its own directory and its own cache, and it is the same
// <app>-<service> identity the images already carry.
func ServiceSpec(
	base *agentpbv2.PushTarget,
	repo, platform, dockerfile string,
	buildArgs map[string]string,
	chunking string,
	manifest *agentpbv2.ChunkManifest,
) *agentpbv2.BuildSpec {
	return imageSpec(repo, platform, dockerfile, buildArgs, chunking, manifest, []*agentpbv2.PushTarget{{
		AssetUuid: base.GetAssetUuid(), RegistryPort: base.GetRegistryPort(), Repository: repo + ":latest", AgentPort: base.GetAgentPort(),
	}})
}

func imageSpec(app, platform, file string, args map[string]string, chunking string, manifest *agentpbv2.ChunkManifest, targets []*agentpbv2.PushTarget) *agentpbv2.BuildSpec {
	spec := &agentpbv2.BuildSpec{
		AppId: app, Platform: platform, Context: manifest, Chunking: ChunkingMode(chunking),
		Definition: &agentpbv2.BuildSpec_DockerfileBuild{DockerfileBuild: &agentpbv2.DockerfileBuild{Dockerfile: file, BuildArgs: args}},
	}
	// Agents predating the fleet field only understand PushTarget.
	if len(targets) == 1 {
		spec.PushTarget = targets[0]
	} else {
		spec.PushTargets = targets
	}
	return spec
}
