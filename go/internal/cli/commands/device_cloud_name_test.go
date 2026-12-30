package commands

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

func TestKnownCloudNameSkipsProviderAndDNSDiscovery(t *testing.T) {
	stubUnresolvedCloudPinSideEffects(t)
	setTempConfig(t, &config.Config{
		Auth:       []config.AuthConfig{{CloudGRPC: "cloud.test:443", Certificates: []config.CertificateInfo{{OrganizationID: 7}}}},
		DevicePins: map[string]config.DevicePin{"known-camera": {OrgID: 7, CloudGRPC: "cloud.test:443", AssetID: "42", Source: config.PinSourceCloud}},
	})
	oldFind, oldLookup, oldMesh := findDeviceByIDFn, cliDial.LookupHost, meshDirectoryRead
	t.Cleanup(func() { findDeviceByIDFn, cliDial.LookupHost, meshDirectoryRead = oldFind, oldLookup, oldMesh })
	meshDirectoryRead = func(context.Context) (sessionbroker.OperatorDirectory, error) {
		return sessionbroker.OperatorDirectory{}, nil
	}
	findDeviceByIDFn = func(context.Context, string) *SelectedDevice {
		t.Error("known Cloud agent scanned external providers")
		return nil
	}
	cliDial.LookupHost = func(context.Context, string) ([]string, error) {
		t.Error("known Cloud agent attempted local DNS")
		return nil, unresolvedCloudNameError()
	}
	want := &grpcclient.AgentConnection{}
	calls := 0
	connectCloudLookupFn = func(_ context.Context, auth *config.AuthConfig, name, _ string, expected *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
		calls++
		if auth.CloudGRPC != "cloud.test:443" || name != "42" || expected == nil || expected.OrgID != 7 || expected.EntityID != "42" {
			t.Fatal("Cloud shortcut lost the pinned device or session")
		}
		return want, nil
	}
	selected, err := resolveTarget(context.Background(), SelectDevice("known-camera"), SuppressUpdateCheck())
	if err != nil || selected == nil || selected.Agent != want || calls != 1 {
		t.Fatalf("known Cloud connection = %v, %v; calls=%d", selected, err, calls)
	}
}

// stubKnownCloudNameLocalPath pins known-camera through Cloud and keeps the
// local path offline. It reports how often local DNS was asked for the name.
func stubKnownCloudNameLocalPath(t *testing.T) *int {
	t.Helper()
	restoreDeviceGlobals(t)
	stubNonInteractive(t)
	stubUnresolvedCloudPinSideEffects(t)
	setPinCache(t)
	// Real credentials, so the local mTLS dial reaches name resolution.
	auth, _ := legacyLiteTestPKI(t, 7, certs.AssetURN(7, 42))
	auth.CloudGRPC = "cloud.test:443"
	setTempConfig(t, &config.Config{
		Auth:       []config.AuthConfig{*auth},
		DevicePins: map[string]config.DevicePin{"known-camera": {OrgID: 7, CloudGRPC: "cloud.test:443", AssetID: "42", Source: config.PinSourceCloud}},
	})
	t.Setenv("WENDY_AGENT_SOCKET", "")
	oldLookup, oldBrowse, oldDiscover := cliDial.LookupHost, cliDial.BrowseLAN, discoverLANDevices
	oldUSB, oldFind, oldMesh, oldResolver := usbDirectCandidatesFn, findDeviceByIDFn, meshDirectoryRead, net.DefaultResolver
	t.Cleanup(func() {
		cliDial.LookupHost, cliDial.BrowseLAN, discoverLANDevices = oldLookup, oldBrowse, oldDiscover
		usbDirectCandidatesFn, findDeviceByIDFn, meshDirectoryRead, net.DefaultResolver = oldUSB, oldFind, oldMesh, oldResolver
	})
	meshDirectoryRead = func(context.Context) (sessionbroker.OperatorDirectory, error) {
		return sessionbroker.OperatorDirectory{}, nil
	}
	// gRPC retries DNS itself after the CLI's resolver misses.
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, unresolvedCloudNameError()
		},
	}
	lookups := 0
	cliDial.LookupHost = func(_ context.Context, host string) ([]string, error) {
		if host == "known-camera" {
			lookups++
		}
		return nil, unresolvedCloudNameError()
	}
	cliDial.BrowseLAN = func(context.Context, time.Duration) ([]models.LANDevice, error) { return nil, nil }
	discoverLANDevices = cliDial.BrowseLAN
	usbDirectCandidatesFn = func() []discovery.USBDirectCandidate { return nil }
	findDeviceByIDFn = func(context.Context, string) *SelectedDevice { return nil }
	return &lookups
}

