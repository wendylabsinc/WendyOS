package commands

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/osupdate"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func TestOSVersionWithBuild(t *testing.T) {
	const sha = "4db3514d8971c00739d0831ae04ee6f663e09484"
	for _, tc := range []struct {
		name    string
		version string
		build   osBuild
		want    string
	}{
		{"pull request image", "WendyOS-0.21.0", osBuild{"pr-375", sha}, "WendyOS-0.21.0 (pr-375, 4db3514)"},
		{"nightly image", "WendyOS-0.21.0", osBuild{"nightly-20261121T165425", sha}, "WendyOS-0.21.0 (nightly-20261121T165425, 4db3514)"},
		{"release image repeats its version", "WendyOS-0.21.0", osBuild{"0.21.0", sha}, "WendyOS-0.21.0"},
		{"image built outside CI", "WendyOS-0.21.0", osBuild{"0.21.0", ""}, "WendyOS-0.21.0"},
		{"label of another version", "WendyOS-0.21.0", osBuild{"0.20.2", sha}, "WendyOS-0.21.0 (0.20.2, 4db3514)"},
		{"label only", "WendyOS-0.21.0", osBuild{"pr-375", ""}, "WendyOS-0.21.0 (pr-375)"},
		{"commit only", "WendyOS-0.21.0", osBuild{"", sha}, "WendyOS-0.21.0 (4db3514)"},
		{"short commit is kept whole", "WendyOS-0.21.0", osBuild{"pr-375", "4db35"}, "WendyOS-0.21.0 (pr-375, 4db35)"},
		{"no build reported", "WendyOS-0.21.0", osBuild{}, "WendyOS-0.21.0"},
		{"no version reported", "", osBuild{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := osVersionWithBuild(tc.version, tc.build); got != tc.want {
				t.Fatalf("osVersionWithBuild(%q, %+v) = %q, want %q", tc.version, tc.build, got, tc.want)
			}
		})
	}
}

// osBuildAgentClient answers the two calls the post-update report makes.
type osBuildAgentClient struct {
	agentpb.WendyAgentServiceClient
	version *agentpb.GetAgentVersionResponse
	result  *agentpb.GetOSUpdateStatusResponse
	// GetAgentVersion fails this many times before it answers.
	versionFailures int
}

func (c *osBuildAgentClient) GetAgentVersion(context.Context, *agentpb.GetAgentVersionRequest, ...grpc.CallOption) (*agentpb.GetAgentVersionResponse, error) {
	if c.versionFailures > 0 {
		c.versionFailures--
		return nil, status.Error(codes.Unavailable, "agent restarting")
	}
	return c.version, nil
}

func (c *osBuildAgentClient) GetOSUpdateStatus(context.Context, *agentpb.GetOSUpdateStatusRequest, ...grpc.CallOption) (*agentpb.GetOSUpdateStatusResponse, error) {
	return c.result, nil
}

// A PR image reports the version of the release it is based on, so the update
// report has to name the build, and a --pr update has to check it.
func TestOSUpdateOutcomeNamesTheBuild(t *testing.T) {
	const (
		osVersion = "WendyOS-0.21.0"
		sha       = "4db3514d8971c00739d0831ae04ee6f663e09484"
		verified  = "Update verified: critical services healthy. Device is running WendyOS-0.21.0"
	)
	committed := func() *agentpb.GetOSUpdateStatusResponse {
		return &agentpb.GetOSUpdateStatusResponse{
			HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
			OldOsVersion: osVersion, NewOsVersion: osVersion, CreatedAtUnix: time.Now().Unix(),
		}
	}
	rolledBack := committed()
	rolledBack.Outcome = agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK
	// No health record, but the updater shows the other slot booted and clean.
	slotSwitch := &agentpb.GetOSUpdateStatusResponse{EngineStatus: &agentpb.OSUpdateEngineStatus{
		CurrentSlot: "B",
		Slots: []*agentpb.OSUpdateEngineStatus_Slot{
			{Slot: "A"},
			{Slot: "B", Booted: true, RootfsHealth: "normal"},
		},
	}}
	for _, tc := range []struct {
		name            string
		wantBuild       string // the build the update installed; "" for none
		build           osBuild
		versionFailures int
		result          *agentpb.GetOSUpdateStatusResponse
		wantErr         string
		wantOut         []string
		notOut          []string
		exactOut        string
	}{
		{
			name: "requested PR build is running", wantBuild: "pr-375", build: osBuild{"pr-375", sha}, result: committed(),
			exactOut: verified + " (pr-375, 4db3514).\n",
		},
		{
			name: "another build is running", wantBuild: "pr-375", build: osBuild{"nightly-20261121T165425", sha}, result: committed(),
			wantErr: "not running the requested OS build",
			wantOut: []string{
				verified + " (nightly-20261121T165425, 4db3514).\n",
				"The device is not running build pr-375: it reports build nightly-20261121T165425.",
			},
		},
		{
			name: "release is running where a PR build was asked for", wantBuild: "pr-375", build: osBuild{"0.21.0", sha}, result: committed(),
			wantErr: "not running the requested OS build",
			wantOut: []string{verified + ".\n", "The device is not running build pr-375: it reports build 0.21.0."},
		},
		{
			name: "device reports no build", wantBuild: "pr-375", result: committed(),
			wantOut: []string{
				verified + ".\n",
				"Could not confirm that the device is running build pr-375: the device did not report its OS build.",
				"agent may be too old",
			},
		},
		{
			name: "build is asked again when the first answer fails", wantBuild: "pr-375", build: osBuild{"0.21.0", sha},
			versionFailures: 1, result: committed(),
			wantErr: "not running the requested OS build",
			wantOut: []string{"The device is not running build pr-375: it reports build 0.21.0."},
		},
		{
			name: "PR build verified by slot switch", wantBuild: "pr-375", build: osBuild{"pr-375", sha}, result: slotSwitch,
			exactOut: "Update verified by A/B slot switch: slot B is booted with no pending update; device is running WendyOS-0.21.0 (pr-375, 4db3514).\n",
		},
		{
			name: "rolled back PR update is reported once", wantBuild: "pr-375", build: osBuild{"0.21.0", sha}, result: rolledBack,
			wantErr: "rolled back",
			wantOut: []string{"rolled back to WendyOS-0.21.0"},
			notOut:  []string{"pr-375", "OS build"},
		},
		{
			name: "nightly update names its build", build: osBuild{"nightly-20261121T165425", sha}, result: committed(),
			exactOut: verified + " (nightly-20261121T165425, 4db3514).\n",
		},
		{
			name: "release update reads as before", build: osBuild{"0.21.0", sha}, result: committed(),
			exactOut: verified + ".\n",
		},
		{
			name: "agent that reports no build reads as before", result: committed(),
			exactOut: verified + ".\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := osVersion
			version := &agentpb.GetAgentVersionResponse{OsVersion: &v}
			if tc.build.label != "" {
				version.Featureset = []string{"wendyos-build-id"}
				version.OsBuild = &tc.build.label
			}
			if tc.build.commit != "" {
				version.OsCommit = &tc.build.commit
			}
			agent := &osBuildAgentClient{version: version, result: tc.result, versionFailures: tc.versionFailures}
			prior := &grpcclient.AgentConnection{
				Host: "device.invalid",
				Reconnect: func(context.Context) (*grpcclient.AgentConnection, error) {
					return &grpcclient.AgentConnection{AgentService: agent, DriverService: &osReconnectDriverClient{}}, nil
				},
			}
			baseline := osUpdateBaseline{preVersion: osVersion, recordCleared: true, bootedSlot: "A", wantBuild: osBuild{label: tc.wantBuild}}
			var err error
			out := captureStdout(t, func() {
				err = reportOSUpdateOutcome(context.Background(), prior, osVersion, baseline)
			})
			if tc.wantErr == "" && err != nil {
				t.Fatalf("error = %v, want none; output:\n%s", err, out)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want %q; output:\n%s", err, tc.wantErr, out)
			}
			if tc.exactOut != "" && out != tc.exactOut {
				t.Errorf("output:\n%s\nwant exactly:\n%s", out, tc.exactOut)
			}
			for _, want := range tc.wantOut {
				if !strings.Contains(out, want) {
					t.Errorf("output is missing %q:\n%s", want, out)
				}
			}
			for _, unwanted := range tc.notOut {
				if strings.Contains(out, unwanted) {
					t.Errorf("output must not mention %q:\n%s", unwanted, out)
				}
			}
		})
	}
}

