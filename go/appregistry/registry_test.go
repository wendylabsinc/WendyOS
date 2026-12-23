package appregistry_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/appregistry"
	"github.com/wendylabsinc/wendy/go/deployment"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The read connection has no mutation handlers. Signing is injected separately.
type registry struct {
	grpc.ClientConnInterface
	app   *pb.App
	pages map[string]*pb.ListPendingDeviceStatementsResponse
}

func (r registry) Invoke(_ context.Context, method string, in, out any, _ ...grpc.CallOption) error {
	switch method {
	case pb.AppService_GetApp_FullMethodName:
		if r.app == nil {
			return status.Error(codes.NotFound, "absent")
		}
		proto.Merge(out.(*pb.App), r.app)
	case pb.RoleService_ListRoles_FullMethodName:
		out.(*pb.ListRolesResponse).Roles = []*pb.Role{
			{Id: "role", Name: "app-viewer", IsBuiltin: true, Kind: pb.RoleKind_ROLE_KIND_APP},
			{Id: "custom", Name: "app-viewer", Kind: pb.RoleKind_ROLE_KIND_APP},
			{Id: "organization", Name: "app-viewer", IsBuiltin: true, Kind: pb.RoleKind_ROLE_KIND_ORGANIZATION},
		}
	case pb.DeploymentService_ListPendingDeviceStatements_FullMethodName:
		req := in.(*pb.ListPendingDeviceStatementsRequest)
		if req.GetAppId() != r.app.GetId() || req.GetDeploymentId() != "" {
			return errors.New("wrong scope")
		}
		page := r.pages[req.GetPageToken()]
		if page == nil {
			return errors.New("unexpected page")
		}
		proto.Merge(out.(*pb.ListPendingDeviceStatementsResponse), page)
	default:
		return fmt.Errorf("unexpected read %s", method)
	}
	return nil
}