var knownCloudNameOptions = []resolveOption{SelectDevice("known-camera"), SuppressUpdateCheck(), SuppressProvisioningHint(), DisableSessionBroker(), NonInteractive()}

func TestKnownCloudNameFailureFallsBackToLocalPath(t *testing.T) {
	stubKnownCloudNameLocalPath(t)
	offline := commandErrorf(errDeviceOffline, "device is enrolled but offline")
	calls := 0
	connectCloudLookupFn = func(context.Context, *config.AuthConfig, string, string, *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
		calls++
		return nil, offline
	}
	local := &SelectedDevice{Agent: &grpcclient.AgentConnection{}}
	findDeviceByIDFn = func(_ context.Context, device string) *SelectedDevice {
		if device != "known-camera" {
			t.Errorf("local path looked up %q", device)
		}
		return local
	}
	selected, err := resolveTarget(context.Background(), knownCloudNameOptions...)
	if err != nil || selected != local || calls != 1 {
		t.Fatalf("selection = %v, %v; Cloud calls=%d; want the local device after one Cloud lookup", selected, err, calls)
	}
}

func TestKnownCloudNameFailureReportsCloudErrorAfterLocalMiss(t *testing.T) {
	lookups := stubKnownCloudNameLocalPath(t)
	for _, want := range []error{
		commandErrorf(errDeviceOffline, "device is enrolled but offline"),
		noPinnedCloudLogin("No Cloud login matches the organization saved for device %q.", "known-camera"),
		// A Cloud-side resolver miss must not trigger an unpinned retry either.
		unresolvedCloudNameError(),
	} {
		*lookups = 0
		calls := 0
		connectCloudLookupFn = func(context.Context, *config.AuthConfig, string, string, *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
			calls++
			return nil, want
		}
		_, err := resolveTarget(context.Background(), knownCloudNameOptions...)
		var resolved *cloudNameResolutionError
		if !errors.Is(err, want) || !errors.As(err, &resolved) || calls != 1 || *lookups == 0 {
			t.Fatalf("error = %v; Cloud calls=%d, local lookups=%d; want Cloud's error after one lookup and a local attempt", err, calls, *lookups)
		}
	}
}

func TestKnownCloudNameRefusalSkipsLocalPath(t *testing.T) {
	lookups := stubKnownCloudNameLocalPath(t)
	findDeviceByIDFn = func(context.Context, string) *SelectedDevice {
		t.Error("refused Cloud name scanned external providers")
		return nil
	}
	for _, want := range []error{agentdial.RefuseIdentity("saved device identity changed"), context.Canceled} {
		connectCloudLookupFn = func(context.Context, *config.AuthConfig, string, string, *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
			return nil, want
		}
		if _, err := resolveTarget(context.Background(), knownCloudNameOptions...); !errors.Is(err, want) || *lookups != 0 {
			t.Fatalf("error = %v, local lookups=%d; want the refusal without a local attempt", err, *lookups)
		}
	}
}