func TestOSAlreadyCurrent(t *testing.T) {
	const latestNightly = "nightly-20261218T081500"
	tests := []struct {
		name    string
		current string
		build   osBuild
		latest  string
		nightly bool
		want    bool
	}{
		{"stable equal is current", "WendyOS-0.10.4", osBuild{}, "0.10.4", false, true},
		{"stable newer available", "WendyOS-0.10.4", osBuild{}, "0.12.0", false, false},
		{"stable device ahead is current", "WendyOS-0.12.0", osBuild{}, "0.10.4", false, true},
		{"stable keeps the release build", "WendyOS-0.23.0", osBuild{label: "0.23.0"}, "0.23.0", false, true},
		// A nightly or PR image reports the last release's version; the stable
		// channel puts the release back.
		{"stable replaces a PR image", "WendyOS-0.23.0", osBuild{label: "pr-411"}, "0.23.0", false, false},
		{"stable replaces a nightly", "WendyOS-0.23.0", osBuild{label: "nightly-20261221T095359"}, "0.23.0", false, false},
		{"nightly equal is current", "WendyOS-0.12.0-nightly", osBuild{}, "0.12.0-nightly", true, true},
		{"nightly different available", "WendyOS-0.12.0-nightly", osBuild{}, "0.13.0-nightly", true, false},
		{"nightly running the latest nightly is current", "WendyOS-0.23.0", osBuild{label: latestNightly}, latestNightly, true, true},
		{"nightly running an older nightly is behind", "WendyOS-0.23.0", osBuild{label: "nightly-20261217T081500"}, latestNightly, true, false},
		{"nightly running the release is behind the nightly", "WendyOS-0.23.0", osBuild{label: "0.23.0"}, latestNightly, true, false},
		{"nightly running a PR image is behind the nightly", "WendyOS-0.23.0", osBuild{label: "pr-411"}, latestNightly, true, false},
		{"nightly without nightlies uses the release key", "WendyOS-0.23.0", osBuild{label: "0.23.0"}, "0.23.0", true, true},
		{"nightly without nightlies keeps a nightly of the release", "WendyOS-0.23.1", osBuild{label: "nightly-20261221T175515"}, "0.23.1", true, true},
		{"stable keeps a nightly newer than the release", "WendyOS-0.24.0", osBuild{label: "nightly-20261223T010101"}, "0.23.1", false, true},
		{"empty current not current", "", osBuild{}, "0.10.4", false, false},
		{"empty latest not current", "WendyOS-0.10.4", osBuild{}, "", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := osupdate.AlreadyCurrent(tc.current, tc.build.label, tc.latest, tc.nightly); got != tc.want {
				t.Fatalf("osupdate.AlreadyCurrent(%q,%+v,%q,%v) = %v, want %v", tc.current, tc.build, tc.latest, tc.nightly, got, tc.want)
			}
		})
	}
}

func TestRequireReflashableOSVersion(t *testing.T) {
	tests := []struct {
		name      string
		osVersion string
		wantErr   bool
	}{
		{"pre-0.17 blocked", "WendyOS-0.16.0", true},
		{"pre-0.17 nightly blocked", "WendyOS-0.16.0-nightly", true},
		{"pre-0.17 without prefix blocked", "0.16.0", true},
		{"much older blocked", "WendyOS-0.10.4", true},
		{"two-component older blocked", "WendyOS-0.16", true},
		{"exactly 0.17.0 allowed", "WendyOS-0.17.0", false},
		{"0.17.0 nightly allowed", "WendyOS-0.17.0-nightly", false},
		{"patch newer allowed", "WendyOS-0.17.1", false},
		{"minor newer allowed", "WendyOS-0.18.0", false},
		{"dev allowed", "dev", false},
		{"dev suffix allowed", "2026.06.30-133859-dev", false},
		{"empty allowed", "", false},
		{"unparseable allowed", "garbage", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := osupdate.RequireReflashableVersion(tc.osVersion)
			if tc.wantErr != (err != nil) {
				t.Fatalf("osupdate.RequireReflashableVersion(%q) err = %v, wantErr = %v", tc.osVersion, err, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "wendy os install") {
				t.Errorf("error message should point to `wendy os install`, got: %v", err)
			}
		})
	}
}

// TestOSUpdateShouldSkipAlreadyCurrent pins the fix for the `os update --pr N`
// re-flash bug: a PR's resolved version tag ("pr-N") is constant across
// rebuilds, so before this fix a second `update --pr N` after pushing a new
// commit to the same PR would compare "pr-N" == "pr-N" and silently no-op with
// "already at latest" instead of re-flashing. The non-PR path (prNumber == 0)
// must keep deferring entirely to osupdate.AlreadyCurrent.
func TestOSUpdateShouldSkipAlreadyCurrent(t *testing.T) {
	tests := []struct {
		name     string
		prNumber int
		current  string
		latest   string
		nightly  bool
		want     bool
	}{
		{"non-PR already current still short-circuits", 0, "WendyOS-0.10.4", "0.10.4", false, true},
		{"non-PR newer available does not short-circuit", 0, "WendyOS-0.10.4", "0.12.0", false, false},
		{"PR re-test with identical pr-N tag never short-circuits", 123, "WendyOS-pr-123", "pr-123", false, false},
		{"PR first-time install never short-circuits even when versions differ", 123, "WendyOS-0.10.4", "pr-123", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := osUpdateShouldSkipAlreadyCurrent(tc.prNumber, tc.current, osBuild{}, tc.latest, tc.nightly); got != tc.want {
				t.Fatalf("osUpdateShouldSkipAlreadyCurrent(%d,%q,%q,%v) = %v, want %v",
					tc.prNumber, tc.current, tc.latest, tc.nightly, got, tc.want)
			}
		})
	}
}

func TestDecideOSUpdate(t *testing.T) {
	tests := []struct {
		name        string
		prNumber    int
		current     string
		latest      string
		nightly     bool
		assumeYes   bool
		interactive bool
		want        osUpdateAction
	}{
		{"already current", 0, "WendyOS-0.10.4", "0.10.4", false, false, false, osActionAlreadyCurrent},
		{"newer with yes", 0, "WendyOS-0.10.4", "0.12.0", false, true, false, osActionApply},
		{"newer with yes overrides tty", 0, "WendyOS-0.10.4", "0.12.0", false, true, true, osActionApply},
		{"newer interactive prompts", 0, "WendyOS-0.10.4", "0.12.0", false, false, true, osActionPrompt},
		{"newer noninteractive reports", 0, "WendyOS-0.10.4", "0.12.0", false, false, false, osActionReportOnly},
		{"pr identical tag interactive prompts", 123, "WendyOS-pr-123", "pr-123", false, false, true, osActionPrompt},
		{"pr identical tag with yes applies", 123, "WendyOS-pr-123", "pr-123", false, true, false, osActionApply},
		{"pr noninteractive reports", 123, "WendyOS-0.17.0", "pr-123", false, false, false, osActionReportOnly},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := decideOSUpdate(tc.prNumber, tc.current, osBuild{}, tc.latest, tc.nightly, tc.assumeYes, tc.interactive)
			if got != tc.want {
				t.Fatalf("decideOSUpdate(pr=%d,%q,%q,nightly=%v,yes=%v,tty=%v) = %v, want %v",
					tc.prNumber, tc.current, tc.latest, tc.nightly, tc.assumeYes, tc.interactive, got, tc.want)
			}
		})
	}
}

