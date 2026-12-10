//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/mesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshcatalog"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshingress"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"go.uber.org/zap"
)

func TestCatalogReplaysLiveServiceWhenMeshAttaches(t *testing.T) {
	ctx := context.Background()
	device, err := meshid.DeviceFromPrincipal("spiffe://wendy.sh/tenant/40970000-0000-4000-8000-000000000001/device/40970000-0000-4000-8000-000000000011")
	if err != nil {
		t.Fatal(err)
	}
	cred := &localmesh.Credentials{Device: device}
	vips, err := mesh.OpenVIPTable(t.TempDir() + "/vips.json")
	if err != nil {
		t.Fatal(err)
	}
	ingress := meshingress.NewRegistry()
	manager := newMeshCatalogManager(t.TempDir(), ingress, zap.NewNop())
	manager.Enroll(ctx, cred, vips)
	defer manager.Unenroll(ctx)
	p := catalogAppPublications{
		manager: manager, enrollment: manager.enrollment, claims: make(map[publicationKey]catalogPortClaim),
		app: catalogApp{name: "app", appID: "app", ip: "10.0.0.2",
			discovery: appconfig.ServiceDiscoveryPolicy{Publish: []appconfig.PublishRule{{Service: "_http._tcp"}}}},
	}
	const port = 18080
	spec := meshcatalog.PublishSpec{AppID: "app", ServiceID: "service", Type: "_http._tcp", Instance: "service", HostPort: port, Lease: time.Minute}
	now := time.Now()
	if _, err := p.publish(spec, port, now); err != nil {
		t.Fatal(err)
	}
	check := func(meshAllowed bool) {
		t.Helper()
		target := errors.New("target selected")
		dial := func(string) (net.Conn, error) { return nil, target }
		if _, err := ingress.CloudIngress().DialAuthorized(port, dial); !errors.Is(err, target) {
			t.Fatalf("Cloud grant changed: %v", err)
		}
		want := meshingress.ErrPortDenied
		if meshAllowed {
			want = target
		}
		if _, err := ingress.DialAuthorized(port, dial); !errors.Is(err, want) {
			t.Fatalf("mesh grant = %v, want %v", err, want)
		}
	}
	check(false)
	for range 2 {
		var manifest []localmesh.ManifestService
		if err := manager.attachMesh(ctx, cred, func() localmesh.NodeSnapshot { return localmesh.NodeSnapshot{} }, false, false,
			func(services []localmesh.ManifestService) error { manifest = services; return nil }); err != nil {
			t.Fatal(err)
		}
		p.refresh(spec, now)
		if len(manifest) != 1 || manifest[0].Port != port {
			t.Fatalf("mesh did not receive current service: %+v", manifest)
		}
		check(true)
		manager.Deactivate()
		p.refresh(spec, now)
		check(false)
	}
	p.close()
	if ingress.Allowed(port) {
		t.Fatal("stopped bridge left its port open")
	}
}

func TestGeneratedPublicationsRespectTargetsAndWithdraw(t *testing.T) {
	ctx := context.Background()
	device, err := meshid.DeviceFromPrincipal("spiffe://wendy.sh/tenant/40970000-0000-4000-8000-000000000001/device/40970000-0000-4000-8000-000000000011")
	if err != nil {
		t.Fatal(err)
	}
	creds := &localmesh.Credentials{Device: device}
	vips, err := mesh.OpenVIPTable(t.TempDir() + "/vips.json")
	if err != nil {
		t.Fatal(err)
	}
	ingress := meshingress.NewRegistry()
	manager := newMeshCatalogManager(t.TempDir(), ingress, zap.NewNop())
	manager.Enroll(ctx, creds, vips)
	defer manager.Unenroll(ctx)
	var manifest []localmesh.ManifestService
	if err := manager.attachMesh(ctx, creds, func() localmesh.NodeSnapshot { return localmesh.NodeSnapshot{} }, false, false,
		func(s []localmesh.ManifestService) error { manifest = s; return nil }); err != nil {
		t.Fatal(err)
	}
	hostPort := reserveHostPort(t, "tcp")
	rules := []appconfig.PublishRule{
		{Service: "_http._tcp", ContainerPort: 8080, ExternalPort: hostPort, Expose: []string{"host"}, BindAddress: "127.0.0.1", GenerateService: true},
		{Service: "_http._tcp", ContainerPort: 8080, ExternalPort: 39080, Expose: []string{"cloud"}, GenerateService: true},
		{Service: "_http._tcp", ContainerPort: 8080, ExternalPort: 39081, Expose: []string{"wendy-net"}}, // Needs a native announcement.
		{Service: "_echo._udp", ContainerPort: 8081, ExternalPort: 39082, Expose: []string{"wendy-net"}, GenerateService: true},
		{Service: "_echo._udp", ContainerPort: 8081, ExternalPort: 39083, Expose: []string{"cloud"}, GenerateService: true},
	}
	p := catalogAppPublications{manager: manager, enrollment: manager.enrollment, claims: make(map[publicationKey]catalogPortClaim),
		app: catalogApp{name: "app", appID: "com.example.app", ip: "10.0.0.2", hostPorts: &hostPorts{},
			discovery: appconfig.ServiceDiscoveryPolicy{Publish: rules}}}
	defer p.close()
	refresh := p.generatedRefresh()
	refresh(time.Now())
	refresh(time.Now().Add(time.Second))
	if len(manifest) != 1 || manifest[0].Port != 39082 || manifest[0].Type != "_echo._udp" {
		t.Fatalf("generated Wendy Net manifest = %+v", manifest)
	}
	if len(p.claims) != 4 || !ingress.AllowedUDPApp(p.app.appID, 39082) || ingress.Allowed(39081) ||
		ingress.CloudIngress().UDPToken(39083) == 0 || ingress.CloudIngress().UDPToken(39082) != 0 {
		t.Fatalf("generated record crossed a scope or leaked on refresh: %+v", p.claims)
	}
	target := errors.New("selected backend")
	selectBackend := func(string) (net.Conn, error) { return nil, target }
	if _, err := ingress.CloudIngress().DialAuthorized(39080, selectBackend); !errors.Is(err, target) {
		t.Fatal(err)
	}
	if conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", fmt.Sprint(hostPort)), time.Second); err != nil {
		t.Fatal(err)
	} else {
		_ = conn.Close()
	}
	p.close()
	if len(manifest) != 0 || ingress.AllowedUDPApp(p.app.appID, 39082) || ingress.CloudIngress().UDPToken(39083) != 0 {
		t.Fatal("app stop left a generated record or UDP grant")
	}
	if _, err := ingress.CloudIngress().DialAuthorized(39080, selectBackend); !errors.Is(err, meshingress.ErrPortDenied) {
		t.Fatal(err)
	}
	if conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", fmt.Sprint(hostPort)), time.Second); err == nil {
		_ = conn.Close()
		t.Fatal("app stop left the host listener active")
	}
}
