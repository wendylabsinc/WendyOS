//go:build !linux

package main

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/mesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshcatalog"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshingress"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"go.uber.org/zap"
)

type meshCatalogManager struct{}

func newMeshCatalogManager(string, *meshingress.Registry, *zap.Logger) *meshCatalogManager {
	return &meshCatalogManager{}
}
func (*meshCatalogManager) Activate(context.Context, *localmesh.Credentials, func() localmesh.NodeSnapshot, *mesh.VIPTable, bool, bool, *localmesh.ControlHub) error {
	return nil
}
func (*meshCatalogManager) CloudCatalogue() *meshcatalog.CloudCatalogue                    { return nil }
func (*meshCatalogManager) Enroll(context.Context, *localmesh.Credentials, *mesh.VIPTable) {}
func (*meshCatalogManager) Unenroll(context.Context)                                       {}
func (*meshCatalogManager) Deactivate()                                                    {}
func (*meshCatalogManager) DisablePhysicalLANProjection()                                  {}
func (*meshCatalogManager) SetLocalOnly()                                                  {}
func (*meshCatalogManager) StartMeshApp(string, string, string, string, string, string, []appconfig.PortMapping, appconfig.ServiceDiscoveryPolicy) error {
	return nil
}
func (*meshCatalogManager) StopMeshApp(string) {}
func (*meshCatalogManager) CheckHostPorts(string, []appconfig.PortMapping) error {
	return nil
}
func (*meshCatalogManager) SetGatewayOffer(enabled bool) error {
	if enabled {
		return errors.New("net catalog is unavailable on this platform")
	}
	return nil
}
func (*meshCatalogManager) GatewayOffers() []meshcatalog.Record { return nil }

func (*meshCatalogManager) SensorSources() []models.LANDevice { return nil }

func (*meshCatalogManager) RunHostDiscovery(context.Context) {}
