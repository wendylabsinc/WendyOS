//go:build js && wasm

package main

import (
	"crypto/x509"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/browserauth"
)

func TestRegistryEndpoints(t *testing.T) {
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil || roots.Equal(x509.NewCertPool()) {
		t.Fatalf("the registry's inner TLS has no trust roots: %v", err)
	}
	for _, tc := range []struct{ api, host string }{
		{"api.dev.wendy.sh:443", "registry.dev.wendy.sh"},
		{"api.dev.wendy.dev:443", "registry.dev.wendy.sh"},
		{"api.wendy.dev:443", "registry.wendy.dev"},
		{"api.example:443", ""},
		{"api.wendy.dev:8445", ""},
		{"api.dev.wendy.sh.evil.example:443", ""},
	} {
		t.Run(tc.api, func(t *testing.T) {
			b := &bridge{auth: &browserauth.Session{Settings: &browserauth.Settings{CloudGRPC: tc.api}}}
			supported, err := b.handle(request{Method: "registry-deployment-supported"})
			if err != nil || supported != (tc.host != "") {
				t.Fatalf("capability: %v %v", supported, err)
			}
			grpc, ws, err := registryEndpoints(tc.api)
			if tc.host == "" {
				if err == nil || grpc != "" || ws != "" {
					t.Fatal("selected a registry without an environment pin")
				}
			} else if err != nil || grpc != tc.host+":443" || ws != "wss://"+tc.host+":8445/" {
				t.Fatalf("registry endpoints %q, %q: %v", grpc, ws, err)
			}
		})
	}
}

func TestDeploymentHandleIsSingleUse(t *testing.T) {
	d := &browserDeployment{handle: "prepared", timer: time.NewTimer(time.Minute)}
	b := &bridge{deployment: d}
	b.discardDeployment("previous")
	if got := b.takeDeployment("prepared"); got != d {
		t.Fatal("an earlier request cleared a different preparation")
	}
	if b.takeDeployment("prepared") != nil {
		t.Fatal("a second recipient request reused the same release key")
	}
}
