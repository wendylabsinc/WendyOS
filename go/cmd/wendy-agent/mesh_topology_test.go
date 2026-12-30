package main

import (
	"crypto/tls"
	"crypto/x509"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

func TestTopologyViewerWithoutManifest(t *testing.T) {
	tenant, err := meshid.ParseTenant(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	self := meshid.NewDevice(tenant, uuid.New())
	s := &topologyRPC{roleService: &roleService{}}
	r := &roleRuntime{ctx: t.Context(), node: &localmesh.Node{Credentials: &localmesh.Credentials{Device: self}}}
	s.current.Store(r)
	if _, err := s.viewer(t.Context()); err == nil {
		t.Fatal("anonymous read")
	}
	for _, tc := range []struct {
		principal string
		allow     bool
	}{
		{certs.UserSPIFFEURI(tenant.String(), "reader"), true},
		{certs.DeviceSPIFFEURI(tenant.String(), uuid.NewString()), true},
		{certs.UserSPIFFEURI(uuid.NewString(), "reader"), false},
		{certs.DeviceSPIFFEURI(uuid.NewString(), uuid.NewString()), false},
	} {
		uri, err := url.Parse(tc.principal)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{URIs: []*url.URL{uri}, NotAfter: time.Now().Add(time.Minute)}
		ctx := peer.NewContext(t.Context(), &peer.Peer{AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf}}}})
		if _, err := s.viewer(ctx); (err == nil) != tc.allow {
			t.Errorf("%s: %v", tc.principal, err)
		}
		watch, cancel := r.watchLifetime(ctx)
		deadline, ok := watch.Deadline()
		cancel()
		if !ok || !deadline.Equal(leaf.NotAfter) {
			t.Fatal("watch outlives credential")
		}
		leaf.NotAfter = time.Now().Add(-time.Second)
		if _, err := s.viewer(ctx); err == nil {
			t.Fatal("expired credential on reused session")
		}
	}
}