func TestKnownCloudNameLeavesOtherSelectorsAlone(t *testing.T) {
	stubUnresolvedCloudPinSideEffects(t)
	for _, tc := range []struct{ name, source, endpoint, asset string }{
		{"unknown", "", "", ""},
		{"lan-camera", config.PinSourceLAN, "cloud.test:443", "42"},
		{"old-camera", "", "cloud.test:443", "42"},
		{"org-only", config.PinSourceCloud, "cloud.test:443", ""},
		{"camera.local", config.PinSourceCloud, "cloud.test:443", "42"},
		{"192.168.1.42", config.PinSourceCloud, "cloud.test:443", "42"},
		{"adb:camera", config.PinSourceCloud, "cloud.test:443", "42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTempConfig(t, &config.Config{DevicePins: map[string]config.DevicePin{tc.name: {
				OrgID: 7, CloudGRPC: tc.endpoint, AssetID: tc.asset, Source: tc.source,
			}}})
			if _, matched, err := connectKnownCloudName(context.Background(), tc.name, resolveConfig{}); matched || err != nil {
				t.Fatalf("selector %q intercepted: matched=%v err=%v", tc.name, matched, err)
			}
		})
	}
}

func unresolvedCloudNameError() error {
	return &net.DNSError{Name: "ci-mesh-2", Err: "no such host", IsNotFound: true}
}

func stubUnresolvedCloudPinSideEffects(t *testing.T) {
	t.Helper()
	t.Setenv(runNoCloudFallbackEnv, "")
	oldCloud, oldFresh, oldUpdate := connectCloudLookupFn, ensureFreshCertificateFn, checkAndOfferUpdateFn
	t.Cleanup(func() {
		connectCloudLookupFn, ensureFreshCertificateFn, checkAndOfferUpdateFn = oldCloud, oldFresh, oldUpdate
	})
	ensureFreshCertificateFn = func(context.Context, *config.AuthConfig) error { return nil }
	connectCloudLookupFn = func(context.Context, *config.AuthConfig, string, string, *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
		t.Fatal("refused Cloud session reached device discovery or connection")
		return nil, nil
	}
	checkAndOfferUpdateFn = func(context.Context, *grpcclient.AgentConnection) (*grpcclient.AgentConnection, error) {
		t.Fatal("refused Cloud session reached the update check")
		return nil, nil
	}
}

