package meshingress

import (
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func TestDiscoveryPortScopesRevokeTCPAndUDP(t *testing.T) {
	r := NewRegistry()
	const port = 18080
	claim := func(scope appconfig.DiscoveryScope) {
		t.Helper()
		for _, udp := range []bool{false, true} {
			if err := r.SetDiscoveryPort("app-a", "test.a", "10.1.0.2", port, 8080, udp, scope); err != nil {
				t.Fatal(err)
			}
		}
	}
	cloud := r.CloudIngress()
	claim(appconfig.DiscoveryWendyNet | appconfig.DiscoveryCloud)
	cloudToken := cloud.UDPToken(port)
	if cloudToken == 0 || r.UDPToken(port) != cloudToken {
		t.Fatal("expected both transports to admit UDP")
	}
	dial := func(address string) (net.Conn, error) {
		if address != "10.1.0.2:8080" {
			t.Fatalf("incorrect target %s", address)
		}
		a, b := net.Pipe()
		t.Cleanup(func() { _ = b.Close() })
		return a, nil
	}
	conn, err := cloud.DialAuthorized(port, dial)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := r.SetDiscoveryPort("app-b", "test.b", "10.1.0.3", port, 8080, false, appconfig.DiscoveryCloud); err == nil {
		t.Fatal("second app acquired a running app's port")
	}
	claim(appconfig.DiscoveryWendyNet)
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write([]byte("closed")); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("retired cloud connection stayed open: %v", err)
	}
	if _, err := cloud.DialAuthorized(port, dial); !errors.Is(err, ErrPortDenied) {
		t.Fatalf("Cloud scope remained authorized: %v", err)
	}
	if cloud.UDPToken(port) != 0 || r.UDPToken(port) == 0 || r.UDPToken(port) == cloudToken {
		t.Fatal("UDP scope change did not retire the old authorization token")
	}
	claim(0)
	if r.Allowed(port) || r.UDPToken(port) != 0 {
		t.Fatal("withdrawal left an automatic ingress grant")
	}
}

func TestStandingAndLivePortExposureAreIndependent(t *testing.T) {
	for _, udp := range []bool{false, true} {
		for _, standing := range []appconfig.DiscoveryScope{
			appconfig.DiscoveryCloud, appconfig.DiscoveryWendyNet, appconfig.DiscoveryPeers,
		} {
			r := NewRegistry()
			const external, container = 18080, 8080
			const owner, app, ip = "app", "com.example.web", "10.3.0.2"
			if err := r.ClaimPort(owner, app, ip, external, container, udp, standing); err != nil {
				t.Fatal(err)
			}
			target := errors.New("verified endpoint")
			dial := func(address string) (net.Conn, error) {
				if address != "10.3.0.2:8080" {
					t.Fatal(address)
				}
				return nil, target
			}
			check := func(scope appconfig.DiscoveryScope) {
				t.Helper()
				for _, transport := range []appconfig.DiscoveryScope{appconfig.DiscoveryCloud, appconfig.DiscoveryWendyNet} {
					var admitted bool
					if udp {
						admitted = r.udpToken(external, transport) != 0
					} else {
						_, err := r.dialAuthorized(external, transport, dial)
						admitted = errors.Is(err, target)
					}
					if admitted != (scope&transport != 0) {
						t.Fatalf("udp=%v transport=%v scope=%v admitted=%v", udp, transport, scope, admitted)
					}
				}
			}
			check(standing)
			if err := r.SetDiscoveryPort(owner, app, ip, external, container, udp, appconfig.DiscoveryPeers); err != nil {
				t.Fatal(err)
			}
			check(appconfig.DiscoveryPeers)
			if err := r.SetDiscoveryPort(owner, app, ip, external, container, udp, 0); err != nil {
				t.Fatal(err)
			}
			check(standing)
			r.Release(owner)
			check(0)
		}
	}
}