func TestAgentAheadOfRelease(t *testing.T) {
	const release = "2026.12.18-202535"
	for _, tc := range []struct {
		reported string
		want     bool
	}{
		{release, false},
		{"2026.12.10-101010", false},
		{"2026.12.19-212814", true},
		{"2026.12.21-wdy3989-dev", false},
	} {
		if got := agentAheadOfRelease(tc.reported, release); got != tc.want {
			t.Errorf("agentAheadOfRelease(%q, %q) = %v, want %v", tc.reported, release, got, tc.want)
		}
	}
}

func TestDecideOSUpdateComparesTheNightlyBuild(t *testing.T) {
	running := osBuild{label: "nightly-20261218T081500"}
	if got := decideOSUpdate(0, "WendyOS-0.23.0", running, "nightly-20261218T081500", true, true, false); got != osActionAlreadyCurrent {
		t.Errorf("same nightly = %v, want already current", got)
	}
	if got := decideOSUpdate(0, "WendyOS-0.23.0", running, "nightly-20261219T081500", true, true, false); got != osActionApply {
		t.Errorf("newer nightly = %v, want apply", got)
	}
}

func TestValidateOSUpdateIdentityAllowsWendyOSBeforeBackendCheck(t *testing.T) {
	osVersion := "WendyOS-0.10.4"
	cases := []*agentpb.GetAgentVersionResponse{
		{Os: "linux", OsVersion: &osVersion},
		{Os: "linux", OsVersion: &osVersion, Featureset: []string{"wendyos-update"}},
	}
	for _, resp := range cases {
		if err := osupdate.ValidateIdentity(resp); err != nil {
			t.Fatalf("osupdate.ValidateIdentity(%+v) error = %v, want nil", resp, err)
		}
	}
}

// Since #1136 the agent reports the /etc/os-release ID (e.g. "wendyos") in the
// Os field rather than "linux", so the identity check must not gate on
// Os == "linux"; the WendyOS-specific signals (version prefix / device type)
// are authoritative on their own.
func TestValidateOSUpdateIdentityAcceptsWendyOSReportedAsDistroID(t *testing.T) {
	strp := func(s string) *string { return &s }
	cases := []*agentpb.GetAgentVersionResponse{
		{Os: "wendyos", OsVersion: strp("WendyOS-0.10.4")},
		{Os: "edgeos", DeviceType: strp("jetson-orin-nano")},
	}
	for _, resp := range cases {
		if err := osupdate.ValidateIdentity(resp); err != nil {
			t.Fatalf("osupdate.ValidateIdentity(%+v) error = %v, want nil", resp, err)
		}
	}
}

func TestValidateOSUpdateTarget(t *testing.T) {
	strp := func(s string) *string { return &s }

	tests := []struct {
		name string
		resp *agentpb.GetAgentVersionResponse
		want string
	}{
		{
			name: "generic setup is not compatible",
			resp: &agentpb.GetAgentVersionResponse{Os: "darwin"},
			want: osupdate.UnsupportedMessage,
		},
		{
			name: "macOS version does not imply WendyOS",
			resp: &agentpb.GetAgentVersionResponse{Os: "darwin", OsVersion: strp("14.4.1")},
			want: osupdate.UnsupportedMessage,
		},
		{
			name: "linux host with agent is not WendyOS",
			resp: &agentpb.GetAgentVersionResponse{Os: "linux"},
			want: osupdate.LinuxUnsupportedMessage,
		},
		{
			name: "linux host with an update backend is still not WendyOS",
			resp: &agentpb.GetAgentVersionResponse{Os: "linux", Featureset: []string{"wendyos-update"}},
			want: osupdate.LinuxUnsupportedMessage,
		},
		{
			name: "linux OS version does not imply WendyOS",
			resp: &agentpb.GetAgentVersionResponse{Os: "linux", OsVersion: strp("22.04")},
			want: osupdate.LinuxUnsupportedMessage,
		},
		{
			name: "WendyOS without an update backend is unsupported",
			resp: &agentpb.GetAgentVersionResponse{Os: "linux", OsVersion: strp("WendyOS-0.10.4")},
			want: osupdate.MissingUpdaterMessage,
		},
		{
			name: "WendyOS version with wendyos-update is supported",
			resp: &agentpb.GetAgentVersionResponse{Os: "linux", OsVersion: strp("WendyOS-0.10.4"), Featureset: []string{"wendyos-update"}},
		},
		{
			name: "WendyOS device type with wendyos-update is supported",
			resp: &agentpb.GetAgentVersionResponse{Os: "linux", DeviceType: strp("raspberry-pi-5"), Featureset: []string{"wendyos-update"}},
		},
		{
			name: "WendyOS reported as a distro id (post-#1136) is supported",
			resp: &agentpb.GetAgentVersionResponse{Os: "wendyos", OsVersion: strp("WendyOS-0.10.4"), Featureset: []string{"wendyos-update"}},
		},
		{
			name: "WendyOS distro id with device type is supported",
			resp: &agentpb.GetAgentVersionResponse{Os: "edgeos", DeviceType: strp("jetson-orin-nano"), Featureset: []string{"wendyos-update"}},
		},
		{
			name: "generic distro id host still gets the Linux guidance",
			resp: &agentpb.GetAgentVersionResponse{Os: "ubuntu"},
			want: osupdate.LinuxUnsupportedMessage,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := osupdate.ValidateTarget(tc.resp)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("osupdate.ValidateTarget() error = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("osupdate.ValidateTarget() error = nil, want %q", tc.want)
			}
			if err.Error() != tc.want {
				t.Fatalf("osupdate.ValidateTarget() error = %q, want %q", err.Error(), tc.want)
			}
		})
	}
}

