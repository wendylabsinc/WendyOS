package containerd

import (
	"context"
	"fmt"
	"slices"

	containerd "github.com/containerd/containerd/v2/client"

	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

var _ services.StrandedNamespaceDetector = (*Client)(nil)

// namespaceMember is a running service that joined its app's shared virtual network.
type namespaceMember struct {
	name   string
	pid    uint32
	labels map[string]string
}

// StrandedNamespaceMembers lists the running services that joined their app's
// shared virtual network and are now outside the namespace of the app's
// running owner. Replacing or restarting only the owner gives it a new
// namespace and leaves the others in the old one, which has no interface.
func (c *Client) StrandedNamespaceMembers(ctx context.Context) ([]string, error) {
	ctx = c.withNamespace(ctx)
	ctrs, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q==%q", labelSharedVirtualNetwork, "true"))
	if err != nil {
		return nil, err
	}
	groups := make(map[string][]namespaceMember)
	for _, ctr := range ctrs {
		labels, err := ctr.Labels(ctx)
		if err != nil || labels[labelSharedVirtualNetwork] != "true" || appconfig.ValidateAppID(labels[labelKeyAppID]) != nil {
			continue
		}
		task, err := ctr.Task(ctx, nil)
		if err != nil {
			continue
		}
		if status, err := task.Status(ctx); err != nil || status.Status != containerd.Running {
			continue
		}
		appID := labels[labelKeyAppID]
		groups[appID] = append(groups[appID], namespaceMember{name: ctr.ID(), pid: task.Pid(), labels: labels})
	}
	var stranded []string
	for appID, members := range groups {
		owner, ownerPID, err := c.sharedPrimary(ctx, appID, "")
		if err != nil || owner == nil {
			// Without one running owner there is nothing to join. Starting
			// the owner or restarting the group settles that.
			continue
		}
		ownerLabels, err := owner.Labels(ctx)
		if err != nil {
			continue
		}
		stranded = append(stranded, strandedMembers(ownerPID, ownerLabels, members, sameNetworkNamespace)...)
	}
	slices.Sort(stranded)
	return stranded, nil
}

// strandedMembers returns the members known to be outside the owner's network
// namespace that a restart would bring into it. A task that exited during the
// check is not known either way, and a member with another network policy
// than the owner's is refused at start, so a restart would only stop it.
func strandedMembers(ownerPID uint32, ownerLabels map[string]string, members []namespaceMember, sameNamespace func(a, b uint32) (same, known bool)) []string {
	owner := parseEntitlementsFromAnnotations(ownerLabels)
	var stranded []string
	for _, member := range members {
		if !appconfig.CompatibleVirtualNetworks(owner, parseEntitlementsFromAnnotations(member.labels)) {
			continue
		}
		if same, known := sameNamespace(ownerPID, member.pid); known && !same {
			stranded = append(stranded, member.name)
		}
	}
	return stranded
}