func TestUnresolvedCloudNameSelectsPinnedSessionBeforeCurrentContext(t *testing.T) {
	const tenant = "8a53be77-2a69-464f-8f73-83643fe0beaa"
	const otherTenant = "ed6e09f3-d287-450b-a053-e4554f3c70ed"
	const asset = "7791d76e-a942-4a8e-b582-063d063b5623"
	for _, tc := range []struct {
		name      string
		pin       config.DevicePin
		principal string
		selector  string
		expected  *certs.WendyIdentity
		alias     bool
	}{
		{
			name: "legacy asset pin",
			pin:  config.DevicePin{OrgID: 7, CloudGRPC: "grpc.a.sh:443", AssetID: "42"}, selector: "42",
			expected: &certs.WendyIdentity{OrgID: 7, EntityType: certs.EntityAsset, EntityID: "42"},
		},
		{
			name: "legacy organization-only pin",
			pin:  config.DevicePin{OrgID: 7, CloudGRPC: "grpc.a.sh:443"}, selector: "ci-mesh-2",
		},
		{
			name: "tenant pin with zero legacy organization",
			pin: config.DevicePin{CloudGRPC: "grpc.a.sh:443", AssetID: asset,
				Principal: "spiffe://wendy.sh/tenant/" + tenant + "/device/" + asset},
			principal: "spiffe://wendy.sh/tenant/" + tenant + "/operator/test", selector: asset,
			expected: &certs.WendyIdentity{TenantUUID: tenant, EntityType: certs.EntityAsset, EntityID: asset,
				Principal: "spiffe://wendy.sh/tenant/" + tenant + "/device/" + asset},
		},
		{
			name: "selected pin governs over conflicting discovery alias",
			pin:  config.DevicePin{OrgID: 7, CloudGRPC: "grpc.a.sh:443", AssetID: "42", Source: config.PinSourceCloud}, selector: "42",
			expected: &certs.WendyIdentity{OrgID: 7, EntityType: certs.EntityAsset, EntityID: "42"}, alias: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubUnresolvedCloudPinSideEffects(t)
			stubNonInteractive(t)
			pins := map[string]config.DevicePin{"ci-mesh-2": tc.pin}
			if tc.alias {
				setPinCache(t, discoverycache.Entry{ID: "device-42", Hostname: "ci-mesh-2.local", DisplayName: "saved-device"})
				pins = map[string]config.DevicePin{
					"ci-mesh-2":    tc.pin,
					"saved-device": {OrgID: 9, CloudGRPC: "grpc.b.sh:443", AssetID: "99", Source: config.PinSourceCloud},
				}
			} else {
				setPinCache(t)
			}
			matching := config.AuthConfig{Name: "saved", CloudGRPC: tc.pin.CloudGRPC,
				Certificates: []config.CertificateInfo{{OrganizationID: tc.pin.OrgID, PrincipalURI: tc.principal}}}
			otherScope := config.AuthConfig{Name: "current", CloudGRPC: tc.pin.CloudGRPC,
				Certificates: []config.CertificateInfo{{OrganizationID: 9}}}
			if tc.principal != "" {
				otherScope.Certificates = []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + otherTenant + "/operator/test"}}
			}
			otherEndpoint := matching
			otherEndpoint.Name, otherEndpoint.CloudGRPC = "other-cloud", "grpc.b.sh:443"
			setTempConfig(t, &config.Config{
				Auth: []config.AuthConfig{otherScope, otherEndpoint, matching}, DevicePins: pins,
				CurrentContext: otherScope.Name, DefaultCloudGRPC: otherEndpoint.CloudGRPC, DefaultOrgID: 9,
			})
			prepared, connected := false, false
			ensureFreshCertificateFn = func(_ context.Context, selected *config.AuthConfig) error {
				if selected.Name != matching.Name || selected.CloudGRPC != matching.CloudGRPC {
					t.Fatalf("prepared session %q on %q, want saved session", selected.Name, selected.CloudGRPC)
				}
				prepared = true
				return nil
			}
			want := &grpcclient.AgentConnection{Host: "ci-mesh-2", IsMTLS: true}
			connectCloudLookupFn = func(_ context.Context, selected *config.AuthConfig, name, _ string, expected *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
				connected = true
				if !prepared || selected.Name != matching.Name || selected.CloudGRPC != matching.CloudGRPC ||
					selected.Certificates[0].OrganizationID != matching.Certificates[0].OrganizationID ||
					selected.Certificates[0].TenantUUID() != matching.Certificates[0].TenantUUID() || name != tc.selector {
					t.Fatalf("Cloud selection = session %q on %q, selector %q, prepared=%v; want saved session and %q", selected.Name, selected.CloudGRPC, name, prepared, tc.selector)
				}
				if tc.expected == nil {
					if expected != nil {
						t.Fatalf("expected identity = %+v, want nil for organization-only pin", expected)
					}
				} else if expected == nil || *expected != *tc.expected {
					t.Fatalf("expected identity = %+v, want %+v", expected, tc.expected)
				}
				return want, nil
			}
			conn, err, attempted := connectUnresolvedCloudName(context.Background(), "ci-mesh-2", unresolvedCloudNameError(), SuppressUpdateCheck())
			if err != nil || conn != want || !attempted || !connected {
				t.Fatalf("connection = %p, %v, attempted=%v, connected=%v; want saved device", conn, err, attempted, connected)
			}
		})
	}
}

