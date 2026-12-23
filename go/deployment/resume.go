package deployment

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// EachDeployment calls fn with appID's deployments in Cloud's order (newest
// first) until fn returns true.
func (op Client) EachDeployment(ctx context.Context, appID string, includeRemoved bool, fn func(*cloudpb.Deployment) bool) error {
	if op.Service == nil || fn == nil {
		return errors.New("missing deployment service or visitor")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for offset := int32(0); ; {
		stream, err := op.Service.ListDeployments(ctx, &cloudpb.ListDeploymentsRequest{OrganizationId: op.OrganizationID, AppId: appID, Offset: offset, IncludeRemoved: includeRemoved})
		if err != nil {
			return fmt.Errorf("reading the deployments of %s: %w", appID, err)
		}
		var seen, total int32
		for {
			page, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return fmt.Errorf("reading the deployments of %s: %w", appID, err)
			}
			total = page.GetTotal()
			for _, d := range page.GetDeployments() {
				seen++
				if d.GetAppId() == appID && (includeRemoved || d.GetRemovedAt() == nil) && fn(d) {
					return nil
				}
			}
		}
		if offset += seen; seen == 0 || offset >= total {
			return nil
		}
	}
}

// DeviceStates lists every report for an app, optionally limited to a deployment.
func (op Client) DeviceStates(ctx context.Context, appID, deploymentID string) ([]*cloudpb.AppDeviceState, error) {
	if op.Service == nil {
		return nil, errors.New("missing deployment service")
	}
	out, err := pages(func(token string) ([]*cloudpb.AppDeviceState, string, error) {
		resp, err := op.Service.ListAppDeviceStates(ctx, &cloudpb.ListAppDeviceStatesRequest{OrganizationId: op.OrganizationID, AppId: appID, DeploymentId: deploymentID, PageToken: token})
		return resp.GetRows(), resp.GetNextPageToken(), err
	})
	if err != nil {
		return nil, fmt.Errorf("reading the devices of %s: %w", appID, err)
	}
	return out, nil
}

// OtherDeployment is the device's row for appID when it holds a deployment
// of it (a directly run app has no deployment).
func OtherDeployment(states []*cloudpb.AppDeviceState, device, appID string) *cloudpb.AssetApp {
	for _, r := range states {
		if r.GetAssetId() == device && r.GetState().GetAppId() == appID && r.GetState().GetDeploymentId() != "" && !r.GetState().GetUnassigned() {
			return r.GetState()
		}
	}
	return nil
}

// pages collects every item of a page-token listing.
func pages[T any](list func(token string) ([]T, string, error)) ([]T, error) {
	var out []T
	seen := map[string]bool{}
	for token := ""; ; {
		if seen[token] {
			return nil, errors.New("repeated page token")
		}
		seen[token] = true
		items, next, err := list(token)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		if token = next; token == "" {
			return out, nil
		}
	}
}

// ErrNotFound means neither an ID nor a name matched the app.
var ErrNotFound = errors.New("no matching deployment")

// ResumeTarget is the deployment resume works on and what it still needs:
// the one whose id is given, else the one named so. When a removed
// deployment and a newer one share the name, the newest with devices still
// to be told is taken, and any other with some is named by its id.
func (op Client) ResumeTarget(ctx context.Context, appID, name string, alsoPending func(id string)) (*cloudpb.Deployment, []*cloudpb.PendingDeviceStatement, error) {
	var named []*cloudpb.Deployment
	var byID *cloudpb.Deployment
	if err := op.EachDeployment(ctx, appID, true, func(d *cloudpb.Deployment) bool {
		if d.GetId() == name {
			byID = d
			return true
		}
		if d.GetName() == name {
			named = append(named, d)
		}
		return false
	}); err != nil {
		return nil, nil, err
	}
	if byID != nil {
		named = []*cloudpb.Deployment{byID}
	}
	if len(named) == 0 {
		return nil, nil, ErrNotFound
	}
	pending := func(d *cloudpb.Deployment) ([]*cloudpb.PendingDeviceStatement, error) {
		rows, err := pages(func(token string) ([]*cloudpb.PendingDeviceStatement, string, error) {
			page, err := op.Service.ListPendingDeviceStatements(ctx, &cloudpb.ListPendingDeviceStatementsRequest{DeploymentId: d.GetId(), PageToken: token})
			return page.GetStatements(), page.GetNextPageToken(), err
		})
		if err != nil {
			return nil, fmt.Errorf("reading what %s still needs: %w", d.GetName(), err)
		}
		return rows, nil
	}
	target, rows := named[0], []*cloudpb.PendingDeviceStatement(nil)
	picked := false
	for _, d := range named {
		r, err := pending(d)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case len(r) == 0:
		case !picked:
			target, rows, picked = d, r, true
		default:
			if alsoPending != nil {
				alsoPending(d.GetId())
			}
		}
	}
	return target, rows, nil
}

// ResumeStep describes one proposed change, before any statement is sent.
type ResumeStep struct {
	DeviceID string
	Remove   bool
	MoveFrom string
}

// ErrMoveSource means Cloud requested a move from a deployment the device
// does not hold. The error identifies the affected device.
type ErrMoveSource struct{ DeviceID string }

func (e *ErrMoveSource) Error() string {
	return fmt.Sprintf("unconfirmed move source for %s", e.DeviceID)
}

// ReviewResume checks move sources before each review callback. It returns
// the pending assignment IDs for key lookup and the bounds on delivery.
// Obtain final consent before adding verified keys and calling Deliver.
func (op Client) ReviewResume(ctx context.Context, d *cloudpb.Deployment, rows []*cloudpb.PendingDeviceStatement, review func(ResumeStep) error) (Approval, []string, error) {
	if review == nil || d == nil {
		return Approval{}, nil, errors.New("missing resume review or deployment")
	}
	states, err := op.DeviceStates(ctx, d.GetAppId(), "")
	if err != nil {
		return Approval{}, nil, err
	}
	c := Approval{Deployment: d, AppID: d.GetAppId(), Revision: d.GetRevision(), Assign: map[string]bool{}, Remove: map[string]bool{}, Moves: map[string]string{}}
	if d.GetRemovedAt() != nil {
		c.Revision = TerminalRevision
	}
	var gets []string
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			return Approval{}, nil, err
		}
		id := strings.TrimPrefix(r.GetDevice(), certs.DeviceSPIFFEURI(op.OrganizationID, ""))
		step := ResumeStep{DeviceID: id}
		switch r.GetKind() {
		case cloudpb.PendingDeviceStatement_KIND_UNASSIGN:
			c.Remove[r.GetDevice()] = true
			step.Remove = true
		case cloudpb.PendingDeviceStatement_KIND_ASSIGN:
			c.Assign[r.GetDevice()] = true
			if from := r.GetReplacesDeploymentId(); from != "" {
				held := OtherDeployment(states, id, d.GetAppId())
				if held == nil || held.GetDeploymentId() != from {
					return Approval{}, nil, &ErrMoveSource{id}
				}
				c.Moves[r.GetDevice()] = from
				step.MoveFrom = from
			}
			gets = append(gets, id)
		default:
			return Approval{}, nil, fmt.Errorf("unsupported pending statement kind %s", r.GetKind())
		}
		if err := review(step); err != nil {
			return Approval{}, nil, err
		}
	}
	return c, gets, nil
}
