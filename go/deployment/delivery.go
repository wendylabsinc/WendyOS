// Package deployment coordinates cloud app deployments. Callers own
// authentication, key custody, operator consent and presentation.
package deployment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Client reads deployment state via Service. Invoke signs and submits each
// mutation using the caller's credentials. Sent observes accepted statements.
type Client struct {
	OrganizationID string
	Service        cloudpb.DeploymentServiceClient
	Invoke         func(context.Context, string, proto.Message, proto.Message) error
	Sent           func(device string, d *cloudpb.Deployment, removal bool, entry int64)
}

// Grant wraps the deployment key for a verified device without exposing the
// private key to this package. Validity is the reviewed offline retry period.
type Grant struct {
	ManifestDigest, KeyID string
	Validity              time.Duration
	Wrap                  func(device string, public []byte) (*cloudpb.KeyWrap, error)
}

// Approval limits what Cloud can request. All device maps are keyed by
// device URI. Blocked failures are already attributed by the caller.
// Required detects omissions across all pages, even after partial delivery.
type Approval struct {
	Deployment       *cloudpb.Deployment
	AppID            string
	Revision         int32
	Grant            *Grant
	Verified         map[string][]byte
	Blocked          map[string]error
	Remove, Required map[string]bool
	Moves            map[string]string
}

// Plan combines the selection sent to Cloud with the reviewed device IDs.
// Moves uses those same IDs, while Verified and Blocked use device URIs.
type Plan struct {
	AppID    string
	Request  *cloudpb.CreateDeploymentRequest
	Devices  []string
	Moves    map[string]string
	Verified map[string][]byte
	Blocked  map[string]error
}

// Create verifies the revision returned by Cloud before granting any access.
// A non-nil deployment with an error means creation succeeded but key storage
// or delivery needs resuming. Devices and moves use the reviewed device IDs.
func (op Client) Create(ctx context.Context, p Plan, store func(context.Context, *cloudpb.Deployment) (*Grant, error)) (*cloudpb.Deployment, error) {
	req := p.Request
	if req == nil || op.OrganizationID == "" || req.GetOrganizationId() != op.OrganizationID || op.Service == nil || op.Invoke == nil || store == nil {
		return nil, errors.New("missing deployment request, organization, service or signing policy")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resp := new(cloudpb.DeploymentChangeResponse)
	if err := op.Invoke(ctx, cloudpb.DeploymentService_CreateDeploymentV2_FullMethodName, req, resp); err != nil {
		return nil, fmt.Errorf("creating the deployment: %w", err)
	}
	d := resp.GetDeployment()
	id, err := uuid.Parse(d.GetId())
	if err != nil || id.String() != d.GetId() || d.GetAppReleaseId() != req.GetAppReleaseId() || d.GetAppId() != p.AppID || d.GetName() != req.GetName() || d.GetRevision() != 1 || d.GetConfigJson() != req.GetConfigJson() || d.GetDesiredState() != req.GetRunning() {
		return nil, fmt.Errorf("Cloud created a deployment that differs from the one asked for (%s, revision %d); nothing was sent to devices", d.GetId(), d.GetRevision())
	}
	grant, err := store(ctx, d)
	if err != nil {
		return d, fmt.Errorf("deployment %s: %w", d.GetId(), err)
	}
	c := Approval{Deployment: d, AppID: p.AppID, Revision: 1, Grant: grant, Verified: map[string][]byte{}, Blocked: p.Blocked, Moves: map[string]string{}, Required: map[string]bool{}}
	for _, device := range p.Devices {
		uri := certs.DeviceSPIFFEURI(op.OrganizationID, device)
		c.Required[uri] = true
		if key, ok := p.Verified[uri]; ok {
			c.Verified[uri] = key
		}
		c.Moves[uri] = p.Moves[device]
	}
	return d, op.Deliver(ctx, c, resp.GetToSign(), resp.GetNextPageToken())
}

// Deliver signs every statement cloud lists (rows, then the pending
// list from next), refusing any the operator did not confirm. Every device
// is tried.
func (op Client) Deliver(ctx context.Context, c Approval, rows []*cloudpb.PendingDeviceStatement, next string) error {
	if op.Invoke == nil || op.Service == nil || c.Deployment == nil || op.OrganizationID == "" {
		return errors.New("missing deployment, organization, service or signing policy")
	}
	if c.Revision != TerminalRevision && c.Revision != c.Deployment.GetRevision() {
		return errors.New("approval does not match deployment revision")
	}
	seen := map[string]bool{}
	asked := map[string]bool{}
	var errs []error
	for {
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return errors.Join(append(errs, err)...)
			}
			asked[row.GetDevice()] = true
			if err := op.signRow(ctx, c, row); err != nil {
				if !errors.Is(err, c.Blocked[row.GetDevice()]) {
					err = fmt.Errorf("%s: %w", row.GetDevice(), err)
				}
				errs = append(errs, err)
			}
		}
		if next == "" {
			break
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if seen[next] {
			errs = append(errs, errors.New("reading the rest of the devices: repeated page token"))
			break
		}
		seen[next] = true
		page, err := op.Service.ListPendingDeviceStatements(ctx, &cloudpb.ListPendingDeviceStatementsRequest{DeploymentId: c.Deployment.GetId(), PageToken: next})
		if err != nil {
			errs = append(errs, fmt.Errorf("reading the rest of the devices: %w", err))
			break
		}
		rows, next = page.GetStatements(), page.GetNextPageToken()
	}
	for _, dev := range slices.Sorted(maps.Keys(c.Required)) {
		if !asked[dev] {
			errs = append(errs, fmt.Errorf("%s: Cloud did not ask for its instruction", dev))
		}
	}
	return errors.Join(errs...)
}

