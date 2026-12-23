package appregistry

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/deployment"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Target identifies a pending statement. A detach leaves the app running
// with its configuration intact. An unreachable device can only be detached.
type Target struct {
	DeviceID, DeploymentID, Name string
	DetachOnly                   bool
}

// Deletion snapshots exactly the targets returned for one app. A resume
// needs a new plan and fresh approval for the remaining devices.
type Deletion struct {
	client  Client
	id      string
	started bool
	targets []Target
}

// Started reports whether a previous delete was in progress at review time.
func (p *Deletion) Started() bool { return p.started }

// Targets returns a copy in Cloud's review order. One device can appear in
// multiple deployments.
func (p *Deletion) Targets() []Target { return slices.Clone(p.targets) }

// PrepareDelete reads all pending pages without signing any statement.
func (c Client) PrepareDelete(ctx context.Context, id string) (*Deletion, error) {
	app, err := c.app(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", id, err)
	}
	if app.GetId() != id || (app.GetOrganizationId() != "" && app.GetOrganizationId() != c.OrganizationID) {
		return nil, errors.New("Cloud returned a different app or organization")
	}
	deployments := deployment.Client{OrganizationID: c.OrganizationID, Service: cloudpb.NewDeploymentServiceClient(c.Conn)}
	rows, err := deployments.PendingForApp(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("reading the devices of %s: %w", id, err)
	}
	p := &Deletion{client: c, id: id, started: app.GetDeletionStartedAt() != nil}
	for _, row := range rows {
		device, ok := strings.CutPrefix(row.GetDevice(), certs.DeviceSPIFFEURI(c.OrganizationID, ""))
		if !ok || !canonicalID(device) || !canonicalID(row.GetDeploymentId()) {
			return nil, errors.New("invalid deletion target for this organization")
		}
		if row.GetKind() != cloudpb.PendingDeviceStatement_KIND_UNASSIGN && row.GetKind() != cloudpb.PendingDeviceStatement_KIND_DETACH {
			return nil, fmt.Errorf("unexpected deletion statement %s", row.GetKind())
		}
		p.targets = append(p.targets, Target{
			DeviceID:     device,
			DeploymentID: row.GetDeploymentId(),
			Name:         cmp.Or(row.GetDeviceDisplayName(), device),
			DetachOnly:   row.GetKind() == cloudpb.PendingDeviceStatement_KIND_DETACH,
		})
	}
	return p, nil
}

func canonicalID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

// UnknownDevice identifies a detach choice outside the reviewed set.
type UnknownDevice struct{ Name string }

func (e *UnknownDevice) Error() string { return fmt.Sprintf("unknown device %q", e.Name) }

// DetachIDs resolves names or IDs against the reviewed targets, preserving
// every match for a display name shared by multiple devices.
func (p *Deletion) DetachIDs(names []string) (map[string]bool, error) {
	detach := map[string]bool{}
	for _, name := range names {
		found := false
		for _, r := range p.targets {
			if name == r.Name || name == r.DeviceID {
				detach[r.DeviceID], found = true, true
			}
		}
		if !found {
			return nil, &UnknownDevice{Name: name}
		}
	}
	return detach, nil
}

// NeedsDetach lists unreachable targets still awaiting consent.
func (p *Deletion) NeedsDetach(detach map[string]bool) []Target {
	var missing []Target
	for _, r := range p.targets {
		if r.DetachOnly && !detach[r.DeviceID] {
			missing = append(missing, r)
		}
	}
	return missing
}

// DetachRequired stops deletion when an unreachable device lacks approval.
type DetachRequired struct{ Targets []Target }

func (e *DetachRequired) Error() string {
	return fmt.Sprintf("detach approval required for %d targets", len(e.Targets))
}

// ErrDuplicateDevice means Cloud rejected two statements for one device in
// the same batch.
var ErrDuplicateDevice = errors.New("Cloud rejected duplicate device statements")

// DeleteResult describes the last known progress even on failure. Batches
// and Submitted count requests that completed or reported pending targets.
// Cloud may skip already covered devices. Only a fresh plan tells which
// statements remain. Detach records approved choices, including any retries.
type DeleteResult struct {
	Deleted            bool
	Batches, Submitted int
	Detach             map[string]bool
}

