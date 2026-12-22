package commands

import (
	"context"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/nearby"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// discover's probe reports the identity the agent proved over mTLS, so a row
// built from the cache (no advertised principal) can merge with its mesh row.
// The unpinned case catches an identity copied from the pin, not the peer.
func TestDiscoverProbeReportsVerifiedDeviceIdentity(t *testing.T) {
	const principal = "spiffe://wendy.sh/tenant/2558fd76-afc7-466e-9613-6b715296a526/device/606f284d-a8ea-46ba-9e4e-a6403c839c8b"
	for _, pinned := range []bool{true, false} {
		name := map[bool]string{true: "pinned", false: "first contact"}[pinned]
		t.Run(name, func(t *testing.T) {
			auth := oidcEnrollmentAuth(t)
			issue, roots := desktopEnrollmentTestCA(t, auth)
			auth.CloudGRPC = "cloud.test:443"
			cfg := &config.Config{Auth: []config.AuthConfig{*auth}}
			if pinned {
				cfg.SetDevicePin("rpi5-bk", 0, auth.CloudGRPC, "", principal)
			}
			setTempConfig(t, cfg)
			setPinCache(t)
			forbidPlaintext(t)
			pair, err := issue(principal)
			if err != nil {
				t.Fatal(err)
			}
			server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{pair}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert})))
			agentpb.RegisterWendyAgentServiceServer(server, &setupIdentityProbe{})
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go server.Serve(listener)
			t.Cleanup(server.Stop)
			dev := models.LANDevice{Hostname: "rpi5-bk.local", IPAddress: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, IsMTLS: true}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			row, err := lanProber(ctx, dev)
			if err != nil {
				t.Fatalf("probe failed: %v", err)
			}
			if !row.IsMTLS || row.PrincipalURI != principal || row.TenantUUID != "2558fd76-afc7-466e-9613-6b715296a526" {
				t.Fatalf("want the verified identity on an mTLS row, got mtls=%v principal=%q tenant=%q", row.IsMTLS, row.PrincipalURI, row.TenantUUID)
			}
		})
	}
}

// The prober reports only an identity TLS proved. A plaintext answer proves
// nothing, so even an advertised hint is not echoed back as if it were proof.
func TestDiscoverProbeReportsOnlyProvenIdentity(t *testing.T) {
	const hint = "spiffe://wendy.sh/tenant/2558fd76-afc7-466e-9613-6b715296a526/device/9bd0b49d-313e-447d-92e0-4089bc297f61"
	for _, advertised := range []string{"", hint} {
		t.Run("advertised="+advertised, func(t *testing.T) {
			signedInConfig(t)
			addr := serveSetupProbe(t, "unprovisioned")
			host, portText, _ := net.SplitHostPort(addr)
			port, _ := net.LookupPort("tcp", portText)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			row, err := lanProber(ctx, models.LANDevice{Hostname: "new-robot.local", IPAddress: host, Port: port, PrincipalURI: advertised})
			if err != nil {
				t.Fatal(err)
			}
			if row.PrincipalURI != "" || row.TenantUUID != "" {
				t.Fatalf("plaintext probe reported identity %q/%q", row.PrincipalURI, row.TenantUUID)
			}
		})
	}
}

// The probe stamps only what TLS proved on a LAN row, and never touches a mesh
// row, whose identity the authenticated router observation owns.
func TestStampProvedIdentity(t *testing.T) {
	const p = "spiffe://wendy.sh/tenant/5c9e14bb-49c0-4178-9cc5-493a151f9885/device/606f284d-a8ea-46ba-9e4e-a6403c839c8b"
	const hint = "spiffe://wendy.sh/tenant/5c9e14bb-49c0-4178-9cc5-493a151f9885/device/9bd0b49d-313e-447d-92e0-4089bc297f61"
	proof := certs.WendyIdentity{Principal: p, TenantUUID: "5c9e14bb-49c0-4178-9cc5-493a151f9885"}
	for _, tc := range []struct {
		name  string
		mesh  bool
		proof certs.WendyIdentity
		want  string
	}{
		{"LAN row takes the proof", false, proof, p},
		{"LAN row without proof reports none", false, certs.WendyIdentity{}, ""},
		{"mesh row keeps its own identity", true, certs.WendyIdentity{}, hint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := stampProvedIdentity(models.LANDevice{Mesh: tc.mesh, PrincipalURI: hint}, tc.proof)
			if got.PrincipalURI != tc.want {
				t.Fatalf("principal = %q, want %q", got.PrincipalURI, tc.want)
			}
		})
	}
}

// Nearby ids key on the identity a board advertises. A proven identity reaching
// them would change a board's id whenever one refresh's probe proves it and the
// next does not, and the app would lose the board it has selected.
func TestDesktopNearbyIDIgnoresProvenIdentity(t *testing.T) {
	const principal = "spiffe://wendy.sh/tenant/5c9e14bb-49c0-4178-9cc5-493a151f9885/device/606f284d-a8ea-46ba-9e4e-a6403c839c8b"
	orig := getAgentVersionAtAddress
	t.Cleanup(func() { getAgentVersionAtAddress = orig })
	getAgentVersionAtAddress = func(context.Context, string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
		return true, &agentpb.GetAgentVersionResponse{Version: "1.2.3"}, certs.WendyIdentity{Principal: principal, TenantUUID: "5c9e14bb-49c0-4178-9cc5-493a151f9885"}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dev := models.LANDevice{Hostname: "rpi5-bk.local", IPAddress: "192.0.2.61", Port: 50052, IsMTLS: true}

	row, err := (nearby.Probes{Agent: lanProber, SimulatorHostname: askVMHostname}).Options(ctx).Prober(ctx, dev)
	if err != nil {
		t.Fatal(err)
	}
	if got := discovery.LANTarget(row).ID; got != "rpi5-bk.local:50052" {
		t.Fatalf("Nearby id = %q, want the stable selector rpi5-bk.local:50052", got)
	}
}
