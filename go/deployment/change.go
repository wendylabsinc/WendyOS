package deployment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"
)

// Change lists reviewed device IDs. Assign is the set receiving instructions
// on update, or the entire restored selection on rollback.
type Change struct {
	Current        *pb.Deployment
	Assign, Remove []string
	Moves          map[string]string
	Recipients     Lookup
	Prepare        func(context.Context, *pb.Deployment, string) (PreparedGrant, error)
}

// PreparedGrant separates opening release material before a mutation from
// sealing a new grant only after Cloud acknowledges the reviewed revision.
// Close releases any material even when the mutation fails.
type PreparedGrant struct {
	Store func(context.Context, *pb.Deployment) (*Grant, error)
	Close func()
}

// GrantError indicates that a recorded revision needs its key repaired
// before delivery can resume.
type GrantError struct {
	Name string
	Err  error
}

func (e *GrantError) Error() string { return fmt.Sprintf("%s: %v", e.Name, e.Err) }
func (e *GrantError) Unwrap() error { return e.Err }

type revision struct {
	secrets         []*pb.SecretRef
	release, config string
	state           pb.Running
	validity        time.Duration
}

func (op Client) checkCurrent(ctx context.Context, d *pb.Deployment) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if op.OrganizationID == "" || op.Invoke == nil || op.Service == nil || d.GetId() == "" || (d.GetOrganizationId() != "" && d.GetOrganizationId() != op.OrganizationID) {
		return errors.New("missing or mismatched deployment, organization, service or signing policy")
	}
	if d.GetRevision() < 1 || d.GetRevision() >= TerminalRevision || d.GetRemovedAt() != nil {
		return fmt.Errorf("deployment %s cannot be changed: it has no current revision", d.GetId())
	}
	return nil
}

// Update records one revision using the reviewed request. A non-nil result
// with an error means the revision exists but needs recovery, not resubmission.
func (op Client) Update(ctx context.Context, c Change, r *pb.UpdateDeploymentRequest) (*pb.Deployment, error) {
	d := c.Current
	if r == nil || r.GetOrganizationId() != op.OrganizationID || r.GetDeploymentId() != d.GetId() || r.GetExpectedRevision() != d.GetRevision() {
		return nil, errors.New("update does not match the reviewed deployment revision")
	}
	secrets := d.GetSecrets()
	if r.Secrets != nil {
		secrets = r.GetSecrets().GetSecrets()
	}
	if len(secrets) != 0 && op.WrapSecrets == nil {
		return nil, errSecrets
	}
	want := revision{secrets, d.GetAppReleaseId(), d.GetConfigJson(), d.GetDesiredState(), d.GetValidity().AsDuration()}
	if r.AppReleaseId != nil {
		want.release = r.GetAppReleaseId()
	}
	if r.ConfigJson != nil {
		want.config = r.GetConfigJson()
	}
	if r.DesiredState != nil {
		want.state = r.GetDesiredState()
	}
	if r.Validity != nil {
		want.validity = r.GetValidity().AsDuration()
	}
	return op.change(ctx, c, pb.DeploymentService_UpdateDeployment_FullMethodName, r, want, true)
}

// Rollback restores a reviewed historic revision as the next revision.
// Devices already at the target may have no pending assignment.
func (op Client) Rollback(ctx context.Context, c Change, r *pb.RollbackDeploymentRequest, target *pb.DeploymentRevision) (*pb.Deployment, error) {
	d := c.Current
	if r == nil || r.GetOrganizationId() != op.OrganizationID || r.GetDeploymentId() != d.GetId() || r.GetExpectedRevision() != d.GetRevision() ||
		target.GetDeploymentId() != d.GetId() || r.GetToRevision() != target.GetRevision() || r.GetToRevision() < 1 || r.GetToRevision() >= d.GetRevision() || target.GetAppReleaseId() == "" {
		return nil, errors.New("rollback does not match the reviewed deployment revisions")
	}
	if len(target.GetSecrets()) != 0 && op.WrapSecrets == nil {
		return nil, errSecrets
	}
	want := revision{target.GetSecrets(), target.GetAppReleaseId(), target.GetConfigJson(), target.GetDesiredState(), target.GetValidity().AsDuration()}
	if r.Validity != nil {
		want.validity = r.GetValidity().AsDuration()
	}
	return op.change(ctx, c, pb.DeploymentService_RollbackDeployment_FullMethodName, r, want, len(d.GetSecrets())+len(target.GetSecrets()) > 0)
}

