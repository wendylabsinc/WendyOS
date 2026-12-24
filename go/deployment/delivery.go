// Package deployment coordinates cloud app deployments. Callers own
// authentication, key custody, operator consent and presentation.
package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Client reads deployment state via Service. Invoke signs and submits each
// mutation using the caller's credentials. Sent observes accepted statements.
type Client struct {
	// WrapSecrets supplies the reviewed values sealed to each verified device.
	// Leave nil to reject deployments with secrets before making changes.
	WrapSecrets    func(device string, public []byte) ([]*cloudpb.DeviceSecret, error)
	OrganizationID string
	Service        cloudpb.DeploymentServiceClient
	Invoke         func(context.Context, string, proto.Message, proto.Message) error
	Sent           func(device string, d *cloudpb.Deployment, removal bool, statement Statement)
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
// Assign bounds assignment consent independently of the verified key directory.
// Required detects omissions across all pages, even after partial delivery.
type Approval struct {
	Deployment               *cloudpb.Deployment
	AppID                    string
	Revision                 int32
	Grant                    *Grant
	Verified                 map[string][]byte
	Blocked                  map[string]error
	Assign, Remove, Required map[string]bool
	Moves                    map[string]string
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

var errSecrets = errors.New("deployment secrets require per-device material for each reviewed reference")

func effectiveValidity(v *durationpb.Duration) (time.Duration, error) {
	if v == nil {
		return cloudrequest.DefaultValidity, nil
	}
	if err := v.CheckValid(); err != nil {
		return 0, err
	}
	d := v.AsDuration()
	if d <= 0 || d > cloudrequest.MaxValidity {
		return 0, fmt.Errorf("invalid deployment validity %s", d)
	}
	return d, nil
}

// Create verifies the revision returned by Cloud before granting any access.
// Supply the reviewed configuration object explicitly, resolving release defaults first.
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
	if len(req.GetSecrets()) != 0 && op.WrapSecrets == nil {
		return nil, errSecrets
	}
	config := req.GetConfigJson()
	if len(config) > 64<<10 || !utf8.ValidString(config) || !strings.HasPrefix(strings.TrimSpace(config), "{") || !json.Valid([]byte(config)) {
		return nil, errors.New("deployment requires an explicit reviewed JSON object of at most 64 KiB")
	}
	validity, err := effectiveValidity(req.GetValidity())
	if err != nil {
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
	if !sameSecrets(d.GetSecrets(), req.GetSecrets()) {
		return d, errors.New("Cloud recorded different deployment secrets")
	}
	actual, err := effectiveValidity(d.GetValidity())
	if err != nil || actual != validity {
		return d, fmt.Errorf("Cloud recorded deployment %s with a different or invalid validity; nothing was sent to devices", d.GetId())
	}
	grant, err := store(ctx, d)
	if err == nil {
		grant, err = validatedGrant(grant, validity)
	}
	if err != nil {
		return d, fmt.Errorf("deployment %s: %w", d.GetId(), err)
	}
	c := Approval{Deployment: d, AppID: p.AppID, Revision: 1, Grant: grant, Verified: p.Verified, Blocked: p.Blocked, Moves: map[string]string{}, Assign: op.uris(p.Devices)}
	c.Required = c.Assign
	for _, device := range p.Devices {
		uri := certs.DeviceSPIFFEURI(op.OrganizationID, device)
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
	var holds map[string]bool
	for _, dev := range slices.Sorted(maps.Keys(c.Required)) {
		if !asked[dev] && !c.Remove[dev] && c.Revision > 1 && holds == nil {
			var err error
			holds, err = op.holding(ctx, c)
			if err != nil {
				errs = append(errs, err)
				holds = map[string]bool{}
			}
		}
		if !asked[dev] && !holds[dev] {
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
		if !c.Assign[row.GetDevice()] || !ok || c.Grant == nil || c.Revision == TerminalRevision {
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
			op.Sent(row.GetDevice(), c.Deployment, true, Statement{Entry: resp.GetPostboxEntryId()})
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
	var secrets []*cloudpb.DeviceSecret
	if op.WrapSecrets != nil {
		var err error
		secrets, err = op.WrapSecrets(device, pub)
		if err != nil {
			return err
		}
	}
	refs := make([]*cloudpb.SecretRef, 0, len(secrets))
	for _, secret := range secrets {
		v := secret.GetValue()
		if v.GetAppId() != appID || secret.GetDeviceWrap().GetRecipient() != device {
			return errSecrets
		}
		refs = append(refs, &cloudpb.SecretRef{Name: v.GetName(), Version: v.GetVersion()})
	}
	if !sameSecrets(d.GetSecrets(), refs) {
		return errSecrets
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
	correlationID, err := cloudrequest.CorrelationID(ctx)
	if err != nil {
		return err
	}
	ctx = metadata.AppendToOutgoingContext(ctx, "x-correlation-id", correlationID)
	var resp cloudpb.DeviceStatementResponse
	if err := op.Invoke(ctx, cloudpb.DeploymentService_AssignDevice_FullMethodName, &cloudpb.DeviceAssignment{
		OrganizationId: op.OrganizationID, DeploymentId: d.GetId(), Device: device, AppId: appID, AppReleaseId: d.GetAppReleaseId(),
		ManifestDigest: kd.ManifestDigest, DeploymentKeyId: keyID, DesiredState: d.GetDesiredState(), DeviceWrap: w,
		ExpiresAt: timestamppb.New(expires), ConfigJson: d.GetConfigJson(), Revision: d.GetRevision(),
		ReplacesDeploymentId: replaces, ReplacesRevision: replacesRevision, Secrets: secrets,
	}, &resp); err != nil {
		return err
	}
	if op.Sent != nil {
		op.Sent(device, d, false, Statement{Entry: resp.GetPostboxEntryId(), CorrelationID: correlationID})
	}
	return nil
}

// holding is the devices that already have c's content from an earlier
// revision, so Cloud rightly asks for no statement: one that missed the
// revision a rollback undoes. Cloud must say it owes the device nothing, and
// the history must show an earlier revision with the same content that
// reached for the device. A removal is never excused.
func (op Client) holding(ctx context.Context, c Approval) (map[string]bool, error) {
	rows, err := op.DeviceStates(ctx, c.AppID, c.Deployment.GetId())
	if err != nil {
		return nil, err
	}
	current := map[string]bool{}
	for _, r := range rows {
		uri, s := certs.DeviceSPIFFEURI(op.OrganizationID, r.GetAssetId()), r.GetState()
		current[uri] = !c.Remove[uri] && !s.GetStatementPending() && !s.GetUnassigned() && s.GetDeploymentId() == c.Deployment.GetId() &&
			s.GetAppReleaseId() == c.Deployment.GetAppReleaseId() && s.GetDesiredState() == c.Deployment.GetDesiredState()
	}
	if len(current) == 0 {
		return map[string]bool{}, nil
	}
	history, err := pages(func(token string) ([]*cloudpb.DeploymentRevision, string, error) {
		page, err := op.Service.ListDeploymentRevisions(ctx, &cloudpb.ListDeploymentRevisionsRequest{DeploymentId: c.Deployment.GetId(), PageSize: 50, PageToken: token})
		return page.GetRevisions(), page.GetNextPageToken(), err
	})
	if err != nil {
		return nil, fmt.Errorf("reading the history: %w", err)
	}
	out := map[string]bool{}
	for _, r := range history {
		if r.GetRevision() >= c.Revision || r.GetRemoved() || r.GetAppReleaseId() != c.Deployment.GetAppReleaseId() || r.GetConfigJson() != c.Deployment.GetConfigJson() ||
			r.GetDesiredState() != c.Deployment.GetDesiredState() || !sameSecrets(r.GetSecrets(), c.Deployment.GetSecrets()) {
			continue
		}
		ids, err := pages(func(token string) ([]string, string, error) {
			page, err := op.Service.ListDeploymentRevisionDevices(ctx, &cloudpb.ListDeploymentRevisionDevicesRequest{DeploymentId: c.Deployment.GetId(), Revision: r.GetRevision(), PageToken: token})
			return page.GetDeviceIds(), page.GetNextPageToken(), err
		})
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if uri := certs.DeviceSPIFFEURI(op.OrganizationID, id); current[uri] {
				out[uri] = true
			}
		}
	}
	return out, nil
}
func sameSecrets(a, b []*cloudpb.SecretRef) bool {
	if len(a) != len(b) {
		return false
	}
	versions := map[string]int32{}
	for _, r := range a {
		if r.GetName() == "" || r.GetVersion() < 1 || versions[r.GetName()] != 0 {
			return false
		}
		versions[r.GetName()] = r.GetVersion()
	}
	for _, r := range b {
		if v, ok := versions[r.GetName()]; !ok || v != r.GetVersion() {
			return false
		}
		delete(versions, r.GetName())
	}
	return true
}