func TestUnresolvedCloudNameRefusesSessionsOutsidePin(t *testing.T) {
	const tenant = "8a53be77-2a69-464f-8f73-83643fe0beaa"
	const otherTenant = "ed6e09f3-d287-450b-a053-e4554f3c70ed"
	for _, tc := range []struct {
		name string
		pin  config.DevicePin
		auth config.AuthConfig
	}{
		{
			name: "legacy organization-only pin rejects another organization",
			pin:  config.DevicePin{OrgID: 7, CloudGRPC: "grpc.a.sh:443"},
			auth: config.AuthConfig{CloudGRPC: "grpc.a.sh:443", Certificates: []config.CertificateInfo{{OrganizationID: 9}}},
		},
		{
			name: "same organization and asset on another endpoint",
			pin:  config.DevicePin{OrgID: 7, CloudGRPC: "grpc.a.sh:443", AssetID: "42"},
			auth: config.AuthConfig{CloudGRPC: "grpc.b.sh:443", Certificates: []config.CertificateInfo{{OrganizationID: 7}}},
		},
		{
			name: "same legacy organization but different tenant",
			pin:  config.DevicePin{OrgID: 7, CloudGRPC: "grpc.a.sh:443", AssetID: "42", Principal: "spiffe://wendy.sh/tenant/" + tenant + "/device/test"},
			auth: config.AuthConfig{CloudGRPC: "grpc.a.sh:443", Certificates: []config.CertificateInfo{{OrganizationID: 7, PrincipalURI: "spiffe://wendy.sh/tenant/" + otherTenant + "/operator/test"}}},
		},
		{
			name: "zero legacy organization cannot match another tenant",
			pin:  config.DevicePin{CloudGRPC: "grpc.a.sh:443", AssetID: "42", Principal: "spiffe://wendy.sh/tenant/" + tenant + "/device/test"},
			auth: config.AuthConfig{CloudGRPC: "grpc.a.sh:443", Certificates: []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + otherTenant + "/operator/test"}}},
		},
		{
			name: "tenant pin cannot use legacy-only session",
			pin:  config.DevicePin{OrgID: 7, CloudGRPC: "grpc.a.sh:443", AssetID: "42", Principal: "spiffe://wendy.sh/tenant/" + tenant + "/device/test"},
			auth: config.AuthConfig{CloudGRPC: "grpc.a.sh:443", Certificates: []config.CertificateInfo{{OrganizationID: 7}}},
		},
		{
			name: "legacy pin cannot use tenant session with same organization field",
			pin:  config.DevicePin{OrgID: 7, CloudGRPC: "grpc.a.sh:443", AssetID: "42"},
			auth: config.AuthConfig{CloudGRPC: "grpc.a.sh:443", Certificates: []config.CertificateInfo{{OrganizationID: 7, PrincipalURI: "spiffe://wendy.sh/tenant/" + tenant + "/operator/test"}}},
		},
		{
			name: "malformed principal cannot fall back to legacy organization",
			pin:  config.DevicePin{OrgID: 7, CloudGRPC: "grpc.a.sh:443", AssetID: "42", Principal: "invalid-principal"},
			auth: config.AuthConfig{CloudGRPC: "grpc.a.sh:443", Certificates: []config.CertificateInfo{{OrganizationID: 7}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubUnresolvedCloudPinSideEffects(t)
			setPinCache(t)
			setTempConfig(t, &config.Config{Auth: []config.AuthConfig{tc.auth}, DevicePins: map[string]config.DevicePin{"ci-mesh-2": tc.pin}})
			ensureFreshCertificateFn = func(context.Context, *config.AuthConfig) error {
				t.Fatal("unrelated session reached certificate preparation")
				return nil
			}
			conn, err, attempted := connectUnresolvedCloudName(context.Background(), "ci-mesh-2", unresolvedCloudNameError())
			if conn != nil || !attempted {
				t.Fatalf("connection = %v, %v, attempted=%v; want refusal", conn, err, attempted)
			}
			assertNoPinnedCloudLogin(t, err)
		})
	}
}