func (op Client) change(ctx context.Context, c Change, method string, req proto.Message, want revision, mustAssign bool) (*pb.Deployment, error) {
	d := c.Current
	if err := op.checkCurrent(ctx, d); err != nil {
		return nil, err
	}
	remove := op.uris(c.Remove)
	approval := Approval{AppID: d.GetAppId(), Assign: op.uris(c.Assign), Remove: remove, Required: maps.Clone(remove), Moves: map[string]string{}}
	var prepared PreparedGrant
	if len(c.Assign) > 0 {
		if c.Prepare == nil {
			return nil, errors.New("missing grant policy")
		}
		keys, err := op.recipients(ctx, c.Assign, c.Recipients)
		if err != nil {
			return nil, err
		}
		if len(keys.Verified) == 0 && len(remove) == 0 {
			return nil, keys.Problems()
		}
		approval.Verified, approval.Blocked = keys.Verified, keys.Blocked
		for _, id := range c.Assign {
			uri := certs.DeviceSPIFFEURI(op.OrganizationID, id)
			if mustAssign {
				approval.Required[uri] = true
			}
			approval.Moves[uri] = c.Moves[id]
		}
		prepared, err = c.Prepare(ctx, d, want.release)
		if prepared.Close != nil {
			defer prepared.Close()
		}
		if err != nil {
			return nil, err
		}
		if prepared.Store == nil {
			return nil, errors.New("missing grant storage policy")
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resp := new(pb.DeploymentChangeResponse)
	if err := op.Invoke(ctx, method, req, resp); err != nil {
		return nil, fmt.Errorf("changing %s: %w", d.GetName(), err)
	}
	n := resp.GetDeployment()
	if !op.next(d, n) || n.GetRemovedAt() != nil || n.GetAppReleaseId() != want.release || n.GetConfigJson() != want.config || n.GetDesiredState() != want.state {
		return nil, fmt.Errorf("Cloud recorded a change of %s that differs from the one asked for; nothing was sent to devices", d.GetName())
	}
	if !sameSecrets(n.GetSecrets(), want.secrets) {
		return n, errors.New("Cloud recorded different deployment secrets")
	}
	approval.Deployment, approval.Revision = n, n.GetRevision()
	if prepared.Store != nil {
		grant, err := prepared.Store(ctx, n)
		if err == nil {
			approval.Grant, err = validatedGrant(grant, want.validity)
		}
		if err != nil {
			return n, &GrantError{d.GetName(), err}
		}
	}
	return n, op.Deliver(ctx, approval, resp.GetToSign(), resp.GetNextPageToken())
}

func validatedGrant(g *Grant, validity time.Duration) (*Grant, error) {
	if g == nil || g.Wrap == nil || g.KeyID == "" || g.ManifestDigest == "" {
		return nil, errors.New("missing deployment key, manifest digest or wrapping policy")
	}
	copy := *g
	copy.Validity = validity
	return &copy, nil
}

func (op Client) next(old, n *pb.Deployment) bool {
	return n.GetId() == old.GetId() && n.GetAppId() == old.GetAppId() && n.GetRevision() == old.GetRevision()+1 &&
		(n.GetOrganizationId() == "" || n.GetOrganizationId() == op.OrganizationID)
}

func (op Client) uris(ids []string) map[string]bool {
	out := map[string]bool{}
	for _, id := range ids {
		out[certs.DeviceSPIFFEURI(op.OrganizationID, id)] = true
	}
	return out
}

// Remove records a removal and sends terminal statements only to the
// reviewed device IDs. The recorded revision itself remains sequential.
func (op Client) Remove(ctx context.Context, d *pb.Deployment, ids []string, note string) (*pb.Deployment, error) {
	if err := op.checkCurrent(ctx, d); err != nil {
		return nil, err
	}
	resp := new(pb.DeploymentChangeResponse)
	req := &pb.RemoveDeploymentRequest{OrganizationId: op.OrganizationID, DeploymentId: d.GetId(), ExpectedRevision: d.GetRevision(), Note: note}
	if err := op.Invoke(ctx, pb.DeploymentService_RemoveDeployment_FullMethodName, req, resp); err != nil {
		return nil, fmt.Errorf("removing %s: %w", d.GetName(), err)
	}
	n := resp.GetDeployment()
	if !op.next(d, n) || n.GetRemovedAt() == nil {
		return nil, fmt.Errorf("Cloud did not record %s as removed; nothing was sent to devices", d.GetName())
	}
	remove := op.uris(ids)
	return n, op.Deliver(ctx, Approval{Deployment: n, AppID: d.GetAppId(), Revision: TerminalRevision, Remove: remove, Required: remove}, resp.GetToSign(), resp.GetNextPageToken())
}

// Rotation reissues the current revision only to explicitly named devices.
// Replace persists the new key after every recipient has been verified.
type Rotation struct {
	DeploymentID, AppID string
	Devices             []string
	Recipients          Lookup
	Replace             func(context.Context) (*Grant, error)
	Failed              func(string, error)
}

func (op Client) Rotate(ctx context.Context, d *pb.Deployment, r Rotation) error {
	if err := op.checkCurrent(ctx, d); err != nil {
		return err
	}
	if d.GetId() != r.DeploymentID || d.GetAppId() != r.AppID || len(r.Devices) == 0 || r.Replace == nil {
		return errors.New("rotation requires a matching deployment, named devices and key replacement policy")
	}
	if len(d.GetSecrets()) != 0 && op.WrapSecrets == nil {
		return errSecrets
	}
	keys, err := op.recipients(ctx, r.Devices, r.Recipients)
	if err != nil {
		return err
	}
	if err := keys.Problems(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	grant, err := r.Replace(ctx)
	if err != nil {
		return err
	}
	grant, err = validatedGrant(grant, d.GetValidity().AsDuration())
	if err != nil {
		return err
	}
	var errs []error
	for _, device := range slices.Sorted(maps.Keys(keys.Verified)) {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := op.Assign(ctx, d, grant, r.AppID, device, keys.Verified[device], "", 0); err != nil {
			if r.Failed != nil {
				r.Failed(device, err)
			}
			errs = append(errs, fmt.Errorf("%s: %w", device, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("deployment %s: %d of %d devices not re-assigned: %w", r.DeploymentID, len(errs), len(keys.Verified), err)
	}
	return nil
}