// signRow signs one listed statement if it is one the operator confirmed.
func (op Client) signRow(ctx context.Context, c Approval, row *cloudpb.PendingDeviceStatement) error {
	if row.GetDeploymentId() != c.Deployment.GetId() || row.GetRevision() != c.Revision {
		return fmt.Errorf("Cloud asked for deployment %s revision %d, not %s revision %d", row.GetDeploymentId(), row.GetRevision(), c.Deployment.GetId(), c.Revision)
	}
	switch row.GetKind() {
	case cloudpb.PendingDeviceStatement_KIND_ASSIGN:
		if err := c.Blocked[row.GetDevice()]; err != nil {
			return err
		}
		key, ok := c.Verified[row.GetDevice()]
		if !ok || c.Grant == nil || c.Revision == TerminalRevision {
			return errors.New("Cloud asked to give it the deployment, which was not asked for")
		}
		move := row.GetReplacesDeploymentId() != "" || row.GetReplacesRevision() != 0
		if move && (c.Moves[row.GetDevice()] == "" || c.Moves[row.GetDevice()] != row.GetReplacesDeploymentId() || row.GetReplacesRevision() < 1 || row.GetReplacesRevision() == TerminalRevision) {
			return fmt.Errorf("Cloud asked to move it from deployment %s, which was not asked for", row.GetReplacesDeploymentId())
		}
		return op.Assign(ctx, c.Deployment, c.Grant, c.AppID, row.GetDevice(), key, row.GetReplacesDeploymentId(), row.GetReplacesRevision())
	case cloudpb.PendingDeviceStatement_KIND_UNASSIGN:
		if !c.Remove[row.GetDevice()] {
			return errors.New("Cloud asked to remove it, which was not asked for")
		}
		valid, _ := cloudrequest.ValidUntil(time.Now(), cloudrequest.MaxValidity) // removals: the platform cap, not the tenant's
		var resp cloudpb.DeviceStatementResponse
		if err := op.Invoke(ctx, cloudpb.DeploymentService_UnassignDevice_FullMethodName, &cloudpb.UnassignDeviceRequest{
			OrganizationId: op.OrganizationID, DeploymentId: c.Deployment.GetId(), Device: row.GetDevice(), Revision: c.Revision, ValidUntil: timestamppb.New(valid),
		}, &resp); err != nil {
			return err
		}
		if op.Sent != nil {
			op.Sent(row.GetDevice(), c.Deployment, true, resp.GetPostboxEntryId())
		}
		return nil
	}
	return fmt.Errorf("Cloud asked for a statement of kind %s, which was not asked for", row.GetKind())
}

// TerminalRevision is the revision of a terminal removal (UnassignDeviceRequest).
const TerminalRevision = 2147483647

// Assign signs device's statement for revision d at kd's key, carrying
// the device's own wrap of that key.
func (op Client) Assign(ctx context.Context, d *cloudpb.Deployment, kd *Grant, appID, device string, pub []byte, replaces string, replacesRevision int32) error {
	if op.Invoke == nil || kd == nil || kd.Wrap == nil || d == nil || op.OrganizationID == "" {
		return errors.New("missing deployment, organization, grant or signing policy")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	keyID := kd.KeyID
	w, err := kd.Wrap(device, pub)
	if err != nil {
		return err
	}
	expires, err := cloudrequest.ValidUntil(time.Now(), kd.Validity) // capped at MaxSigned
	if err != nil {
		return err
	}
	var resp cloudpb.DeviceStatementResponse
	if err := op.Invoke(ctx, cloudpb.DeploymentService_AssignDevice_FullMethodName, &cloudpb.DeviceAssignment{
		OrganizationId: op.OrganizationID, DeploymentId: d.GetId(), Device: device, AppId: appID, AppReleaseId: d.GetAppReleaseId(),
		ManifestDigest: kd.ManifestDigest, DeploymentKeyId: keyID, DesiredState: d.GetDesiredState(), DeviceWrap: w,
		ExpiresAt: timestamppb.New(expires), ConfigJson: d.GetConfigJson(), Revision: d.GetRevision(),
		ReplacesDeploymentId: replaces, ReplacesRevision: replacesRevision,
	}, &resp); err != nil {
		return err
	}
	if op.Sent != nil {
		op.Sent(device, d, false, resp.GetPostboxEntryId())
	}
	return nil
}