// No device answered, so a missing login must not read as an identity
// refusal, and it names the unpin a migrated organization needs.
func assertNoPinnedCloudLogin(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, config.ErrNotLoggedIn) || errors.Is(err, agentdial.ErrDeviceIdentityRefused) || ErrorClass(err) != "auth_required" {
		t.Fatalf("error = %v (class %q); want an authentication failure, not an identity refusal", err, ErrorClass(err))
	}
	if !strings.Contains(err.Error(), "wendy device unpin ci-mesh-2") {
		t.Fatalf("error = %q; want the unpin command", err)
	}
}

// LAN pins written before tenant-aware endpoint mapping can record another
// tenant's endpoint. The tenant alone selects the session.
func TestUnresolvedCloudNameMatchesTenantPinOnAnyEndpoint(t *testing.T) {
	const prodTenant = "8a53be77-2a69-464f-8f73-83643fe0beaa"
	const stagingTenant = "ed6e09f3-d287-450b-a053-e4554f3c70ed"
	const device = "7791d76e-a942-4a8e-b582-063d063b5623"
	stubUnresolvedCloudPinSideEffects(t)
	setPinCache(t)
	prod := config.AuthConfig{Name: "prod", CloudGRPC: "grpc.prod.sh:443",
		Certificates: []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + prodTenant + "/operator/test"}}}
	staging := config.AuthConfig{Name: "staging", CloudGRPC: "grpc.staging.sh:443",
		Certificates: []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + stagingTenant + "/operator/test"}}}
	pin := config.DevicePin{CloudGRPC: prod.CloudGRPC, AssetID: device, Principal: certs.DeviceSPIFFEURI(stagingTenant, device)}
	setTempConfig(t, &config.Config{
		Auth: []config.AuthConfig{prod, staging}, CurrentContext: prod.Name,
		DevicePins: map[string]config.DevicePin{"ci-mesh-2": pin},
	})
	want := &grpcclient.AgentConnection{Host: "ci-mesh-2", IsMTLS: true}
	connectCloudLookupFn = func(_ context.Context, selected *config.AuthConfig, name, _ string, expected *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
		if selected.Name != staging.Name || name != device || expected == nil || expected.Principal != pin.Principal {
			t.Fatalf("Cloud lookup = session %q, selector %q, expected %+v; want the staging tenant's session and pinned device", selected.Name, name, expected)
		}
		return want, nil
	}
	conn, err, attempted := connectUnresolvedCloudName(context.Background(), "ci-mesh-2", unresolvedCloudNameError(), SuppressUpdateCheck())
	if conn != want || err != nil || !attempted {
		t.Fatalf("connection = %p, %v, attempted=%v; want the pinned tenant device", conn, err, attempted)
	}
}

func TestUnresolvedCloudNameRechecksPinAfterCertificatePreparation(t *testing.T) {
	const tenant = "8a53be77-2a69-464f-8f73-83643fe0beaa"
	const otherTenant = "ed6e09f3-d287-450b-a053-e4554f3c70ed"
	for _, change := range []string{"organization", "endpoint", "tenant", "renewed onto tenant PKI"} {
		t.Run(change, func(t *testing.T) {
			stubUnresolvedCloudPinSideEffects(t)
			setPinCache(t)
			pin := config.DevicePin{OrgID: 7, CloudGRPC: "grpc.a.sh:443", AssetID: "42"}
			auth := config.AuthConfig{CloudGRPC: pin.CloudGRPC, Certificates: []config.CertificateInfo{{OrganizationID: 7}}}
			if change == "tenant" {
				pin.Principal = "spiffe://wendy.sh/tenant/" + tenant + "/device/test"
				auth.Certificates[0].PrincipalURI = "spiffe://wendy.sh/tenant/" + tenant + "/operator/test"
			}
			setTempConfig(t, &config.Config{Auth: []config.AuthConfig{auth}, DevicePins: map[string]config.DevicePin{"ci-mesh-2": pin}})
			prepared := false
			ensureFreshCertificateFn = func(_ context.Context, selected *config.AuthConfig) error {
				prepared = true
				switch change {
				case "organization":
					selected.Certificates[0].OrganizationID = 9
				case "endpoint":
					selected.CloudGRPC = "grpc.b.sh:443"
				case "tenant":
					selected.Certificates[0].PrincipalURI = "spiffe://wendy.sh/tenant/" + otherTenant + "/operator/test"
				case "renewed onto tenant PKI":
					selected.Certificates[0].PrincipalURI = "spiffe://wendy.sh/tenant/" + tenant + "/operator/test"
				}
				return nil
			}
			conn, err, attempted := connectUnresolvedCloudName(context.Background(), "ci-mesh-2", unresolvedCloudNameError())
			if !prepared || conn != nil || !attempted {
				t.Fatalf("connection = %v, %v, attempted=%v, prepared=%v; want refusal after preparation", conn, err, attempted, prepared)
			}
			assertNoPinnedCloudLogin(t, err)
		})
	}
}

