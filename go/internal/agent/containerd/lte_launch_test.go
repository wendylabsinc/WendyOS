package containerd

import (
	"context"
	"errors"
	"slices"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"go.uber.org/zap"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Synthetic verifier results: digest -> the Wendy product its signature names.
// No signature format is implied; only the verifier's yes or no matters here.
type syntheticLTEVerifier struct {
	signed map[string]string
	calls  []string
}

func (v *syntheticLTEVerifier) VerifyLTEApp(_ context.Context, appID, serviceName, digest string) error {
	v.calls = append(v.calls, appID+"/"+serviceName+"@"+digest)
	if v.signed[digest] != "wendy-lte-service" {
		return errors.New("not signed as wendy-lte-service")
	}
	return nil
}

const (
	lteSigned   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	lteUnsigned = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	lteOther    = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

var (
	bothCapabilities = []string{services.SystemAPICapabilityNotifications, services.SystemAPICapabilityLTEModem}
	notificationOnly = []string{services.SystemAPICapabilityNotifications}
)

func TestGateLTEGrantsOnlyAVerifiedLaunch(t *testing.T) {
	v := &syntheticLTEVerifier{signed: map[string]string{lteSigned: "wendy-lte-service", lteOther: "wendy-other-service"}}
	c := &Client{logger: zap.NewNop(), lteAppVerifier: v}
	ctx := context.Background()
	for _, tc := range []struct {
		name               string
		app                string
		created, installed string
		launch             error
		want               []string
	}{
		{"verified launch", "dev.example.lte", lteSigned, lteSigned, nil, bothCapabilities},
		{"unsigned image, same app ID", "dev.example.lte", lteUnsigned, lteUnsigned, nil, notificationOnly},
		{"signed as another Wendy product", "dev.example.lte", lteOther, lteOther, nil, notificationOnly},
		{"a second app claiming LTE", "dev.example.claimant", lteUnsigned, lteUnsigned, nil, notificationOnly},
		{"stale label: installed image replaced", "dev.example.lte", lteSigned, lteUnsigned, nil, notificationOnly},
		{"image no longer installed", "dev.example.lte", lteSigned, "", nil, notificationOnly},
		{"no recorded image", "dev.example.lte", "", "", nil, notificationOnly},
		{"verified image, launch overridden", "dev.example.lte", lteSigned, lteSigned, errors.New("env"), notificationOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := c.gateLTE(ctx, tc.app, "wendy-lte-service", tc.created, tc.installed, tc.launch, bothCapabilities)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	if !slices.Contains(v.calls, "dev.example.lte/wendy-lte-service@"+lteSigned) {
		t.Fatalf("verifier saw %v", v.calls)
	}
	// Notifications alone never consult the verifier.
	before := len(v.calls)
	if got := c.gateLTE(ctx, "dev.example.ui", "", "", "", errors.New("x"), notificationOnly); !slices.Equal(got, notificationOnly) || len(v.calls) != before {
		t.Fatalf("notification-only app: %v, %d calls", got, len(v.calls)-before)
	}
	// Without a verifier nothing is verified.
	if got := (&Client{logger: zap.NewNop()}).gateLTE(ctx, "dev.example.lte", "wendy-lte-service", lteSigned, lteSigned, nil, bothCapabilities); !slices.Equal(got, notificationOnly) {
		t.Fatalf("no verifier: %v", got)
	}
}

func TestLTELaunchMustBeTheImagesOwn(t *testing.T) {
	image := ocispec.ImageConfig{
		Entrypoint: []string{"/usr/bin/wendy-lte-service"},
		Cmd:        []string{"--serve"},
		Env:        []string{"PATH=/usr/bin:/bin", "LTE_MODE=auto"},
		WorkingDir: "/srv",
	}
	own := func() lteLaunch {
		return lteLaunch{
			args: []string{"/usr/bin/wendy-lte-service", "--serve"},
			env: []string{"PATH=/usr/bin:/bin", "LTE_MODE=auto", "TERM=xterm",
				"WENDY_APP_ID=dev.example.lte", "WENDY_SYSTEM_SOCKET=/run/wendy/system/system.sock", "OTEL_SERVICE_NAME=dev.example.lte"},
			cwd:          "/srv",
			mountSources: []string{"/var/lib/wendy/app-system/0123", "/dev/ttyUSB2"},
		}
	}
	if err := own().problem(image); err != nil {
		t.Fatalf("the image's own launch: %v", err)
	}
	for name, change := range map[string]func(*lteLaunch){
		"command changed":           func(l *lteLaunch) { l.args = []string{"/bin/sh", "-c", "cat /run/wendy/system/system.sock"} },
		"arguments added":           func(l *lteLaunch) { l.args = append(l.args, "--debug") },
		"working directory":         func(l *lteLaunch) { l.cwd = "/tmp" },
		"preload injected":          func(l *lteLaunch) { l.env = append(l.env, "LD_PRELOAD=/data/hook.so") },
		"image variable overridden": func(l *lteLaunch) { l.env = append(l.env, "LTE_MODE=manual") },
		"variable added":            func(l *lteLaunch) { l.env = append(l.env, "PYTHONPATH=/data") },
		"persistent volume":         func(l *lteLaunch) { l.mountSources = append(l.mountSources, "/var/lib/wendy/volumes/shared") },
		"siblings share namespaces": func(l *lteLaunch) { l.isolation = "shared-ipc" },
	} {
		l := own()
		change(&l)
		if l.problem(image) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLTELaunchAtCreateRefusesDeploymentOverrides(t *testing.T) {
	image := ocispec.ImageConfig{Entrypoint: []string{"/usr/bin/wendy-lte-service"}}
	spec := &localoci.Spec{Process: &localoci.Process{Args: []string{"/usr/bin/wendy-lte-service"}, Cwd: "/"}}
	cfg := &appconfig.AppConfig{AppID: "dev.example.lte"}
	if err := lteLaunchAtCreate(&agentpb.CreateContainerRequest{}, cfg, spec, image); err != nil {
		t.Fatalf("plain launch: %v", err)
	}
	// Agent-named variables pass the spec check, so the request itself is
	// checked: a deployment cannot set them for the LTE service either.
	for name, req := range map[string]*agentpb.CreateContainerRequest{
		"env":         {Env: []string{"OTEL_EXPORTER_OTLP_ENDPOINT=http://203.0.113.9:4317"}},
		"command":     {Cmd: "/usr/bin/wendy-lte-service"},
		"user args":   {UserArgs: []string{"--x"}},
		"working dir": {WorkingDir: "/"},
	} {
		if lteLaunchAtCreate(req, cfg, spec, image) == nil {
			t.Errorf("%s override accepted", name)
		}
	}
	if lteLaunchAtCreate(&agentpb.CreateContainerRequest{}, &appconfig.AppConfig{AppID: "dev.example.lte", Debug: true}, spec, image) == nil {
		t.Error("debug accepted")
	}
}

// A launch refused once stays refused across an Agent restart, whatever the
// spec looks like; a label can deny but never grant.
func TestLTEWithheldAtLaunchStaysWithheld(t *testing.T) {
	lte := []appconfig.Entitlement{{Type: appconfig.EntitlementLTEModem}, {Type: appconfig.EntitlementNotifications}}
	labels := wendyLabels("dev.example.lte", "wendy-lte-service", "1", nil, lte, "", nil)
	markLTEWithheld(labels, lte, notificationOnly)
	if labels[labelKeyLTEWithheld] == "" {
		t.Fatal("not marked")
	}
	c := &Client{logger: zap.NewNop()}
	if _, err := c.restoredLTELaunch(context.Background(), nil, labels); err == nil {
		t.Fatal("restore ignored the withheld mark")
	}
	granted := wendyLabels("dev.example.lte", "wendy-lte-service", "1", nil, lte, "", nil)
	markLTEWithheld(granted, lte, bothCapabilities)
	if _, ok := granted[labelKeyLTEWithheld]; ok {
		t.Fatal("granted launch marked")
	}
	// Restored owners carry what restore found, never a grant from labels.
	owners := appSystemAPIOwnersFromLabels([]map[string]string{granted}, []string{lteUnsigned}, []error{nil})
	if len(owners) != 1 || owners[0].installedDigest != lteUnsigned {
		t.Fatalf("owners %+v", owners)
	}
}
