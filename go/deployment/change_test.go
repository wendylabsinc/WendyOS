package deployment_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/deployment"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func current() *pb.Deployment {
	return &pb.Deployment{Id: "current", AppId: "app", Revision: 2, AppReleaseId: "before"}
}
func directory(context.Context, []string) (deployment.Recipients, error) {
	return deployment.Recipients{Verified: map[string][]byte{prefix + "a": {1}, prefix + "b": {2}, prefix + "extra": {3}}}, nil
}
func grant() *deployment.Grant {
	return &deployment.Grant{KeyID: "key", ManifestDigest: "digest", Wrap: func(string, []byte) (*pb.KeyWrap, error) { return &pb.KeyWrap{}, nil }}
}

func TestChangeChecksBeforeStoringGrantAndReportsRecordedFailure(t *testing.T) {
	failure := errors.New("storage unavailable")
	for _, stage := range []string{"stale", "mismatch", "storage", "delivery", "missing", "success"} {
		t.Run(stage, func(t *testing.T) {
			var closed, stored, invoked, sent bool
			op := deployment.Client{OrganizationID: "example", Service: service{}, Invoke: func(_ context.Context, method string, req, reply proto.Message) error {
				switch method {
				case pb.DeploymentService_UpdateDeployment_FullMethodName:
					invoked = true
					resp := reply.(*pb.DeploymentChangeResponse)
					resp.Deployment = current()
					resp.Deployment.Revision = 3
					resp.Deployment.AppReleaseId = "after"
					if stage == "mismatch" {
						resp.Deployment.ConfigJson = "changed"
					}
					if stage != "missing" {
						row := statement("a")
						row.Revision = 3
						resp.ToSign = []*pb.PendingDeviceStatement{row}
					}
				case pb.DeploymentService_AssignDevice_FullMethodName:
					if !stored || closed || req.(*pb.DeviceAssignment).GetAppReleaseId() != "after" {
						t.Fatal("wrong grant scope")
					}
					sent = true
					if stage == "delivery" {
						return failure
					}
				default:
					t.Fatal(method)
				}
				return nil
			}}
			change := deployment.Change{Current: current(), Assign: []string{"a"}, Recipients: directory,
				Prepare: func(_ context.Context, _ *pb.Deployment, release string) (deployment.PreparedGrant, error) {
					if invoked || release != "after" {
						t.Fatal("wrong preflight")
					}
					return deployment.PreparedGrant{Close: func() { closed = true }, Store: func(_ context.Context, d *pb.Deployment) (*deployment.Grant, error) {
						if !invoked || d.GetRevision() != 3 {
							t.Fatal("stored before acknowledgment")
						}
						stored = true
						if stage == "storage" {
							return nil, failure
						}
						return grant(), nil
					}}, nil
				}}
			req := &pb.UpdateDeploymentRequest{OrganizationId: "example", DeploymentId: "current", ExpectedRevision: 2, AppReleaseId: proto.String("after")}
			if stage == "stale" {
				req.ExpectedRevision = 1
			}
			result, err := op.Update(t.Context(), change, req)
			var storage *deployment.GrantError
			if closed != (stage != "stale") {
				t.Fatal("prepared grant lifetime")
			}
			switch stage {
			case "stale":
				if err == nil || invoked || result != nil {
					t.Fatal("stale change recorded")
				}
			case "mismatch":
				if err == nil || stored || result != nil {
					t.Fatal("unreviewed change accepted")
				}
			case "storage":
				if result == nil || !errors.As(err, &storage) || !errors.Is(err, failure) || sent {
					t.Fatal(err)
				}
			case "delivery":
				if result == nil || errors.As(err, &storage) || !errors.Is(err, failure) || !sent {
					t.Fatal(err)
				}
			case "missing":
				if result == nil || err == nil || !strings.Contains(err.Error(), "did not ask") {
					t.Fatal(err)
				}
			default:
				if err != nil || !sent || result.GetRevision() != 3 {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRollbackValidatesTargetAndAllowsUnchangedDevices(t *testing.T) {
	req := &pb.RollbackDeploymentRequest{OrganizationId: "example", DeploymentId: "current", ExpectedRevision: 2, ToRevision: 1}
	target := &pb.DeploymentRevision{DeploymentId: "other", Revision: 1, AppReleaseId: "before"}
	invoked := false
	op := deployment.Client{OrganizationID: "example", Service: service{}, Invoke: func(_ context.Context, method string, _, reply proto.Message) error {
		if method != pb.DeploymentService_RollbackDeployment_FullMethodName {
			t.Fatal(method)
		}
		invoked = true
		d := current()
		d.Revision++
		reply.(*pb.DeploymentChangeResponse).Deployment = d
		return nil
	}}
	c := deployment.Change{Current: current(), Assign: []string{"a"}, Recipients: directory, Prepare: func(context.Context, *pb.Deployment, string) (deployment.PreparedGrant, error) {
		return deployment.PreparedGrant{Store: func(context.Context, *pb.Deployment) (*deployment.Grant, error) { return grant(), nil }}, nil
	}}
	if _, err := op.Rollback(t.Context(), c, req, target); err == nil || invoked {
		t.Fatal("unrelated target accepted")
	}
	target.DeploymentId = "current"
	if _, err := op.Rollback(t.Context(), c, req, target); err != nil || !invoked {
		t.Fatal(err)
	}
}

func TestRemovalRequiresSequentialRecordAndTerminalInstructions(t *testing.T) {
	written := int32(2)
	sent := 0
	op := deployment.Client{OrganizationID: "example", Service: service{}, Invoke: func(_ context.Context, method string, req, reply proto.Message) error {
		switch method {
		case pb.DeploymentService_RemoveDeployment_FullMethodName:
			if req.(*pb.RemoveDeploymentRequest).GetExpectedRevision() != 2 {
				t.Fatal("wrong expected revision")
			}
			resp := reply.(*pb.DeploymentChangeResponse)
			resp.Deployment = current()
			resp.Deployment.Revision = written
			resp.Deployment.RemovedAt = timestamppb.Now()
			for _, id := range []string{"a", "extra"} {
				row := statement(id)
				row.Kind = pb.PendingDeviceStatement_KIND_UNASSIGN
				row.Revision = deployment.TerminalRevision
				resp.ToSign = append(resp.ToSign, row)
			}
		case pb.DeploymentService_UnassignDevice_FullMethodName:
			r := req.(*pb.UnassignDeviceRequest)
			if r.GetRevision() != deployment.TerminalRevision || r.GetDevice() != prefix+"a" {
				t.Fatal("wrong removal")
			}
			sent++
		default:
			t.Fatal(method)
		}
		return nil
	}}
	if d, err := op.Remove(t.Context(), current(), []string{"a"}, ""); err == nil || d != nil || sent != 0 {
		t.Fatal("accepted stale removal")
	}
	written++
	if d, err := op.Remove(t.Context(), current(), []string{"a"}, ""); err == nil || d == nil || sent != 1 {
		t.Fatal("did not limit removal to reviewed devices")
	}
}

func TestRotationRequiresAllKeysAndRetriesIndependentDevices(t *testing.T) {
	var sent []string
	failed := errors.New("send failed")
	op := deployment.Client{OrganizationID: "example", Service: service{}, Invoke: func(_ context.Context, _ string, req, _ proto.Message) error {
		id := req.(*pb.DeviceAssignment).GetDevice()
		sent = append(sent, id)
		if id == prefix+"a" {
			return failed
		}
		return nil
	}}
	replaced := false
	r := deployment.Rotation{AppID: "app", DeploymentID: "current", Devices: []string{"a", "missing"}, Recipients: directory, Replace: func(context.Context) (*deployment.Grant, error) { replaced = true; return grant(), nil }}
	if err := op.Rotate(t.Context(), current(), r); err == nil || replaced {
		t.Fatal("rotated without all keys")
	}
	r.Devices = []string{"b", "a"}
	err := op.Rotate(t.Context(), current(), r)
	if !replaced || !errors.Is(err, failed) || !slices.Equal(sent, []string{prefix + "a", prefix + "b"}) {
		t.Fatalf("%v %v", err, sent)
	}
}

func TestReviewMovesDiscardsEarlierApprovalsOnRefusal(t *testing.T) {
	op := deployment.Client{OrganizationID: "example", Service: service{states: func() *pb.ListAppDeviceStatesResponse {
		page := &pb.ListAppDeviceStatesResponse{}
		for _, id := range []string{"a", "b"} {
			page.Rows = append(page.Rows, &pb.AppDeviceState{AssetId: id, State: &pb.AssetApp{AppId: "app", DeploymentId: proto.String("previous")}})
		}
		return page
	}}}
	refused := errors.New("declined")
	var reviewed []string
	moves, err := op.ReviewMoves(t.Context(), "app", "current", []string{"new", "a", "b"}, func(id, from string) error {
		if from != "previous" {
			t.Fatal("unexpected move")
		}
		reviewed = append(reviewed, id)
		if id == "b" {
			return refused
		}
		return nil
	})
	if !errors.Is(err, refused) || moves != nil || !slices.Equal(reviewed, []string{"a", "b"}) {
		t.Fatalf("%v %v %v", moves, reviewed, err)
	}
}
