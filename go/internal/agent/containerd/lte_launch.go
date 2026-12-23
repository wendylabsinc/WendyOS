package containerd

import (
	"context"
	"fmt"

	containerd "github.com/containerd/containerd/v2/client"

	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// LaunchPID is the init process of the app service's running container: the
// process that owns the app System API session.
func (c *Client) LaunchPID(appID, serviceName string) (int32, error) {
	ctx := c.withNamespace(context.Background())
	ctr, err := c.client.LoadContainer(ctx, ContainerName(appID, serviceName))
	if err != nil {
		return 0, err
	}
	task, err := ctr.Task(ctx, nil)
	if err != nil {
		return 0, err
	}
	st, err := task.Status(ctx)
	if err != nil {
		return 0, err
	}
	if st.Status != containerd.Running {
		return 0, fmt.Errorf("task is %s", st.Status)
	}
	return int32(task.Pid()), nil
}

// lteLaunchRechecker is the socket manager's optional capability to end LTE
// streams whose container is no longer running (see
// services.AppSystemAPISocketManager.RecheckLaunches).
type lteLaunchRechecker interface {
	RecheckLaunches(appID string)
}

// recheckLTELaunchesOf runs after a container's task exits.
func (c *Client) recheckLTELaunchesOf(ctx context.Context, containerID string) {
	if _, ok := c.systemAPISocketProvider.(lteLaunchRechecker); !ok || c.client == nil {
		return
	}
	ctr, err := c.client.LoadContainer(c.withNamespace(ctx), containerID)
	if err != nil {
		return
	}
	labels, err := ctr.Labels(c.withNamespace(ctx))
	if err != nil || !entitlementsContain(parseEntitlementsFromAnnotations(labels), appconfig.EntitlementLTEModem) {
		return
	}
	c.recheckLTELaunches(labels[labelKeyAppID])
}

// recheckLTELaunches runs after containers of the app stop.
func (c *Client) recheckLTELaunches(appID string) {
	if r, ok := c.systemAPISocketProvider.(lteLaunchRechecker); ok {
		r.RecheckLaunches(appID)
	}
}

// LTEAssignment returns the encrypted secret selection attached to this launch.
func (c *Client) LTEAssignment(ctx context.Context, appID, serviceName string) (*cloudpbv2.DeviceAssignment, error) {
	ctx = c.withNamespace(ctx)
	ctr, err := c.client.LoadContainer(ctx, ContainerName(appID, serviceName))
	if err != nil {
		return nil, err
	}
	info, err := ctr.Info(ctx)
	if err != nil {
		return nil, err
	}
	return readAppSecretAssignment(info.Labels, info.Extensions[secretExtension])
}

var _ lteLaunchRechecker = (*services.AppSystemAPISocketManager)(nil)
