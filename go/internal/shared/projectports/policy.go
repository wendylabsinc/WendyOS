// Package projectports prepares robot application manifests and application
// network access before deployment, without any terminal or browser behavior.
package projectports

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// Policy configures deployment checks. Its zero value uses the local VM
// registry and the selected device's authenticated connection. The optional
// callbacks let a host supply its VM registry, probes and advisory UI.
type Policy struct {
	Store      func() (*vm.Store, error)
	VMStatuses func() ([]vm.Status, error)
	Forward    func(context.Context, string, []int) error
	Listens    func(context.Context, *grpcclient.AgentConnection, string, int) bool
	Holders    func(context.Context, *grpcclient.AgentConnection, string, int) []string
	Answers    func(context.Context, *grpcclient.AgentConnection, *appconfig.AppConfig, int) (answers, checked bool)
	// Notice reports a possible conflict when the device network cannot be checked.
	Notice func(holder string, port int)
}

func (p Policy) store() (*vm.Store, error) {
	if p.Store != nil {
		return p.Store()
	}
	return vm.NewStore()
}
