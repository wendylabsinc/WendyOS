package deployment_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/deployment"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestResumeChecksReviewedAssignmentsAcrossPages(t *testing.T) {
	var wrapped, sent []string
	op := deployment.Client{OrganizationID: "example", Service: service{
		states: func() *pb.ListAppDeviceStatesResponse { return &pb.ListAppDeviceStatesResponse{} },
		pending: func(string) *pb.ListPendingDeviceStatementsResponse {
			return &pb.ListPendingDeviceStatementsResponse{Statements: []*pb.PendingDeviceStatement{statement("b")}}
		},
	}, Invoke: func(_ context.Context, _ string, req, _ proto.Message) error {
		sent = append(sent, req.(*pb.DeviceAssignment).GetDevice())
		return nil
	}}
	rows := []*pb.PendingDeviceStatement{statement("a")}
	approval, lookup, err := op.ReviewResume(t.Context(), current(), rows, func(deployment.ResumeStep) error { return nil })
	if err != nil || !slices.Equal(lookup, []string{"a"}) {
		t.Fatalf("lookup %v, error %v", lookup, err)
	}
	lookup[0] = "b"
	keys, _ := directory(t.Context(), lookup)
	approval.Verified = keys.Verified
	approval.Grant = grant()
	approval.Grant.Wrap = func(device string, _ []byte) (*pb.KeyWrap, error) {
		wrapped = append(wrapped, device)
		return &pb.KeyWrap{}, nil
	}
	err = op.Deliver(t.Context(), approval, rows, "next")
	want := []string{prefix + "a"}
	if err == nil || !strings.Contains(err.Error(), prefix+"b") || !slices.Equal(wrapped, want) || !slices.Equal(sent, want) {
		t.Fatalf("wrapped %v, sent %v, error %v", wrapped, sent, err)
	}
}

func TestCreateChecksReviewedConfigAndValidity(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	day := durationpb.New(24 * time.Hour)
	for _, tc := range []struct {
		name, config      string
		request, response *durationpb.Duration
		mutation, store   bool
		expected          time.Duration
	}{
		{"release defaults", "", day, day, false, false, 0},
		{"non-object", "[]", day, day, false, false, 0},
		{"negative", "{}", durationpb.New(-time.Hour), day, false, false, 0},
		{"longer response", "{}", day, durationpb.New(48 * time.Hour), true, false, 0},
		{"omitted response", "{}", day, nil, true, false, 0},
		{"one day", "{}", day, day, true, true, 24 * time.Hour},
		{"implicit default", "{}", nil, durationpb.New(60 * 24 * time.Hour), true, true, 60 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mutated, stored bool
			var expires time.Time
			op := deployment.Client{OrganizationID: "example", Service: service{}, Invoke: func(_ context.Context, method string, req, reply proto.Message) error {
				if method == pb.DeploymentService_CreateDeploymentV2_FullMethodName {
					mutated = true
					r := reply.(*pb.DeploymentChangeResponse)
					r.Deployment = &pb.Deployment{Id: id, AppId: "app", ConfigJson: "{}", Revision: 1, Validity: tc.response}
					r.ToSign = []*pb.PendingDeviceStatement{{DeploymentId: id, Revision: 1, Device: prefix + "a", Kind: pb.PendingDeviceStatement_KIND_ASSIGN}}
				} else {
					expires = req.(*pb.DeviceAssignment).GetExpiresAt().AsTime()
				}
				return nil
			}}
			keys, _ := directory(t.Context(), nil)
			p := deployment.Plan{Request: &pb.CreateDeploymentRequest{OrganizationId: "example", ConfigJson: tc.config, Validity: tc.request}, AppID: "app", Devices: []string{"a"}, Verified: keys.Verified}
			start := time.Now()
			d, err := op.Create(t.Context(), p, func(context.Context, *pb.Deployment) (*deployment.Grant, error) { stored = true; return grant(), nil })
			if mutated != tc.mutation || stored != tc.store || (d.GetId() == id) != tc.mutation || (err == nil) != tc.store {
				t.Fatalf("mutated %v stored %v deployment %v error %v", mutated, stored, d, err)
			}
			if !stored {
				if !expires.IsZero() {
					t.Fatal("signed without storing")
				}
			} else if expires.Before(start.Add(tc.expected)) || expires.After(time.Now().Add(tc.expected)) {
				t.Fatalf("unexpected expiry %v", expires)
			}
		})
	}
}

func TestSecretsRejectedBeforeMutation(t *testing.T) {
	refs := []*pb.SecretRef{{}}
	op := deployment.Client{OrganizationID: "example", Service: service{}, Invoke: func(context.Context, string, proto.Message, proto.Message) error {
		t.Fatal("unexpected mutation")
		return nil
	}}
	store := func(context.Context, *pb.Deployment) (*deployment.Grant, error) {
		t.Fatal("unexpected storage")
		return nil, nil
	}
	check := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "secrets") {
			t.Fatalf("expected unsupported secrets, got %v", err)
		}
	}
	_, err := op.Create(t.Context(), deployment.Plan{Request: &pb.CreateDeploymentRequest{OrganizationId: "example", ConfigJson: "{}", Secrets: refs}}, store)
	check(err)
	d := current()
	change := deployment.Change{Current: d, Assign: []string{"a"}, Recipients: directory, Prepare: func(context.Context, *pb.Deployment, string) (deployment.PreparedGrant, error) {
		t.Fatal("unexpected grant preparation")
		return deployment.PreparedGrant{}, nil
	}}
	update := &pb.UpdateDeploymentRequest{OrganizationId: "example", DeploymentId: d.Id, ExpectedRevision: d.Revision, Secrets: &pb.SecretSelection{Secrets: refs}}
	_, err = op.Update(t.Context(), change, update)
	check(err)
	_, err = op.Rollback(t.Context(), change, &pb.RollbackDeploymentRequest{OrganizationId: "example", DeploymentId: d.Id, ExpectedRevision: d.Revision, ToRevision: 1}, &pb.DeploymentRevision{DeploymentId: d.Id, Revision: 1, AppReleaseId: "release", Secrets: refs})
	check(err)
	d.Secrets = refs
	update.Secrets = nil
	_, err = op.Update(t.Context(), change, update)
	check(err)
	check(op.Rotate(t.Context(), d, deployment.Rotation{DeploymentID: d.Id, AppID: d.AppId, Devices: []string{"a"}, Recipients: directory, Replace: func(ctx context.Context) (*deployment.Grant, error) { return store(ctx, d) }}))
	check(op.Assign(t.Context(), d, grant(), d.AppId, prefix+"a", nil, "", 0))
}
