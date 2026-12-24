package appregistry

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// ErrIDTaken means the requested app already existed at review time.
var ErrIDTaken = errors.New("app ID already in use")

// Roles returns the built-in app roles in increasing order of access.
func Roles() []string { return []string{"viewer", "operator", "developer", "owner"} }

// Grant identifies a member by email or a group by issuer#group. Set UserID
// for a directory selection to skip the email lookup.
type Grant struct {
	Principal, Role, UserID string
}

// Creation holds an available app ID and its proposed settings. Use
// PrepareCreate to bind it to the organization where availability was checked.
type Creation struct {
	Name, Details string
	Notify        bool
	Policy        *cloudpb.LifecyclePolicy
	client        Client
	id            string
	roles         map[string]string
	bindings      []*cloudpb.CreateBindingRequest
	unresolved    bool
}

// PrepareCreate checks availability without reserving the ID. Cloud uses an
// upsert, so callers should commit the plan promptly after confirmation.
func (c Client) PrepareCreate(ctx context.Context, id string) (*Creation, error) {
	_, err := c.app(ctx, id)
	switch status.Code(err) {
	case codes.NotFound:
		return &Creation{client: c, id: id}, nil
	case codes.OK:
		return nil, ErrIDTaken
	default:
		return nil, fmt.Errorf("checking app id %s: %w", id, err)
	}
}

// RoleIDs returns the organization's built-in app roles, keyed by short name.
// ResolveAccess uses the same snapshot, even if the caller edits this map.
func (p *Creation) RoleIDs(ctx context.Context) (map[string]string, error) {
	if p.client.Conn == nil {
		return nil, errors.New("missing Cloud connection")
	}
	if p.roles == nil {
		roles, err := cloudpb.NewRoleServiceClient(p.client.Conn).ListRoles(ctx, &cloudpb.ListRolesRequest{OrganizationId: p.client.OrganizationID})
		if err != nil {
			return nil, fmt.Errorf("reading the app roles: %w", err)
		}
		p.roles = make(map[string]string)
		for _, r := range roles.GetRoles() {
			role, ok := strings.CutPrefix(r.GetName(), "app-")
			if ok && r.GetIsBuiltin() && r.GetKind() == cloudpb.RoleKind_ROLE_KIND_APP && slices.Contains(Roles(), role) {
				p.roles[role] = r.GetId()
			}
		}
	}
	return maps.Clone(p.roles), nil
}

// ResolveAccess checks every grant before creation. If needed, members is
// called once to map lower-case email addresses to organization user IDs.
// A failed resolution invalidates prior grants and blocks Create until fixed.
func (p *Creation) ResolveAccess(ctx context.Context, grants []Grant, members func(context.Context) (map[string]string, error)) error {
	p.bindings = nil
	p.unresolved = true
	if len(grants) > 0 && p.roles == nil {
		if _, err := p.RoleIDs(ctx); err != nil {
			return err
		}
	}
	var emails map[string]string
	for _, g := range grants {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := &cloudpb.CreateBindingRequest{
			OrganizationId: p.client.OrganizationID,
			ScopeType:      cloudpb.BindingScopeType_BINDING_SCOPE_TYPE_APP,
			ScopeRef:       p.id,
			Effect:         cloudpb.BindingEffect_BINDING_EFFECT_ALLOW,
			RoleId:         p.roles[g.Role],
		}
		if b.RoleId == "" {
			return fmt.Errorf("your organization has no App %s role", g.Role)
		}
		switch {
		case g.UserID != "":
			b.PrincipalType, b.PrincipalId = cloudpb.BindingPrincipalType_BINDING_PRINCIPAL_TYPE_USER, g.UserID
		case strings.Contains(g.Principal, "#"):
			b.PrincipalType, b.PrincipalId = cloudpb.BindingPrincipalType_BINDING_PRINCIPAL_TYPE_GROUP, g.Principal
		default:
			if emails == nil {
				if members == nil {
					return errors.New("missing organization member lookup")
				}
				var err error
				emails, err = members(ctx)
				if err != nil {
					return err
				}
			}
			b.PrincipalType, b.PrincipalId = cloudpb.BindingPrincipalType_BINDING_PRINCIPAL_TYPE_USER, emails[strings.ToLower(g.Principal)]
			if b.PrincipalId == "" {
				return fmt.Errorf("%s is not a member of your organization. Invite them first", g.Principal)
			}
		}
		p.bindings = append(p.bindings, b)
	}
	p.unresolved = false
	return nil
}

// CreateResult records acknowledged changes, including on error. Granted counts
// successful grants in request order. Notification permission denial is a
// warning and does not prevent granting access.
type CreateResult struct {
	Created              bool
	NotificationsEnabled bool
	NotificationsDenied  bool
	Granted              int
}

// Create commits the reviewed plan. On a partial failure, inspect the result
// before retrying. Previously granted bindings are not rolled back.
func (p *Creation) Create(ctx context.Context) (CreateResult, error) {
	var result CreateResult
	if p.id == "" || strings.TrimSpace(p.Name) == "" || p.unresolved {
		return result, errors.New("missing app ID, name or resolved access")
	}
	c := p.client
	req := &cloudpb.UpsertAppRequest{Id: p.id, OrganizationId: c.OrganizationID, Name: &p.Name, Details: &p.Details, LifecyclePolicy: p.Policy}
	if err := c.invoke(ctx, cloudpb.AppService_UpsertApp_FullMethodName, req, new(cloudpb.App)); err != nil {
		return result, err
	}
	result.Created = true
	if p.Notify {
		update := &cloudpb.UpdateAppRequest{
			Id: p.id, OrganizationId: c.OrganizationID, CanSendNotifications: proto.Bool(true),
		}
		err := c.invoke(ctx, cloudpb.AppService_UpdateApp_FullMethodName, update, new(cloudpb.App))
		switch {
		case status.Code(err) == codes.PermissionDenied:
			result.NotificationsDenied = true
		case err != nil:
			return result, err
		default:
			result.NotificationsEnabled = true
		}
	}
	for _, b := range p.bindings {
		if err := c.invoke(ctx, cloudpb.AccessService_CreateBinding_FullMethodName, b, new(cloudpb.Binding)); err != nil {
			return result, err
		}
		result.Granted++
	}
	return result, nil
}