func TestHasOTABackend(t *testing.T) {
	tests := []struct {
		name string
		resp *agentpb.GetAgentVersionResponse
		want bool
	}{
		{
			name: "wendyos-update only (e.g. Jetson Orin Nano)",
			resp: &agentpb.GetAgentVersionResponse{Featureset: []string{"gpu", "wendyos-update", "os-healthcheck"}},
			want: true,
		},
		{
			// Regression: a legacy mender-only featureset (old CLI talking to a
			// stale agent) must not be treated as an OTA-capable backend.
			name: "mender only",
			resp: &agentpb.GetAgentVersionResponse{Featureset: []string{"mender"}},
			want: false,
		},
		{
			name: "wendyos-update alongside an unrelated legacy entry",
			resp: &agentpb.GetAgentVersionResponse{Featureset: []string{"wendyos-update", "mender"}},
			want: true,
		},
		{
			name: "no update backend",
			resp: &agentpb.GetAgentVersionResponse{Featureset: []string{"gpu", "audio"}},
			want: false,
		},
		{
			name: "empty featureset",
			resp: &agentpb.GetAgentVersionResponse{},
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := osupdate.HasBackend(tc.resp); got != tc.want {
				t.Fatalf("osupdate.HasBackend() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOSUpdateStackMismatch(t *testing.T) {
	tests := []struct {
		name        string
		features    []string
		artifactURL string
		wantErr     bool
		wantSubstr  string
	}{
		{
			name:        "wendy artifact on a device that predates the wendyos-update stack requires a reflash",
			features:    []string{"os-healthcheck"},
			artifactURL: "https://storage.googleapis.com/img/wendyos-image.rootfs.wendy",
			wantErr:     true,
			wantSubstr:  "reflash",
		},
		{
			name:        "wendy artifact on a wendyos-update device is fine",
			features:    []string{"wendyos-update"},
			artifactURL: "https://storage.googleapis.com/img/wendyos-image.rootfs.wendy",
		},
		{
			name:        "unknown artifact extension is not constrained",
			features:    []string{"os-healthcheck"},
			artifactURL: "https://example.com/custom-artifact",
		},
		{
			name:        "device without advertised backends is left to the agent",
			features:    nil,
			artifactURL: "https://storage.googleapis.com/img/wendyos-image.rootfs.wendy",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := &agentpb.GetAgentVersionResponse{Featureset: tc.features}
			err := osupdate.StackMismatch(resp, tc.artifactURL)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("osupdate.StackMismatch() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("osupdate.StackMismatch() = nil, want error")
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("error %q should contain %q", err, tc.wantSubstr)
			}
		})
	}
}

func TestProgressLabel(t *testing.T) {
	tests := []struct {
		phase   string
		percent int32
		want    string
	}{
		{"installing", 42, "Installing update (42%)"},
		{"installing", 0, "Installing update..."},
		{"downloading", 0, "Downloading update..."},
		{"finalizing", 100, "Finalizing (100%)"},
		{"", 0, "Updating WendyOS..."},
	}
	for _, tc := range tests {
		if got := progressLabel(tc.phase, tc.percent); got != tc.want {
			t.Errorf("progressLabel(%q,%d) = %q, want %q", tc.phase, tc.percent, got, tc.want)
		}
	}
}

// TestClassifyOSRollback pins the boundary between a genuine healthcheck
// failure and an update that never booted (WDY-2200). Every marker corresponds
// to a real wendyos-update rejection message; an unrecognised note must stay
// unknown so the CLI reports no cause rather than the wrong one.
func TestClassifyOSRollback(t *testing.T) {
	failed := []*agentpb.GetOSUpdateStatusResponse_ServiceResult{
		{Unit: "avahi-daemon.service", Status: agentpb.GetOSUpdateStatusResponse_ServiceResult_STATUS_FAILED},
	}
	skipped := []*agentpb.GetOSUpdateStatusResponse_ServiceResult{
		{Unit: "avahi-daemon.service", Status: agentpb.GetOSUpdateStatusResponse_ServiceResult_STATUS_SKIPPED},
	}

	tests := []struct {
		name     string
		services []*agentpb.GetOSUpdateStatusResponse_ServiceResult
		note     string
		want     osRollbackReason
	}{
		{"a failed service is a healthcheck failure", failed, "", rollbackReasonHealthchecks},
		{"a failed service wins over a never-booted note", failed,
			"pending update x is marked failed; run rollback", rollbackReasonHealthchecks},
		{"skipped services are not failures", skipped, "", rollbackReasonUnknown},
		{"marked-failed deployment never booted", nil,
			"wendyos-update commit failed: exit status 1 (pending update x is marked failed; run rollback)", rollbackReasonNotBooted},
		{"firmware fallback never booted", nil,
			"running slot A but the update targeted slot 1 (firmware fallback)", rollbackReasonNotBooted},
		{"written but never swapped never booted", nil,
			"pending update x was written but never swapped; run rollback or mark-good", rollbackReasonNotBooted},
		{"marker matching ignores case", nil, "PENDING UPDATE X IS MARKED FAILED", rollbackReasonNotBooted},
		{"empty record is unknown", nil, "", rollbackReasonUnknown},
		{"unrecognised rejection is unknown", nil,
			"wendyos-update commit failed: exit status 3 (something we have never seen)", rollbackReasonUnknown},
		// engine.HookError formats a gating hook failure as
		// `health hook "<name>" failed: <err>`. That IS a real healthcheck
		// rejection even though no per-service results accompany it, so the
		// delegated path must keep the healthcheck wording rather than degrade
		// to the neutral one.
		{"a health.d hook rejection is a healthcheck failure", nil,
			`wendyos-update commit failed: exit status 4 (health hook "50-containerd.sh" failed: exit status 1)`,
			rollbackReasonHealthchecks},
		{"a platform-verify rejection is neither", nil,
			"wendyos-update commit failed: exit status 4 (platform verify: ESRT status 6163)", rollbackReasonUnknown},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyOSRollback(tc.services, tc.note); got != tc.want {
				t.Errorf("classifyOSRollback(%v, %q) = %v, want %v", tc.services, tc.note, got, tc.want)
			}
		})
	}
}

func TestFormatOSUpdateStatus(t *testing.T) {
	tests := []struct {
		name            string
		resp            *agentpb.GetOSUpdateStatusResponse
		wantContains    []string
		wantNotContains []string
	}{
		{
			name:         "no record",
			resp:         &agentpb.GetOSUpdateStatusResponse{HasResult: false},
			wantContains: []string{"No OS update"},
		},
		{
			// WDY-2200: this record is what `wendy os update-status` showed for
			// days on a stranded Thor, claiming healthchecks failed when
			// health.d had never run.
			name: "rolled back because the OS never booted does not blame healthchecks",
			resp: &agentpb.GetOSUpdateStatusResponse{
				HasResult:    true,
				Outcome:      agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK,
				OldOsVersion: "WendyOS-0.17.0",
				NewOsVersion: "WendyOS-0.17.0",
				Note:         "wendyos-update commit failed: exit status 1 (pending update wendyos-image-jetson-agx-thor-devkit-nvme-wendyos-0.18.2 is marked failed; run rollback)",
			},
			wantContains:    []string{"did not boot", "is marked failed"},
			wantNotContains: []string{"healthcheck"},
		},
		{
			name: "rolled back with an unrecognised reason does not blame healthchecks",
			resp: &agentpb.GetOSUpdateStatusResponse{
				HasResult: true,
				Outcome:   agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK,
				Note:      "wendyos-update commit failed: exit status 3 (something we have never seen)",
			},
			wantContains:    []string{"rolled back"},
			wantNotContains: []string{"healthcheck"},
		},
		{
			name: "commit failed shows the captured reason",
			resp: &agentpb.GetOSUpdateStatusResponse{
				HasResult:    true,
				Outcome:      agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMIT_FAILED,
				OldOsVersion: "WendyOS-0.10.4",
				NewOsVersion: "WendyOS-0.11.0",
				Note:         "wendyos-update commit failed: exit status 1 (tegra: ESRT capsule not staged)",
			},
			wantContains: []string{"commit", "ESRT capsule not staged", "WendyOS-0.11.0"},
		},
		{
			name: "rolled back lists failed services",
			resp: &agentpb.GetOSUpdateStatusResponse{
				HasResult: true,
				Outcome:   agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK,
				Services: []*agentpb.GetOSUpdateStatusResponse_ServiceResult{
					{Unit: "avahi-daemon.service", Status: agentpb.GetOSUpdateStatusResponse_ServiceResult_STATUS_FAILED, Reason: "timed out"},
				},
			},
			wantContains: []string{"rolled back", "avahi-daemon.service", "timed out"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msg := formatOSUpdateStatus(tc.resp)
			for _, want := range tc.wantContains {
				if !strings.Contains(msg, want) {
					t.Errorf("formatOSUpdateStatus() = %q, missing %q", msg, want)
				}
			}
			for _, unwanted := range tc.wantNotContains {
				if strings.Contains(strings.ToLower(msg), strings.ToLower(unwanted)) {
					t.Errorf("formatOSUpdateStatus() = %q, must not mention %q", msg, unwanted)
				}
			}
		})
	}
}

// TestOSUpdateStatusError pins the `os update-status` friendly-error fix: a
// Mac agent's Unimplemented response must not tell the user to "update the
// agent first" — no agent update makes OS update status available on macOS,
// since there is no WendyOS OTA there at all. It reuses the fake
// WendyAgentServiceServer from macos_unsupported_test.go, whose embedded
// UnimplementedWendyAgentServiceServer returns a real Unimplemented status for
// GetOSUpdateStatus, giving osUpdateStatusError the exact error shape it sees
// in production.
func TestOSUpdateStatusError(t *testing.T) {
	tests := []struct {
		name         string
		agentOS      string
		wantContains string
		wantExcludes string
	}{
		{
			name:         "darwin agent gets the macOS-beta-unsupported message",
			agentOS:      "darwin",
			wantContains: "current Wendy Agent for macOS beta",
			wantExcludes: "update the agent first",
		},
		{
			name:         "linux agent keeps the update-the-agent message",
			agentOS:      "wendyos",
			wantContains: "update the agent first",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := startUnsupportedAgentClient(t, tc.agentOS)

			_, rpcErr := client.GetOSUpdateStatus(ctx, &agentpb.GetOSUpdateStatusRequest{IncludeEngineStatus: true})
			if status.Code(rpcErr) != codes.Unimplemented {
				t.Fatalf("GetOSUpdateStatus code = %s, want Unimplemented", status.Code(rpcErr))
			}

			err := osUpdateStatusError(ctx, client, rpcErr)
			if err == nil {
				t.Fatal("osUpdateStatusError returned nil, want error")
			}
			if !strings.Contains(err.Error(), tc.wantContains) {
				t.Errorf("osUpdateStatusError() = %q, want substring %q", err, tc.wantContains)
			}
			if tc.wantExcludes != "" && strings.Contains(err.Error(), tc.wantExcludes) {
				t.Errorf("osUpdateStatusError() = %q, should not contain %q", err, tc.wantExcludes)
			}
		})
	}
}