// Delete signs and sends only the reviewed targets. The detach map is keyed
// by device ID and copied before use. If a removal becomes impossible after
// review, approve must explicitly allow a detach by returning nil. Without
// that callback, Delete stops with a *DetachRequired error.
func (p *Deletion) Delete(ctx context.Context, detach map[string]bool, approve func(context.Context, Target) error) (DeleteResult, error) {
	result := DeleteResult{Detach: map[string]bool{}}
	if p.id == "" || p.client.Invoke == nil || (len(p.targets) > 0 && p.client.Sign == nil) {
		return result, errors.New("missing deletion plan or signing policy")
	}
	// Reject stale and misspelled choices before the first signature. A
	// silently ignored detach would cause a removal instead.
	requested := maps.Clone(detach)
	for _, r := range p.targets {
		if requested[r.DeviceID] {
			result.Detach[r.DeviceID] = true
		}
		delete(requested, r.DeviceID)
	}
	for key := range requested {
		return result, &UnknownDevice{Name: key}
	}
	if missing := p.NeedsDetach(result.Detach); len(missing) > 0 {
		return result, &DetachRequired{Targets: missing}
	}
	// Cloud accepts at most one entry per device per call. A second
	// deployment for the same device must use a later batch.
	seen := map[[2]string]bool{}
	var queue []Target
	for _, r := range p.targets {
		key := [2]string{r.DeploymentID, r.DeviceID}
		if !seen[key] {
			seen[key] = true
			queue = append(queue, r)
		}
	}
	for {
		batch, rest := nextBatch(queue)
		req, err := p.signedBatch(ctx, batch, result.Detach)
		if err != nil {
			return result, err
		}
		err = p.client.invoke(ctx, cloudpb.AppService_DeleteApp_FullMethodName, req, new(cloudpb.DeleteAppResponse))
		if err == nil {
			result.Deleted = true
			result.Batches++
			result.Submitted += len(batch)
			return result, nil
		}
		st := status.Convert(err)
		switch {
		case st.Code() == codes.NotFound && (p.started || result.Batches > 0):
			result.Deleted = true
			return result, nil
		case st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), "still need"):
			result.Batches++
			result.Submitted += len(batch)
			if len(rest) == 0 {
				return result, err
			}
			queue = rest
		case st.Code() == codes.InvalidArgument && strings.Contains(st.Message(), "already has an entry in this call"):
			return result, ErrDuplicateDevice
		case strings.Contains(st.Message(), "can't reach this device"):
			target, ok := refusedRemoval(batch, result.Detach, st.Message())
			if !ok {
				return result, err
			}
			if approve == nil {
				return result, &DetachRequired{Targets: []Target{target}}
			}
			if err := ctx.Err(); err != nil {
				return result, err
			}
			if err := approve(ctx, target); err != nil {
				return result, err
			}
			// Keep the queue unchanged. Every statement is signed afresh.
			result.Detach[target.DeviceID] = true
		default:
			return result, err
		}
	}
}

func nextBatch(queue []Target) (batch, rest []Target) {
	inCall := map[string]bool{}
	for _, r := range queue {
		if len(batch) < 200 && !inCall[r.DeviceID] {
			batch = append(batch, r)
			inCall[r.DeviceID] = true
		} else {
			rest = append(rest, r)
		}
	}
	return batch, rest
}

// Never infer consent for a different device from a vague refusal.
func refusedRemoval(batch []Target, detach map[string]bool, message string) (Target, bool) {
	ids := strings.FieldsFunc(message, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
	})
	var target Target
	for _, r := range batch {
		if !detach[r.DeviceID] && slices.Contains(ids, r.DeviceID) {
			if target.DeviceID != "" {
				return Target{}, false
			}
			target = r
		}
	}
	return target, target.DeviceID != ""
}

func (p *Deletion) signedBatch(ctx context.Context, batch []Target, detach map[string]bool) (*cloudpb.DeleteAppRequest, error) {
	c := p.client
	req := &cloudpb.DeleteAppRequest{Id: p.id, OrganizationId: c.OrganizationID}
	until, err := cloudrequest.ValidUntil(time.Now(), cloudrequest.MaxValidity)
	if err != nil {
		return nil, err
	}
	valid := timestamppb.New(until)
	for _, r := range batch {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		device := certs.DeviceSPIFFEURI(c.OrganizationID, r.DeviceID)
		method := cloudpb.DeploymentService_UnassignDevice_FullMethodName
		var stmt proto.Message = &cloudpb.UnassignDeviceRequest{
			OrganizationId: c.OrganizationID, DeploymentId: r.DeploymentID, Device: device,
			Revision: deployment.TerminalRevision, ValidUntil: valid,
		}
		if detach[r.DeviceID] {
			method = cloudpb.DeploymentService_DetachDevice_FullMethodName
			stmt = &cloudpb.DetachDeviceRequest{
				OrganizationId: c.OrganizationID, DeploymentId: r.DeploymentID, Device: device,
				AppId: p.id, ValidUntil: valid,
			}
		}
		signed, err := c.Sign(ctx, method, stmt)
		if err != nil {
			return nil, err
		}
		if signed == nil {
			return nil, errors.New("missing signed device statement")
		}
		if detach[r.DeviceID] {
			req.DeviceDetachments = append(req.DeviceDetachments, signed)
		} else {
			req.DeviceRemovals = append(req.DeviceRemovals, signed)
		}
	}
	return req, nil
}
