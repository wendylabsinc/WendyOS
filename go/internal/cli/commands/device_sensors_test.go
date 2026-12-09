package commands

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

type emptySensorPairingService struct {
	agentpbv2.UnimplementedWendySensorPairingServiceServer
}

func (emptySensorPairingService) DiscoverSensorSources(context.Context, *agentpbv2.DiscoverSensorSourcesRequest) (*agentpbv2.DiscoverSensorSourcesResponse, error) {
	return &agentpbv2.DiscoverSensorSourcesResponse{}, nil
}

func TestDeviceSensorsListEmptyOutputsJSONArray(t *testing.T) {
	startUDSAgentWithOS(t, "linux", func(s *grpc.Server) {
		agentpbv2.RegisterWendySensorPairingServiceServer(s, emptySensorPairingService{})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	root := newDeviceSensorsCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetContext(ctx)
	root.SetArgs([]string{"list"})
	if err := root.Execute(); err != nil {
		t.Fatalf("device sensors list: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != "[]" {
		t.Fatalf("output = %q, want \"[]\"", got)
	}
}

func TestSelectSensorPrincipalRefusesAmbiguousOrUnenrolledSources(t *testing.T) {
	const tenant = "5c9e14bb-49c0-4178-9cc5-493a151f9885"
	principal := certs.DeviceSPIFFEURI(tenant, "08c747f1-1993-45aa-8f7d-886fdf0fb73e")
	source := models.DiscoveredDevice{TenantUUID: tenant, PrincipalURI: principal, IsMTLS: true, Sensorlink: true, WendyLite: true}
	// Use the shared principal parser rather than assume an accepted URI scheme.
	if sensorSourcePrincipal(source) == "" {
		t.Fatal("invalid principal fixture")
	}
	if _, err := selectSensorPrincipal([]models.DiscoveredDevice{source}, principal); err != nil {
		t.Fatal(err)
	}
	if _, err := selectSensorPrincipal([]models.DiscoveredDevice{source, source}, principal); err == nil {
		t.Fatal("accepted ambiguous source")
	}
	source.IsMTLS = false
	if _, err := selectSensorPrincipal([]models.DiscoveredDevice{source}, principal); err == nil {
		t.Fatal("accepted unauthenticated source")
	}
	if _, err := selectSensorPrincipal(nil, ""); err == nil {
		t.Fatal("accepted empty principal")
	}
}