func TestNamedCloudDeviceResolvesThroughBothAgentEntryPoints(t *testing.T) {
	for _, entry := range []string{"connectToAgent", "resolveTarget"} {
		t.Run(entry, func(t *testing.T) {
			restoreDeviceGlobals(t)
			stubNonInteractive(t)
			setPinCache(t)
			writePinTestConfig(t, nil)
			t.Setenv("WENDY_AGENT_SOCKET", "")
			t.Setenv(runNoCloudFallbackEnv, "")
			deviceFlag = "ci-mesh-2"
			oldLookup, oldBrowse, oldDiscover := cliDial.LookupHost, cliDial.BrowseLAN, discoverLANDevices
			oldUSB, oldFind := usbDirectCandidatesFn, findDeviceByIDFn
			oldCloud, oldResolver := connectCloudLookupFn, net.DefaultResolver
			t.Cleanup(func() {
				cliDial.LookupHost, cliDial.BrowseLAN, discoverLANDevices = oldLookup, oldBrowse, oldDiscover
				usbDirectCandidatesFn, findDeviceByIDFn = oldUSB, oldFind
				connectCloudLookupFn, net.DefaultResolver = oldCloud, oldResolver
			})
			// gRPC retries DNS itself after the CLI's resolver misses. Keep that
			// lookup offline too; CI resolvers may return SERVFAIL for bare names.
			net.DefaultResolver = &net.Resolver{
				PreferGo: true,
				Dial: func(context.Context, string, string) (net.Conn, error) {
					return nil, unresolvedCloudNameError()
				},
			}
			cliDial.LookupHost = func(context.Context, string) ([]string, error) { return nil, unresolvedCloudNameError() }
			cliDial.BrowseLAN = func(context.Context, time.Duration) ([]models.LANDevice, error) { return nil, nil }
			discoverLANDevices = cliDial.BrowseLAN
			usbDirectCandidatesFn = func() []discovery.USBDirectCandidate { return nil }
			findDeviceByIDFn = func(context.Context, string) *SelectedDevice { return nil }
			want := &grpcclient.AgentConnection{Host: "ci-mesh-2", IsMTLS: true}
			calls := 0
			connectCloudLookupFn = func(_ context.Context, _ *config.AuthConfig, name, _ string, expected *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
				calls++
				if name != deviceFlag || expected != nil {
					t.Fatalf("cloud selection = %q, %+v; want the explicitly named device", name, expected)
				}
				return want, nil
			}
			opts := []resolveOption{SuppressUpdateCheck(), SuppressProvisioningHint(), DisableSessionBroker(), NonInteractive(), ExcludeProviders("local")}
			var got *grpcclient.AgentConnection
			var err error
			if entry == "connectToAgent" {
				got, err = connectToAgent(context.Background(), opts...)
			} else {
				var selected *SelectedDevice
				selected, err = resolveTarget(context.Background(), opts...)
				if selected != nil {
					got = selected.Agent
				}
			}
			if err != nil || got != want || calls != 1 {
				t.Fatalf("connection = %p, %v; cloud calls=%d", got, err, calls)
			}
		})
	}
}