func TestCreateReportsConfirmedChanges(t *testing.T) {
	failure := errors.New("interrupted")
	for _, tc := range []struct {
		name                        string
		upsert, notify, secondGrant error
		want                        appregistry.CreateResult
	}{
		{"before creation", failure, nil, nil, appregistry.CreateResult{}},
		{"notification failure", nil, failure, nil, appregistry.CreateResult{Created: true}},
		{"permission denied", nil, status.Error(codes.PermissionDenied, "denied"), nil, appregistry.CreateResult{Created: true, NotificationsDenied: true, Granted: 2}},
		{"grant failure", nil, nil, failure, appregistry.CreateResult{Created: true, NotificationsEnabled: true, Granted: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := appregistry.Client{OrganizationID: uuid.NewString(), Conn: registry{}}
			var grants, lookups int
			c.Invoke = func(_ context.Context, method string, in, out proto.Message) error {
				switch method {
				case pb.AppService_UpsertApp_FullMethodName:
					req := in.(*pb.UpsertAppRequest)
					if req.GetName() != "Demo" || req.GetDetails() != "Details" || req.GetLifecyclePolicy() == nil || req.GetOrganizationId() != c.OrganizationID {
						t.Fatal("lost reviewed settings")
					}
					return tc.upsert
				case pb.AppService_UpdateApp_FullMethodName:
					if !in.(*pb.UpdateAppRequest).GetCanSendNotifications() {
						t.Fatal("wrong notification choice")
					}
					return tc.notify
				case pb.AccessService_CreateBinding_FullMethodName:
					req := in.(*pb.CreateBindingRequest)
					if req.GetOrganizationId() != c.OrganizationID || req.GetScopeRef() != "demo" || req.GetScopeType() != pb.BindingScopeType_BINDING_SCOPE_TYPE_APP || req.GetEffect() != pb.BindingEffect_BINDING_EFFECT_ALLOW || req.GetRoleId() != "role" {
						t.Fatal("incorrect role or scope")
					}
					grants++
					if grants == 2 {
						return tc.secondGrant
					}
					if req.GetPrincipalId() != "member" {
						t.Fatal("email not resolved")
					}
					return nil
				default:
					t.Fatal("unreviewed mutation")
					return nil
				}
			}
			plan, err := c.PrepareCreate(t.Context(), "demo")
			if err != nil {
				t.Fatal(err)
			}
			plan.Name, plan.Details, plan.Notify, plan.Policy = "Demo", "Details", true, &pb.LifecyclePolicy{}
			roles, err := plan.RoleIDs(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			roles["viewer"] = "unreviewed"
			err = plan.ResolveAccess(t.Context(), []appregistry.Grant{{Principal: "Member@example.invalid", Role: "viewer"}, {Principal: "another@example.invalid", Role: "viewer"}}, func(context.Context) (map[string]string, error) {
				lookups++
				return map[string]string{"member@example.invalid": "member", "another@example.invalid": "another"}, nil
			})
			if err != nil || lookups != 1 || grants != 0 {
				t.Fatalf("grant review: %v, %d lookups, %d writes", err, lookups, grants)
			}
			got, err := plan.Create(t.Context())
			wantErr := tc.upsert == failure || tc.notify == failure || tc.secondGrant == failure
			if got != tc.want || (wantErr && !errors.Is(err, failure)) || (!wantErr && err != nil) {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func TestCreateRefusesUnreviewedAccess(t *testing.T) {
	c := appregistry.Client{OrganizationID: uuid.NewString(), Conn: registry{app: &pb.App{Id: "demo"}}}
	c.Invoke = func(context.Context, string, proto.Message, proto.Message) error {
		t.Fatal("unexpected write")
		return nil
	}
	if _, err := c.PrepareCreate(t.Context(), "demo"); !errors.Is(err, appregistry.ErrIDTaken) {
		t.Fatalf("taken ID: %v", err)
	}
	c.Conn = registry{}
	plan, err := c.PrepareCreate(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	plan.Name = "Demo"
	access := []appregistry.Grant{{Role: "viewer", UserID: "member"}, {Role: "owner", UserID: "member"}}
	if err := plan.ResolveAccess(t.Context(), access, nil); err == nil {
		t.Fatal("accepted unknown role")
	}
	if _, err := plan.Create(t.Context()); err == nil {
		t.Fatal("allowed a partial grant set")
	}
}

func fixture(t *testing.T) (appregistry.Client, *registry, *pb.PendingDeviceStatement) {
	t.Helper()
	org := uuid.NewString()
	row := &pb.PendingDeviceStatement{
		DeploymentId: uuid.NewString(), Device: "spiffe://wendy.sh/tenant/" + org + "/device/" + uuid.NewString(),
		Kind: pb.PendingDeviceStatement_KIND_UNASSIGN,
	}
	r := &registry{app: &pb.App{Id: "demo", OrganizationId: org}, pages: map[string]*pb.ListPendingDeviceStatementsResponse{
		"": {Statements: []*pb.PendingDeviceStatement{row}},
	}}
	return appregistry.Client{OrganizationID: org, Conn: r}, r, row
}

func TestDeleteReviewRefusesUnsafePages(t *testing.T) {
	for _, tc := range []string{"cycle", "foreign", "assign", "wrong app"} {
		t.Run(tc, func(t *testing.T) {
			c, r, row := fixture(t)
			switch tc {
			case "cycle":
				r.pages[""].NextPageToken = "again"
				r.pages["again"] = r.pages[""]
			case "foreign":
				row.Device = strings.Replace(row.Device, c.OrganizationID, uuid.NewString(), 1)
			case "assign":
				row.Kind = pb.PendingDeviceStatement_KIND_ASSIGN
			case "wrong app":
				r.app.Id = "different"
			}
			if p, err := c.PrepareDelete(t.Context(), "demo"); err == nil || p != nil {
				t.Fatal("accepted an incomplete or out-of-scope plan")
			}
		})
	}
}

func TestDeleteRequiresConsentAndResignsOnRetry(t *testing.T) {
	c, r, row := fixture(t)
	var signed []string
	var attempts int
	c.Sign = func(_ context.Context, method string, msg proto.Message) (*pb.SignedRequest, error) {
		signed = append(signed, method)
		switch req := msg.(type) {
		case *pb.UnassignDeviceRequest:
			if req.GetRevision() != deployment.TerminalRevision || req.GetDevice() != row.GetDevice() || req.GetValidUntil() == nil {
				t.Fatal("incorrect terminal removal")
			}
		case *pb.DetachDeviceRequest:
			if req.GetAppId() != "demo" || req.GetDevice() != row.GetDevice() {
				t.Fatal("incorrect detach")
			}
		default:
			t.Fatal("unexpected statement")
		}
		return &pb.SignedRequest{}, nil
	}
	c.Invoke = func(_ context.Context, method string, in, out proto.Message) error {
		req := in.(*pb.DeleteAppRequest)
		if method != pb.AppService_DeleteApp_FullMethodName || req.GetId() != "demo" || req.GetOrganizationId() != c.OrganizationID {
			t.Fatal("incorrect deletion scope")
		}
		attempts++
		if len(req.GetDeviceRemovals()) > 0 {
			return status.Errorf(codes.PermissionDenied, "Removal (device %s) refused: can't reach this device", row.GetDevice())
		}
		if len(req.GetDeviceDetachments()) != 1 {
			t.Fatal("missing detach")
		}
		return nil
	}
	row.Kind = pb.PendingDeviceStatement_KIND_DETACH
	plan, err := c.PrepareDelete(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	var required *appregistry.DetachRequired
	if _, err := plan.Delete(t.Context(), nil, nil); !errors.As(err, &required) || len(signed) != 0 {
		t.Fatalf("unsigned refusal: %v", err)
	}
	row.Kind = pb.PendingDeviceStatement_KIND_UNASSIGN
	r.app.DeletionStartedAt = timestamppb.Now()
	plan, err = c.PrepareDelete(t.Context(), "demo")
	if err != nil || !plan.Started() {
		t.Fatalf("resume: %v", err)
	}
	if _, err := plan.Delete(t.Context(), nil, nil); !errors.As(err, &required) || attempts != 1 {
		t.Fatalf("silent detach: %v", err)
	}
	choices := map[string]bool{}
	reviewed := plan.Targets()[0]
	plan.Targets()[0].DeviceID = uuid.NewString()
	result, err := plan.Delete(t.Context(), choices, func(_ context.Context, target appregistry.Target) error {
		if target != reviewed {
			t.Fatal("approval requested for a different target")
		}
		return nil
	})
	if err != nil || !result.Deleted || !result.Detach[reviewed.DeviceID] || len(choices) != 0 || attempts != 3 {
		t.Fatalf("retry: %+v, %v", result, err)
	}
	if !slices.Equal(signed, []string{pb.DeploymentService_UnassignDevice_FullMethodName, pb.DeploymentService_UnassignDevice_FullMethodName, pb.DeploymentService_DetachDevice_FullMethodName}) {
		t.Fatalf("statements %v", signed)
	}
}

func TestDeleteReportsInterruptedBatches(t *testing.T) {
	c, r, row := fixture(t)
	other := proto.Clone(row).(*pb.PendingDeviceStatement)
	other.DeploymentId = uuid.NewString()
	r.pages[""].NextPageToken = "next"
	r.pages["next"] = &pb.ListPendingDeviceStatementsResponse{Statements: []*pb.PendingDeviceStatement{row, other}}
	var calls int
	c.Sign = func(context.Context, string, proto.Message) (*pb.SignedRequest, error) {
		return &pb.SignedRequest{}, nil
	}
	c.Invoke = func(_ context.Context, _ string, in, out proto.Message) error {
		if len(in.(*pb.DeleteAppRequest).GetDeviceRemovals()) != 1 {
			t.Fatal("duplicate device in batch")
		}
		calls++
		if calls == 1 {
			return status.Error(codes.FailedPrecondition, "devices still need removal")
		}
		return context.Canceled
	}
	plan, err := c.PrepareDelete(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	result, err := plan.Delete(t.Context(), nil, nil)
	if !errors.Is(err, context.Canceled) || result.Deleted || result.Batches != 1 || result.Submitted != 1 || calls != 2 {
		t.Fatalf("partial delete: %+v, %v", result, err)
	}
}

func TestDeleteNeverConvertsAnUnknownDetachToRemoval(t *testing.T) {
	c, _, _ := fixture(t)
	c.Sign = func(context.Context, string, proto.Message) (*pb.SignedRequest, error) {
		t.Fatal("unexpected signature")
		return nil, nil
	}
	c.Invoke = func(context.Context, string, proto.Message, proto.Message) error {
		t.Fatal("unexpected mutation")
		return nil
	}
	plan, err := c.PrepareDelete(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	var missing *appregistry.UnknownDevice
	if _, err := plan.DetachIDs([]string{"absent"}); !errors.As(err, &missing) {
		t.Fatalf("unknown name: %v", err)
	}
	if _, err := plan.Delete(t.Context(), map[string]bool{uuid.NewString(): true}, nil); !errors.As(err, &missing) {
		t.Fatalf("unknown ID: %v", err)
	}
}

func TestDeleteNotFoundRequiresPriorProgress(t *testing.T) {
	c, r, _ := fixture(t)
	r.pages[""].Statements = nil
	c.Invoke = func(context.Context, string, proto.Message, proto.Message) error {
		return status.Error(codes.NotFound, "absent")
	}
	for _, started := range []bool{false, true} {
		if started {
			r.app.DeletionStartedAt = timestamppb.Now()
		}
		plan, err := c.PrepareDelete(t.Context(), "demo")
		if err != nil {
			t.Fatal(err)
		}
		got, err := plan.Delete(t.Context(), nil, nil)
		if got.Deleted != started || (started && err != nil) || (!started && status.Code(err) != codes.NotFound) {
			t.Fatalf("started %v returned %+v, %v", started, got, err)
		}
	}
}
