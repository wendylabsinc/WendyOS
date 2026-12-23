//go:build !linux

package main

import (
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"go.uber.org/zap"
)

type meshSharingManager struct{}

func newMeshSharingManager(_ string, _ *meshCatalogManager, _ *zap.Logger, _ func()) *meshSharingManager {
	return &meshSharingManager{}
}
func (*meshSharingManager) Status() services.LocalMeshRuntimeStatus {
	return services.LocalMeshRuntimeStatus{}
}
func (*meshSharingManager) Deactivate() error { return nil }