// TestOSUpdateStatusErrorNonUnimplementedPassesThrough locks in that a
// non-Unimplemented failure (e.g. a real network error) keeps its own wrapped
// message instead of being reinterpreted as an unsupported-agent case.
func TestOSUpdateStatusErrorNonUnimplementedPassesThrough(t *testing.T) {
	client := startUnsupportedAgentClient(t, "darwin")
	wantErr := status.Error(codes.Unavailable, "connection reset")

	err := osUpdateStatusError(context.Background(), client, wantErr)
	if err == nil {
		t.Fatal("osUpdateStatusError returned nil, want error")
	}
	if !strings.Contains(err.Error(), "querying OS update status") || !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("osUpdateStatusError() = %q, want wrapped query error", err)
	}
}

func TestResolveArtifactPath(t *testing.T) {
	t.Run("direct file is returned regardless of extension", func(t *testing.T) {
		dir := t.TempDir()
		f := filepath.Join(dir, "update.wendy")
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := resolveArtifactPath(f)
		if err != nil {
			t.Fatalf("resolveArtifactPath(%q) error = %v", f, err)
		}
		if got != f {
			t.Fatalf("resolveArtifactPath(%q) = %q, want %q", f, got, f)
		}
	})

	t.Run("directory search finds a .wendy artifact", func(t *testing.T) {
		dir := t.TempDir()
		f := filepath.Join(dir, "image.wendy")
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := resolveArtifactPath(dir)
		if err != nil {
			t.Fatalf("resolveArtifactPath(%q) error = %v", dir, err)
		}
		if got != f {
			t.Fatalf("resolveArtifactPath(%q) = %q, want %q", dir, got, f)
		}
	})

	t.Run("directory search does not find a .mender artifact", func(t *testing.T) {
		dir := t.TempDir()
		f := filepath.Join(dir, "image.mender")
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveArtifactPath(dir); err == nil {
			t.Fatalf("resolveArtifactPath(%q) error = nil, want error", dir)
		}
	})
}

