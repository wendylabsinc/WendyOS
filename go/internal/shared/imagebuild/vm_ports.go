package imagebuild

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
)

func (builderHost *Builder) UserVMForConnection(conn *grpcclient.AgentConnection) (string, error) {
	return managedvm.MatchingVM(conn, builderHost.Dial.VMStatuses)
}
