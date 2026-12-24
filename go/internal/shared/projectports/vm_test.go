package projectports

import (
	"reflect"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func TestVMAppPortsIncludesEveryHTTPAndReadinessPort(t *testing.T) {
	cfg := &appconfig.AppConfig{Entitlements: []appconfig.Entitlement{{Type: "http", Port: 8080}, {Type: "http", Port: 9000}}, Readiness: &appconfig.ReadinessConfig{TCPSocket: &appconfig.TCPSocketProbe{Port: 8081}}}
	if got := vmAppPorts(nil, cfg, cfg); !reflect.DeepEqual(got, []int{8080, 8081, 9000}) {
		t.Fatal(got)
	}
}

func TestVMAppPortsIncludesPublishedNetworkPortsWithoutReadiness(t *testing.T) {
	web := &appconfig.AppConfig{Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementNetwork,
		Ports: []appconfig.PortMapping{{Host: 18082, Container: 80}, {Host: 18443, Container: 443}}}}}
	other := &appconfig.AppConfig{Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementNetwork,
		Ports: []appconfig.PortMapping{{Host: 18083, Container: 80}, {Host: 18082, Container: 80}}}}}
	if got := vmAppPorts(web, nil, other); !reflect.DeepEqual(got, []int{18082, 18083, 18443}) {
		t.Fatalf("published ports = %v", got)
	}
}