func TestArtifactSuffix(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want string
	}{
		{"wendy artifact", "https://storage.example.com/images/raspberry-pi-5/1.0/wendyos-image-x.rootfs.wendy", ".wendy"},
		{"wendy with query string", "https://storage.example.com/x.wendy?token=abc&exp=123", ".wendy"},
		{"unknown extension falls back to wendy", "https://storage.example.com/images/x.bin", ".wendy"},
		{"bare local path", "/tmp/update.wendy", ".wendy"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := artifactSuffix(tc.url); got != tc.want {
				t.Fatalf("artifactSuffix(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

func TestEvaluateOSUpdateOutcome(t *testing.T) {
	now := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-2 * time.Minute).Unix()
	stale := now.Add(-2 * time.Hour).Unix()

	// An offline device stamps records with a clock days behind ours.
	committedByUnsyncedClock := &agentpb.GetOSUpdateStatusResponse{
		HasResult:     true,
		Outcome:       agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		OldOsVersion:  "WendyOS-0.19.5",
		NewOsVersion:  "WendyOS-0.19.5",
		CreatedAtUnix: now.Add(-96 * time.Hour).Unix(),
	}

	// A record an earlier update left behind: it starts from another version.
	leftoverByUnsyncedClock := &agentpb.GetOSUpdateStatusResponse{
		HasResult:     true,
		Outcome:       agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		OldOsVersion:  "WendyOS-0.19.3",
		NewOsVersion:  "WendyOS-0.19.4",
		CreatedAtUnix: now.Add(-96 * time.Hour).Unix(),
	}

	committed := &agentpb.GetOSUpdateStatusResponse{
		HasResult:     true,
		Outcome:       agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		NewOsVersion:  "WendyOS-0.11.0",
		CreatedAtUnix: fresh,
		Services: []*agentpb.GetOSUpdateStatusResponse_ServiceResult{
			{Unit: "avahi-daemon.service", Status: agentpb.GetOSUpdateStatusResponse_ServiceResult_STATUS_HEALTHY},
		},
	}
	rolledBack := &agentpb.GetOSUpdateStatusResponse{
		HasResult:     true,
		Outcome:       agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK,
		OldOsVersion:  "WendyOS-0.10.4",
		NewOsVersion:  "WendyOS-0.11.0",
		CreatedAtUnix: fresh,
		Services: []*agentpb.GetOSUpdateStatusResponse_ServiceResult{
			{Unit: "avahi-daemon.service", Status: agentpb.GetOSUpdateStatusResponse_ServiceResult_STATUS_FAILED, Reason: "timed out after 30s waiting for active"},
			{Unit: "containerd.service", Status: agentpb.GetOSUpdateStatusResponse_ServiceResult_STATUS_HEALTHY},
		},
	}
	rollbackFailed := &agentpb.GetOSUpdateStatusResponse{
		HasResult:     true,
		Outcome:       agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLBACK_FAILED,
		CreatedAtUnix: fresh,
		RollbackError: "wendyos-update reported nothing to roll back",
		Services: []*agentpb.GetOSUpdateStatusResponse_ServiceResult{
			{Unit: "avahi-daemon.service", Status: agentpb.GetOSUpdateStatusResponse_ServiceResult_STATUS_FAILED, Reason: "timed out"},
		},
	}
	commitFailed := &agentpb.GetOSUpdateStatusResponse{
		HasResult:     true,
		Outcome:       agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMIT_FAILED,
		CreatedAtUnix: fresh,
		Note:          "wendyos-update commit failed: exit status 1 (tegra: ESRT capsule not staged)",
	}
	// A delegated (wendyos-update health.d) rollback has no per-service results;
	// the reason is carried in Note and must still reach the user.
	delegatedRolledBack := &agentpb.GetOSUpdateStatusResponse{
		HasResult:     true,
		Outcome:       agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK,
		OldOsVersion:  "WendyOS-0.10.4",
		CreatedAtUnix: fresh,
		Note:          "wendyos-update commit failed: exit status 1 (pending update is marked failed; run rollback)",
	}
	// A rollback-failed record can also carry the commit-rejection reason in
	// Note; it must not be dropped alongside RollbackError.
	rollbackFailedWithNote := &agentpb.GetOSUpdateStatusResponse{
		HasResult:     true,
		Outcome:       agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLBACK_FAILED,
		CreatedAtUnix: fresh,
		Note:          "wendyos-update commit failed: exit status 1 (pending update is marked failed; run rollback)",
		RollbackError: "wendyos-update reported nothing to roll back",
	}

	// A rollback whose commit rejection matches none of the recognised
	// "never booted" signatures: the CLI cannot tell why, so it must not
	// invent a cause.
	unclassifiedRolledBack := &agentpb.GetOSUpdateStatusResponse{
		HasResult:     true,
		Outcome:       agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK,
		OldOsVersion:  "WendyOS-0.10.4",
		CreatedAtUnix: fresh,
		Note:          "wendyos-update commit failed: exit status 3 (something we have never seen)",
	}

	tests := []struct {
		name            string
		resp            *agentpb.GetOSUpdateStatusResponse
		rpcErr          error
		preVer          string
		postVer         string
		recordCleared   bool
		wantErr         bool
		wantContains    []string
		wantNotContains []string
	}{
		{
			name:         "committed is verified success",
			resp:         committed,
			preVer:       "WendyOS-0.10.4",
			postVer:      "WendyOS-0.11.0",
			wantErr:      false,
			wantContains: []string{"verified"},
		},
		{
			name: "same version committed on healthy new slot is verified success",
			resp: &agentpb.GetOSUpdateStatusResponse{
				HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
				OldOsVersion: "WendyOS-0.19.3", NewOsVersion: "WendyOS-0.19.3", CreatedAtUnix: fresh,
				EngineStatus: &agentpb.OSUpdateEngineStatus{CurrentSlot: "A", Slots: []*agentpb.OSUpdateEngineStatus_Slot{
					{Slot: "A", Booted: true, RootfsHealth: "normal"}, {Slot: "B"},
				}},
			},
			preVer: "WendyOS-0.19.3", postVer: "WendyOS-0.19.3",
			wantContains: []string{"verified"},
		},
		{
			name: "committed record with pending slot is not verified",
			resp: &agentpb.GetOSUpdateStatusResponse{
				HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
				NewOsVersion: "WendyOS-0.19.3", CreatedAtUnix: fresh,
				EngineStatus: &agentpb.OSUpdateEngineStatus{CurrentSlot: "A", Pending: &agentpb.OSUpdateEngineStatus_PendingUpdate{TargetSlot: "B"}},
			},
			preVer: "WendyOS-0.19.3", postVer: "WendyOS-0.19.3", wantErr: true,
			wantContains: []string{"pending"},
		},
		{
			name:    "committed for a version the device is not running is rejected",
			resp:    committed,
			preVer:  "WendyOS-0.10.4",
			postVer: "WendyOS-0.10.4",
			wantErr: true,
			wantContains: []string{
				"WendyOS-0.11.0",
				"WendyOS-0.10.4",
			},
		},
		{
			name:         "committed with unknown running version is trusted",
			resp:         committed,
			preVer:       "WendyOS-0.10.4",
			postVer:      "",
			wantErr:      false,
			wantContains: []string{"verified", "WendyOS-0.11.0"},
		},
		{
			name:    "rolled back reports failed services",
			resp:    rolledBack,
			preVer:  "WendyOS-0.10.4",
			postVer: "WendyOS-0.10.4",
			wantErr: true,
			wantContains: []string{
				"rolled back",
				"avahi-daemon.service",
				"timed out after 30s",
				"WendyOS-0.10.4",
			},
		},
		{
			name:    "delegated rollback surfaces the note when there are no service results",
			resp:    delegatedRolledBack,
			preVer:  "WendyOS-0.10.4",
			postVer: "WendyOS-0.10.4",
			wantErr: true,
			wantContains: []string{
				"rolled back",
				"WendyOS-0.10.4",
				"is marked failed",
			},
		},
		{
			// WDY-2200: the boot verifier marks the deployment failed before
			// commit, so health.d never runs. Blaming healthchecks sent a real
			// investigation to the wrong layer entirely.
			name:    "rollback for an OS that never booted does not blame healthchecks",
			resp:    delegatedRolledBack,
			preVer:  "WendyOS-0.10.4",
			postVer: "WendyOS-0.10.4",
			wantErr: true,
			wantContains: []string{
				"did not boot",
				"WendyOS-0.10.4",
			},
			wantNotContains: []string{"healthcheck"},
		},
		{
			name:            "rollback with an unrecognised reason does not blame healthchecks",
			resp:            unclassifiedRolledBack,
			preVer:          "WendyOS-0.10.4",
			postVer:         "WendyOS-0.10.4",
			wantErr:         true,
			wantContains:    []string{"rolled back", "something we have never seen"},
			wantNotContains: []string{"healthcheck"},
		},
		{
			// The agent-run CheckAll path genuinely is a healthcheck failure,
			// so that wording must survive.
			name:         "rollback with failed services still reports healthchecks",
			resp:         rolledBack,
			preVer:       "WendyOS-0.10.4",
			postVer:      "WendyOS-0.10.4",
			wantErr:      true,
			wantContains: []string{"healthcheck", "avahi-daemon.service"},
		},
		{
			name:            "rollback-failed for an OS that never booted does not blame healthchecks",
			resp:            rollbackFailedWithNote,
			preVer:          "WendyOS-0.10.4",
			postVer:         "WendyOS-0.11.0",
			wantErr:         true,
			wantContains:    []string{"did not boot", "nothing to roll back"},
			wantNotContains: []string{"healthcheck"},
		},
		{
			name:         "rollback failed reports degraded state",
			resp:         rollbackFailed,
			preVer:       "WendyOS-0.10.4",
			postVer:      "WendyOS-0.11.0",
			wantErr:      true,
			wantContains: []string{"avahi-daemon.service", "nothing to roll back"},
		},
		{
			name:    "rollback failed surfaces the note alongside the rollback error",
			resp:    rollbackFailedWithNote,
			preVer:  "WendyOS-0.10.4",
			postVer: "WendyOS-0.11.0",
			wantErr: true,
			wantContains: []string{
				"is marked failed",
				"nothing to roll back",
			},
		},
		{
			name:         "commit failed surfaces the captured reason",
			resp:         commitFailed,
			preVer:       "WendyOS-0.10.4",
			postVer:      "WendyOS-0.11.0",
			wantErr:      true,
			wantContains: []string{"commit", "ESRT capsule not staged"},
		},
		{
			name:            "unimplemented with unchanged version remains unverified",
			rpcErr:          status.Error(codes.Unimplemented, "unknown method"),
			preVer:          "WendyOS-0.10.4",
			postVer:         "WendyOS-0.10.4",
			wantErr:         true,
			wantContains:    []string{"WendyOS-0.10.4", "could not be verified"},
			wantNotContains: []string{"rolled back"},
		},
		{
			name:         "unimplemented with changed version succeeds without verification",
			rpcErr:       status.Error(codes.Unimplemented, "unknown method"),
			preVer:       "WendyOS-0.10.4",
			postVer:      "WendyOS-0.11.0",
			wantErr:      false,
			wantContains: []string{"WendyOS-0.11.0", "not supported"},
		},
		{
			name:            "no record with changed version succeeds without verification",
			resp:            &agentpb.GetOSUpdateStatusResponse{HasResult: false},
			preVer:          "WendyOS-0.10.4",
			postVer:         "WendyOS-0.11.0",
			wantErr:         false,
			wantContains:    []string{"fresh post-update health result was not available"},
			wantNotContains: []string{"not supported"},
		},
		{
			name: "boot clock skew with changed version does not claim unsupported health API",
			resp: &agentpb.GetOSUpdateStatusResponse{
				HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
				CreatedAtUnix: stale,
			},
			preVer: "WendyOS-0.19.3", postVer: "WendyOS-0.19.4",
			wantContains:    []string{"fresh post-update health result was not available"},
			wantNotContains: []string{"not supported", "critical services healthy"},
		},
		{
			name: "stale record with same version remains unverified",
			resp: &agentpb.GetOSUpdateStatusResponse{
				HasResult:     true,
				Outcome:       agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
				CreatedAtUnix: stale,
			},
			preVer:          "WendyOS-0.10.4",
			postVer:         "WendyOS-0.10.4",
			wantErr:         true,
			wantContains:    []string{"could not be verified"},
			wantNotContains: []string{"rolled back"},
		},
		{
			name:          "leftover record is not trusted although the agent clears records",
			resp:          leftoverByUnsyncedClock,
			preVer:        "WendyOS-0.19.4",
			postVer:       "WendyOS-0.19.4",
			recordCleared: true,
			wantErr:       true,
			wantContains:  []string{"could not be verified"},
		},
		{
			name:          "cleared record trusted despite unsynced device clock",
			resp:          committedByUnsyncedClock,
			preVer:        "WendyOS-0.19.5",
			postVer:       "WendyOS-0.19.5",
			recordCleared: true,
			wantErr:       false,
			wantContains:  []string{"verified", "WendyOS-0.19.5"},
		},
		{
			name:         "unknown post version without a result fails verification",
			resp:         &agentpb.GetOSUpdateStatusResponse{HasResult: false},
			preVer:       "WendyOS-0.10.4",
			postVer:      "",
			wantErr:      true,
			wantContains: []string{"could not be verified"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := evaluateOSUpdateOutcome(tc.resp, tc.rpcErr, tc.preVer, tc.postVer, osBuild{}, tc.recordCleared, now)
			if tc.wantErr && err == nil {
				t.Fatalf("error = nil, want non-nil; msg = %q", msg)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("error = %v, want nil; msg = %q", err, msg)
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q missing %q", msg, want)
				}
			}
			for _, unwanted := range tc.wantNotContains {
				if strings.Contains(strings.ToLower(msg), strings.ToLower(unwanted)) {
					t.Errorf("message %q must not mention %q", msg, unwanted)
				}
			}
			if err != nil {
				for _, unwanted := range tc.wantNotContains {
					if strings.Contains(strings.ToLower(err.Error()), strings.ToLower(unwanted)) {
						t.Errorf("error %q must not mention %q", err, unwanted)
					}
				}
			}
		})
	}
}

func TestRetryOSUpdateOutcomeWaitsForBootGate(t *testing.T) {
	now := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	baseline := osUpdateBaseline{resultAtUnix: now.Add(-10 * time.Minute).Unix(), bootedSlot: "B"}
	if !retryOSUpdateOutcome(&agentpb.GetOSUpdateStatusResponse{HasResult: false}, nil, now, baseline) {
		t.Fatal("agent-online response without a committed result ended the postboot wait")
	}
	if !retryOSUpdateOutcome(&agentpb.GetOSUpdateStatusResponse{
		HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		CreatedAtUnix: now.Add(-time.Hour).Unix(),
	}, nil, now, baseline) {
		t.Fatal("stale result ended the postboot wait")
	}
	if !retryOSUpdateOutcome(&agentpb.GetOSUpdateStatusResponse{
		HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		CreatedAtUnix: baseline.resultAtUnix,
	}, nil, now, baseline) {
		t.Fatal("previous attempt's fresh committed result ended the postboot wait")
	}
	if !retryOSUpdateOutcome(&agentpb.GetOSUpdateStatusResponse{
		HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		CreatedAtUnix: now.Unix(),
		EngineStatus:  &agentpb.OSUpdateEngineStatus{CurrentSlot: "B"},
	}, nil, now, baseline) {
		t.Fatal("unchanged booted slot ended the postboot wait")
	}
	if retryOSUpdateOutcome(&agentpb.GetOSUpdateStatusResponse{
		HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		CreatedAtUnix: now.Unix(),
		EngineStatus:  &agentpb.OSUpdateEngineStatus{CurrentSlot: "A"},
	}, nil, now, baseline) {
		t.Fatal("fresh committed result did not end the postboot wait")
	}
	if retryOSUpdateOutcome(nil, status.Error(codes.Unimplemented, "old agent"), now, baseline) {
		t.Fatal("unsupported status RPC must use the version fallback immediately")
	}
}

func TestEvaluateOSUpdateOutcomeSinceSameVersionSlotSwitch(t *testing.T) {
	now := time.Date(2026, 9, 24, 5, 0, 0, 0, time.UTC)
	oldRecordAt := time.Date(2026, 8, 6, 0, 0, 0, 0, time.UTC).Unix()
	baseline := osUpdateBaseline{resultAtUnix: oldRecordAt, bootedSlot: "A"}
	const version = "WendyOS-0.19.3"
	engine := func(current string, bootA, bootB bool, healthB string, pending bool) *agentpb.OSUpdateEngineStatus {
		st := &agentpb.OSUpdateEngineStatus{CurrentSlot: current, Slots: []*agentpb.OSUpdateEngineStatus_Slot{
			{Slot: "A", Booted: bootA, RootfsHealth: "normal"},
			{Slot: "B", Booted: bootB, RootfsHealth: healthB},
		}}
		if pending {
			st.Pending = &agentpb.OSUpdateEngineStatus_PendingUpdate{TargetSlot: "B"}
		}
		return st
	}
	response := func(st *agentpb.OSUpdateEngineStatus) *agentpb.GetOSUpdateStatusResponse {
		return &agentpb.GetOSUpdateStatusResponse{
			HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
			CreatedAtUnix: oldRecordAt, OldOsVersion: version, NewOsVersion: version,
			EngineStatus: st,
		}
	}
	tests := []struct {
		name       string
		resp       *agentpb.GetOSUpdateStatusResponse
		rpcErr     error
		baseline   osUpdateBaseline
		wantOK     bool
		wantString string
	}{
		{"stale committed receipt but healthy A-to-B switch", response(engine("B", false, true, "normal", false)), nil, baseline, true, "slot B"},
		{"stale rollback receipt but healthy A-to-B switch", &agentpb.GetOSUpdateStatusResponse{HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK, CreatedAtUnix: oldRecordAt, EngineStatus: engine("B", false, true, "normal", false)}, nil, baseline, true, "slot B"},
		{"missing receipt but healthy A-to-B switch", &agentpb.GetOSUpdateStatusResponse{EngineStatus: engine("B", false, true, "normal", false)}, nil, baseline, true, "slot B"},
		{"healthy B-to-A switch", &agentpb.GetOSUpdateStatusResponse{EngineStatus: &agentpb.OSUpdateEngineStatus{CurrentSlot: "A", Slots: []*agentpb.OSUpdateEngineStatus_Slot{{Slot: "A", Booted: true, RootfsHealth: "normal"}, {Slot: "B"}}}}, nil, osUpdateBaseline{bootedSlot: "B"}, true, "slot A"},
		{"Pi U-Boot B-to-A switch without reported health", &agentpb.GetOSUpdateStatusResponse{EngineStatus: &agentpb.OSUpdateEngineStatus{Connector: "ubootenv", CurrentSlot: "A", Slots: []*agentpb.OSUpdateEngineStatus_Slot{{Slot: "A", Booted: true}, {Slot: "B"}}, Diagnostics: map[string]string{"wendyos_boot_slot": "0", "wendyos_upgrade_available": "0"}}}, nil, osUpdateBaseline{resultAtUnix: oldRecordAt, bootedSlot: "B"}, true, "slot A"},
		{"unknown connector B-to-A switch without health", &agentpb.GetOSUpdateStatusResponse{EngineStatus: &agentpb.OSUpdateEngineStatus{Connector: "unknown", CurrentSlot: "A", Slots: []*agentpb.OSUpdateEngineStatus_Slot{{Slot: "A", Booted: true}, {Slot: "B"}}}}, nil, osUpdateBaseline{bootedSlot: "B"}, false, "unchanged version"},
		{"unchanged boot slot", response(engine("A", true, false, "normal", false)), nil, baseline, false, "unchanged version"},
		{"still pending", response(engine("B", false, true, "normal", true)), nil, baseline, false, "unchanged version"},
		{"unhealthy new slot", response(engine("B", false, true, "bad", false)), nil, baseline, false, "unchanged version"},
		{"unknown new slot health", response(engine("B", false, true, "", false)), nil, baseline, false, "unchanged version"},
		{"ambiguous booted slots", response(engine("B", true, true, "normal", false)), nil, baseline, false, "unchanged version"},
		{"duplicate slot entries", response(&agentpb.OSUpdateEngineStatus{CurrentSlot: "B", Slots: []*agentpb.OSUpdateEngineStatus_Slot{{Slot: "B", Booted: true, RootfsHealth: "normal"}, {Slot: "B"}}}), nil, baseline, false, "unchanged version"},
		{"incomplete slot list", response(&agentpb.OSUpdateEngineStatus{CurrentSlot: "B", Slots: []*agentpb.OSUpdateEngineStatus_Slot{{Slot: "B", Booted: true, RootfsHealth: "normal"}}}), nil, baseline, false, "unchanged version"},
		{"missing engine snapshot", response(nil), nil, baseline, false, "unchanged version"},
		{"status RPC failure", response(engine("B", false, true, "normal", false)), status.Error(codes.Unavailable, "disconnected"), baseline, false, "unchanged version"},
		{"fresh rollback takes precedence", &agentpb.GetOSUpdateStatusResponse{
			HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_ROLLED_BACK,
			CreatedAtUnix: now.Add(-time.Minute).Unix(), OldOsVersion: version, NewOsVersion: version,
			EngineStatus: engine("B", false, true, "normal", false),
		}, nil, baseline, false, "rolled back"},
		{"fresh commit failure takes precedence", &agentpb.GetOSUpdateStatusResponse{
			HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMIT_FAILED,
			CreatedAtUnix: now.Add(-time.Minute).Unix(), OldOsVersion: version, NewOsVersion: version,
			EngineStatus: engine("B", false, true, "normal", false),
		}, nil, baseline, false, "commit"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := evaluateOSUpdateOutcomeSince(tc.resp, tc.rpcErr, version, version, osBuild{}, tc.baseline, now)
			if (err == nil) != tc.wantOK || !strings.Contains(strings.ToLower(msg+" "+errorText(err)), strings.ToLower(tc.wantString)) {
				t.Fatalf("message=%q error=%v; want success=%v and text %q", msg, err, tc.wantOK, tc.wantString)
			}
		})
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestIsLoopbackHostIdentifiesAPortForwardedDevice(t *testing.T) {
	// A VM answers on the host's loopback through a port forward. It reports no
	// WiFi but is not offline, and the local artifact server could only ever
	// advertise a loopback address, which inside the guest is the guest.
	cases := []struct {
		host string
		want bool
	}{
		{"127.0.0.1:50051", true},
		{"127.0.0.1", true},
		{"::1", true},
		{"[::1]:50051", true},
		{"localhost:50051", true},
		{"192.168.2.253:50051", false},
		{"169.254.198.132", false},
		{"rpi5.local:50051", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := agentdial.IsLoopbackHost(tc.host); got != tc.want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

// fakeOSUpdateAgent records the order of the RPCs an OS update makes.
type fakeOSUpdateAgent struct {
	agentpb.UnimplementedWendyAgentServiceServer
	statusErr error
	mu        sync.Mutex
	calls     []string
}

func (s *fakeOSUpdateAgent) record(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *fakeOSUpdateAgent) GetOSUpdateStatus(context.Context, *agentpb.GetOSUpdateStatusRequest) (*agentpb.GetOSUpdateStatusResponse, error) {
	s.record("status")
	return &agentpb.GetOSUpdateStatusResponse{}, s.statusErr
}

func (s *fakeOSUpdateAgent) UpdateOS(_ *agentpb.UpdateOSRequest, stream grpc.ServerStreamingServer[agentpb.UpdateOSResponse]) error {
	s.record("update")
	return stream.Send(&agentpb.UpdateOSResponse{ResponseType: &agentpb.UpdateOSResponse_Completed_{
		Completed: &agentpb.UpdateOSResponse_Completed{RebootRequired: true},
	}})
}

// The probe must run before the update starts: afterwards the device is
// rebooting. A failed probe cannot establish that the agent clears old records.
func TestApplyOSUpdateAsksAboutRecordsBeforeStreaming(t *testing.T) {
	for _, tc := range []struct {
		name      string
		statusErr error
		want      bool
	}{
		{"current agent", nil, true},
		{"transient probe failure", status.Error(codes.Unavailable, "reset"), false},
		{"agent without the status RPC", status.Error(codes.Unimplemented, "unknown method"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := &fakeOSUpdateAgent{statusErr: tc.statusErr}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := grpc.NewServer()
			agentpb.RegisterWendyAgentServiceServer(srv, agent)
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(srv.Stop)
			cc, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cc.Close() })

			recordCleared, err := applyOSUpdate(context.Background(),
				&grpcclient.AgentConnection{AgentService: agentpb.NewWendyAgentServiceClient(cc)}, "http://host/a.wendy", false)
			if err != nil {
				t.Fatalf("applyOSUpdate: %v", err)
			}
			if recordCleared != tc.want {
				t.Errorf("recordCleared = %v, want %v", recordCleared, tc.want)
			}
			if got := strings.Join(agent.calls, ","); got != "status,update" {
				t.Errorf("calls = %s, want status,update", got)
			}
		})
	}
}
