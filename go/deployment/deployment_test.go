package deployment_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/deployment"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type service struct {
	pb.DeploymentServiceClient
	pending func(string) *pb.ListPendingDeviceStatementsResponse
	states  func() *pb.ListAppDeviceStatesResponse
}

func (s service) ListPendingDeviceStatements(_ context.Context, in *pb.ListPendingDeviceStatementsRequest, _ ...grpc.CallOption) (*pb.ListPendingDeviceStatementsResponse, error) {
	return s.pending(in.GetPageToken()), nil
}
func (s service) ListAppDeviceStates(context.Context, *pb.ListAppDeviceStatesRequest, ...grpc.CallOption) (*pb.ListAppDeviceStatesResponse, error) {
	if s.states == nil {
		return &pb.ListAppDeviceStatesResponse{}, nil
	}
	return s.states(), nil
}

const prefix = "spiffe://wendy.sh/tenant/example/device/"

func statement(id string) *pb.PendingDeviceStatement {
	return &pb.PendingDeviceStatement{Device: prefix + id, DeploymentId: "current", Revision: 2, Kind: pb.PendingDeviceStatement_KIND_ASSIGN}
}

func TestDeliverChecksEveryPageAgainstApproval(t *testing.T) {
	failed := errors.New("registration unavailable")
	var sent []string
	op := deployment.Client{OrganizationID: "example", Service: service{pending: func(token string) *pb.ListPendingDeviceStatementsResponse {
		if token != "second" {
			t.Fatal(token)
		}
		return &pb.ListPendingDeviceStatementsResponse{Statements: []*pb.PendingDeviceStatement{statement("allowed"), statement("unexpected")}}
	}}, Invoke: func(_ context.Context, method string, req, reply proto.Message) error {
		a := req.(*pb.DeviceAssignment)
		if method != pb.DeploymentService_AssignDevice_FullMethodName || a.GetDevice() != prefix+"allowed" || a.GetRevision() != 2 || a.GetDeploymentKeyId() != "key" {
			t.Fatal("unexpected assignment")
		}
		reply.(*pb.DeviceStatementResponse).PostboxEntryId = 5
		return nil
	}, Sent: func(device string, _ *pb.Deployment, removal bool, entry deployment.Statement) {
		if entry.Entry != 5 || removal {
			t.Fatal("wrong receipt")
		}
		sent = append(sent, device)
	}}
	approval := deployment.Approval{Deployment: &pb.Deployment{Id: "current", Revision: 2}, Revision: 2, AppID: "app",
		Grant: &deployment.Grant{KeyID: "key", Wrap: func(device string, key []byte) (*pb.KeyWrap, error) {
			if device != prefix+"allowed" || string(key) != "public" {
				t.Fatal("unexpected key wrap")
			}
			return &pb.KeyWrap{}, nil
		}},
		Assign:   map[string]bool{prefix + "allowed": true, prefix + "blocked": true},
		Verified: map[string][]byte{prefix + "allowed": []byte("public")},
		Blocked:  map[string]error{prefix + "blocked": failed},
		Required: map[string]bool{prefix + "missing": true}}
	wrong := statement("allowed")
	wrong.ReplacesDeploymentId = "other"
	wrong.ReplacesRevision = 3
	err := op.Deliver(t.Context(), approval, []*pb.PendingDeviceStatement{statement("blocked"), wrong}, "second")
	if !errors.Is(err, failed) || !slices.Equal(sent, []string{prefix + "allowed"}) {
		t.Fatalf("sent %v, error %v", sent, err)
	}
	for _, want := range []string{"move it from deployment other", "unexpected: Cloud asked", "missing: Cloud did not ask"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestReviewResumeRefusesMoveBeforeConsent(t *testing.T) {
	op := deployment.Client{OrganizationID: "example", Service: service{states: func() *pb.ListAppDeviceStatesResponse { return &pb.ListAppDeviceStatesResponse{} }}}
	row := statement("test")
	row.ReplacesDeploymentId = "previous"
	_, _, err := op.ReviewResume(t.Context(), &pb.Deployment{Id: "current", Revision: 2}, []*pb.PendingDeviceStatement{row}, func(deployment.ResumeStep) error {
		t.Fatal("cannot confirm unknown move source")
		return nil
	})
	var move *deployment.ErrMoveSource
	if !errors.As(err, &move) || move.DeviceID != "test" {
		t.Fatal(err)
	}
}

func TestWatchFiltersOlderReportsAndUnsentDevices(t *testing.T) {
	calls := 0
	op := deployment.Client{OrganizationID: "example", Service: service{states: func() *pb.ListAppDeviceStatesResponse {
		calls++
		state := &pb.AssetApp{PostboxEntryId: 1, Outcome: pb.ApplyOutcome_APPLY_OUTCOME_APPLIED, DesiredState: pb.Running_RUNNING}
		if calls >= 3 {
			state.PostboxEntryId = 2
		}
		return &pb.ListAppDeviceStatesResponse{Rows: []*pb.AppDeviceState{{AssetId: "test", State: state}, {AssetId: "other"}}}
	}}}
	var changes []deployment.State
	result, err := op.Watch(t.Context(), &pb.Deployment{Id: "current"}, deployment.WatchOptions{
		Sent: map[string]deployment.Statement{prefix + "test": {Entry: 2}}, Follow: true, Interval: time.Millisecond, Timeout: time.Second,
		Changed: func(p deployment.Progress) { changes = append(changes, p.State) },
	})
	if err != nil || result.TimedOut || result.Total != 1 || !slices.Equal(changes, []deployment.State{deployment.Waiting, deployment.Running}) {
		t.Fatalf("%v %v %v", result, changes, err)
	}
}

func TestWatchMissingReceiptAndCancellation(t *testing.T) {
	op := deployment.Client{OrganizationID: "example", Service: service{states: func() *pb.ListAppDeviceStatesResponse { return &pb.ListAppDeviceStatesResponse{} }}}
	opts := deployment.WatchOptions{Sent: map[string]deployment.Statement{prefix + "unknown": {Entry: 2}}, Follow: true, Timeout: time.Nanosecond}
	result, err := op.Watch(t.Context(), &pb.Deployment{}, opts)
	if err != nil || !result.TimedOut || !slices.Equal(result.Pending, []string{"unknown"}) {
		t.Fatalf("%v %v", result, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := op.Watch(ctx, &pb.Deployment{}, opts); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestCreateScopesVerifiedDirectoryToReviewedDevices(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	plan := deployment.Plan{AppID: "test", Request: &pb.CreateDeploymentRequest{OrganizationId: "example", ConfigJson: "{}"}, Devices: []string{"reviewed"}, Verified: map[string][]byte{prefix + "extra": []byte("public")}}
	op := deployment.Client{OrganizationID: "example", Service: service{}, Invoke: func(_ context.Context, method string, req, reply proto.Message) error {
		if method != pb.DeploymentService_CreateDeploymentV2_FullMethodName {
			t.Fatal("unexpected mutation")
		}
		resp := reply.(*pb.DeploymentChangeResponse)
		resp.Deployment = &pb.Deployment{Id: id, AppId: "test", Revision: 1, ConfigJson: "{}"}
		resp.ToSign = []*pb.PendingDeviceStatement{{Device: prefix + "extra", DeploymentId: id, Revision: 1, Kind: pb.PendingDeviceStatement_KIND_ASSIGN}}
		return nil
	}}
	created, err := op.Create(t.Context(), plan, func(context.Context, *pb.Deployment) (*deployment.Grant, error) {
		return &deployment.Grant{KeyID: "key", ManifestDigest: "digest", Wrap: func(string, []byte) (*pb.KeyWrap, error) { t.Fatal("unreviewed device"); return nil, nil }}, nil
	})
	if created.GetId() != id || err == nil || !strings.Contains(err.Error(), "which was not asked for") || !strings.Contains(err.Error(), "reviewed: Cloud did not ask") {
		t.Fatalf("expected resumable delivery failure, got %v", err)
	}
	plan.AppID = "different"
	created, err = op.Create(t.Context(), plan, func(context.Context, *pb.Deployment) (*deployment.Grant, error) {
		t.Fatal("unexpected grant")
		return nil, nil
	})
	if created != nil || err == nil {
		t.Fatal("accepted mismatched deployment")
	}
}