func TestUnresolvedCloudNamePreservesPinnedIdentityAndCloudErrors(t *testing.T) {
	setPinCache(t)
	writePinTestConfig(t, map[string]config.DevicePin{
		"ci-mesh-2": {OrgID: 7, CloudGRPC: "grpc.a.sh:443", AssetID: "42"},
	})
	t.Setenv(runNoCloudFallbackEnv, "")
	old := connectCloudLookupFn
	t.Cleanup(func() { connectCloudLookupFn = old })
	for _, want := range []error{
		&errCloudDeviceNotFound{name: "ci-mesh-2"},
		commandErrorf(errDeviceAmbiguous, "multiple devices match"),
		commandErrorf(errDeviceOffline, "device is enrolled but offline"),
		agentdial.RefuseIdentity("saved device identity changed"),
	} {
		connectCloudLookupFn = func(_ context.Context, _ *config.AuthConfig, name, _ string, expected *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
			if name != "42" || expected == nil || expected.EntityID != "42" || expected.OrgID != 7 {
				t.Fatalf("cloud selection = %q, %+v; want pinned asset 42 in org 7", name, expected)
			}
			return nil, want
		}
		conn, err, attempted := connectUnresolvedCloudName(context.Background(), "ci-mesh-2", unresolvedCloudNameError())
		if conn != nil || !attempted || !errors.Is(err, want) {
			t.Fatalf("connection = %v, %v, attempted=%v; want original Cloud error %v", conn, err, attempted, want)
		}
	}
}

func TestUnresolvedCloudNameNeverReinterpretsEndpointsOrRefusals(t *testing.T) {
	setTempConfig(t, &config.Config{Auth: []config.AuthConfig{{CloudGRPC: "cloud.example:443"}}})
	t.Setenv(runNoCloudFallbackEnv, "")
	old := connectCloudLookupFn
	t.Cleanup(func() { connectCloudLookupFn = old })
	connectCloudLookupFn = func(context.Context, *config.AuthConfig, string, string, *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
		t.Fatal("Cloud must not replace the requested endpoint or bypass a refusal")
		return nil, nil
	}
	for _, device := range []string{"", "192.168.100.111", "ci-mesh-2:50051", "ci-mesh-2.local", "ci-mesh-2.example.com", "[::1]:50051", "vm:ci-mesh-2", "cloud://cloud.example/tenant/t/asset/a"} {
		if _, _, attempted := connectUnresolvedCloudName(context.Background(), device, unresolvedCloudNameError()); attempted {
			t.Errorf("attempted Cloud lookup for %q", device)
		}
	}
	for _, cause := range []error{context.Canceled, agentdial.ErrDeviceIdentityRefused, agentdial.ErrProvisionedAgentUnauthorized, agentdial.ErrTLSHandshakeRejected} {
		// Include a resolver miss to prove the refusal wins over that evidence.
		if _, _, attempted := connectUnresolvedCloudName(context.Background(), "ci-mesh-2", errors.Join(cause, unresolvedCloudNameError())); attempted {
			t.Errorf("attempted Cloud lookup after %v", cause)
		}
	}
	if _, _, attempted := connectUnresolvedCloudName(context.Background(), "ci-mesh-2", errors.New("connection refused")); attempted {
		t.Error("a failed resolved endpoint fell back to Cloud")
	}
	t.Setenv(runNoCloudFallbackEnv, "1")
	if _, _, attempted := connectUnresolvedCloudName(context.Background(), "ci-mesh-2", unresolvedCloudNameError()); attempted {
		t.Error("MCP-pinned target fell back to Cloud")
	}
}
