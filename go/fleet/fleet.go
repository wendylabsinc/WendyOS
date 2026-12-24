// Package fleet manages organization-scoped Cloud operations on caller-owned sessions.
package fleet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	invite "github.com/wendylabsinc/wendy/go/proto/gen/cloudinvitepb"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Client resolves a fresh, explicitly scoped session for each operation.
// Selecting a different organization must not change the active account.
type Client struct {
	Resolve func(account, organization string) (*Session, error)
}

// Session binds the selected tenant to authenticated reads, signed writes,
// inventory and target resolution. Only supply callbacks for the operations
// in use. WithCloud owns the connection lifetime.
type Session struct {
	Tenant, Dashboard string
	WithCloud         func(context.Context, func(context.Context, grpc.ClientConnInterface) error) error
	Invoke            func(context.Context, grpc.ClientConnInterface, string, proto.Message, proto.Message) error
	Organizations     func(context.Context) ([]*pb.Organization, error)
	Assets            func(context.Context, bool) ([]*pb.Asset, error)
	Selector          func(*pb.Asset) (string, error)
	IsLite            func(*pb.Asset) bool
}

func (client Client) session(account, org string) (*Session, error) {
	if client.Resolve == nil {
		return nil, errors.New("missing Cloud session resolver")
	}
	session, err := client.Resolve(account, org)
	if err != nil {
		return nil, err
	}
	if session == nil || (org != "" && session.Tenant != org) {
		return nil, errors.New("Cloud session belongs to a different organization")
	}
	return session, nil
}

func (client Client) Organizations(ctx context.Context, account string) ([]*pb.Organization, error) {
	a, e := client.session(account, "")
	if e != nil {
		return nil, e
	}
	if a.Organizations == nil {
		return nil, errors.New("missing organization reader")
	}
	orgs, err := a.Organizations(ctx)
	if err == nil && a.Tenant != "" {
		for i, o := range orgs {
			if o.Id == a.Tenant {
				orgs[0], orgs[i] = orgs[i], orgs[0]
				break
			}
		}
	}
	return orgs, err
}

type CloudMember struct {
	Member                    *pb.OrganizationMember
	Name, Email, ProfileError string
}
type Organization struct {
	Organization                                                                     *pb.Organization
	Members                                                                          []CloudMember
	Roles                                                                            []*pb.Role
	Devices                                                                          []*pb.Asset
	Access                                                                           []*pb.AccessEntry
	Invites                                                                          []*invite.OrganizationInvite
	Permissions                                                                      []string
	TeamError, RolesError, DevicesError, AccessError, InvitesError, PermissionsError string
}

func cloudError(e error) string {
	if e != nil {
		return e.Error()
	}
	return ""
}

func (client Client) OrganizationOverview(ctx context.Context, account, org string) (*Organization, error) {
	a, e := client.session(account, org)
	if e != nil {
		return nil, e
	}
	if a.WithCloud == nil || a.Assets == nil {
		return nil, errors.New("missing organization services")
	}
	result := &Organization{}
	e = a.WithCloud(ctx, func(ctx context.Context, c grpc.ClientConnInterface) error {
		var err error
		result.Organization, err = pb.NewOrganizationServiceClient(c).GetOrganization(ctx, &pb.GetOrganizationRequest{Id: org})
		if err != nil {
			return err
		}
		// Independent reads retain their errors: lacking permission is never an empty team.
		permissions, err := pb.NewRoleServiceClient(c).ListEffectivePermissions(ctx, &pb.ListEffectivePermissionsRequest{OrganizationId: org})
		result.PermissionsError = cloudError(err)
		if err == nil {
			for _, p := range permissions.GetPermissions() {
				result.Permissions = append(result.Permissions, p.GetPermission())
			}
		}
		roles, err := pb.NewRoleServiceClient(c).ListRoles(ctx, &pb.ListRolesRequest{OrganizationId: org})
		result.RolesError = cloudError(err)
		if err == nil {
			result.Roles = roles.GetRoles()
		}
		members, err := pb.NewOrganizationServiceClient(c).ListMembers(ctx, &pb.ListMembersRequest{OrganizationId: org})
		result.TeamError = cloudError(err)
		if err == nil {
			for _, m := range members.GetMembers() {
				pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				u, err := pb.NewUserServiceClient(c).GetUser(pctx, &pb.GetUserRequest{Id: m.GetUserId()})
				cancel()
				result.Members = append(result.Members, CloudMember{Member: m, Name: u.GetName(), Email: u.GetEmail(), ProfileError: cloudError(err)})
			}
		}
		entries, err := pb.NewDeviceAccessServiceClient(c).ListAccessEntries(ctx, &pb.ListAccessEntriesRequest{OrganizationId: org})
		result.AccessError = cloudError(err)
		if err == nil {
			result.Access = entries.GetEntries()
		}
		stream, err := invite.NewOrganizationInviteServiceClient(c).ListOrganizationInvites(ctx, &invite.ListOrganizationInvitesRequest{OrganizationId: org})
		if err == nil {
			for {
				i, e := stream.Recv()
				if e == io.EOF {
					break
				}
				if e != nil {
					err = e
					break
				}
				result.Invites = append(result.Invites, i)
			}
		}
		result.InvitesError = cloudError(err)
		return nil
	})
	if e != nil {
		return nil, e
	}
	result.Devices, e = a.Assets(ctx, false)
	result.DevicesError = cloudError(e)
	return result, nil
}

func (client Client) write(ctx context.Context, account, org string, call func(context.Context, grpc.ClientConnInterface, *Session) error) error {
	a, e := client.session(account, org)
	if e != nil {
		return e
	}
	if a.WithCloud == nil || a.Invoke == nil {
		return errors.New("missing Cloud writer")
	}
	return a.WithCloud(ctx, func(ctx context.Context, c grpc.ClientConnInterface) error { return call(ctx, c, a) })
}

func (client Client) AddMember(ctx context.Context, account, org, email, role string) error {
	parsed, e := mail.ParseAddress(email)
	if e != nil || parsed.Address != email {
		return errors.New("Enter a valid email address.")
	}
	return client.write(ctx, account, org, func(ctx context.Context, c grpc.ClientConnInterface, a *Session) error {
		m := &pb.EmailWithRole{Email: email}
		if role != "" {
			m.RoleId = &role
		}
		out := &pb.AddMembersByEmailsResponse{}
		if e := a.Invoke(ctx, c, pb.OrganizationService_AddMembersByEmails_FullMethodName, &pb.AddMembersByEmailsRequest{OrganizationId: org, Members: []*pb.EmailWithRole{m}}, out); e != nil {
			return e
		}
		if len(out.Results) != 1 || !out.Results[0].Success {
			if len(out.Results) > 0 {
				return errors.New(out.Results[0].Error)
			}
			return errors.New("Cloud did not confirm the new member.")
		}
		return nil
	})
}

func (client Client) SetMemberRole(ctx context.Context, account, org, user, role string) error {
	if user == "" || role == "" {
		return errors.New("Choose a teammate and role.")
	}
	return client.write(ctx, account, org, func(ctx context.Context, c grpc.ClientConnInterface, a *Session) error {
		return a.Invoke(ctx, c, pb.OrganizationService_UpdateMemberRole_FullMethodName, &pb.UpdateMemberRoleRequest{OrganizationId: org, UserId: user, RoleId: &role}, &pb.OrganizationMember{})
	})
}

func (client Client) RemoveMember(ctx context.Context, account, org, user string) error {
	if user == "" {
		return errors.New("Choose a teammate.")
	}
	return client.write(ctx, account, org, func(ctx context.Context, c grpc.ClientConnInterface, a *Session) error {
		return a.Invoke(ctx, c, pb.OrganizationService_RemoveMember_FullMethodName, &pb.RemoveMemberRequest{OrganizationId: org, UserId: user}, &pb.RemoveMemberResponse{})
	})
}

func (client Client) CreateInvite(ctx context.Context, account, org, role string, expires int64) (string, error) {
	if role != "" && role != "admin" && role != "member" && role != "viewer" {
		return "", errors.New("Choose an invitation role.")
	}
	if expires <= time.Now().Unix() {
		return "", errors.New("Choose a future expiration date.")
	}
	link := ""
	e := client.write(ctx, account, org, func(ctx context.Context, c grpc.ClientConnInterface, a *Session) error {
		base, e := url.Parse(a.Dashboard)
		if e != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") {
			return failure.Wrap(errors.New("This account has no Cloud dashboard address. Sign in again."), failure.AuthenticationRequired, failure.SignIn)
		}
		out := &invite.CreateOrganizationInviteResponse{}
		e = a.Invoke(ctx, c, invite.OrganizationInviteService_CreateOrganizationInvite_FullMethodName, &invite.CreateOrganizationInviteRequest{OrganizationId: org, Role: role, ExpiresAt: timestamppb.New(time.Unix(expires, 0))}, out)
		if e != nil {
			return e
		}
		if out.Token == "" {
			return errors.New("Cloud returned no invitation token.")
		}
		base.Path = strings.TrimRight(base.Path, "/") + "/invite/" + out.Token
		base.RawQuery = ""
		base.Fragment = ""
		link = base.String()
		return nil
	})
	return link, e
}

func (client Client) RevokeInvite(ctx context.Context, account, org, id string) error {
	if id == "" {
		return errors.New("Choose an invitation.")
	}
	a, err := client.session(account, org)
	if err != nil {
		return err
	}
	if a.WithCloud == nil {
		return errors.New("missing Cloud connection")
	}
	return a.WithCloud(ctx, func(ctx context.Context, c grpc.ClientConnInterface) error {
		_, e := invite.NewOrganizationInviteServiceClient(c).RevokeOrganizationInvite(ctx, &invite.RevokeOrganizationInviteRequest{OrganizationId: org, Id: id})
		return e
	})
}

func (client Client) CreateAccess(ctx context.Context, account, org, user, target string, effect pb.AccessEffect) error {
	if user == "" || (effect != pb.AccessEffect_ACCESS_EFFECT_ALLOW && effect != pb.AccessEffect_ACCESS_EFFECT_DENY) {
		return errors.New("Choose a teammate and access rule.")
	}
	kind := pb.AccessTargetType_ACCESS_TARGET_TYPE_DEVICE
	if target == "" {
		kind = pb.AccessTargetType_ACCESS_TARGET_TYPE_ALL
	}
	return client.write(ctx, account, org, func(ctx context.Context, c grpc.ClientConnInterface, a *Session) error {
		return a.Invoke(ctx, c, pb.DeviceAccessService_CreateAccessEntry_FullMethodName, &pb.CreateAccessEntryRequest{OrganizationId: org, PrincipalType: pb.AccessPrincipalType_ACCESS_PRINCIPAL_TYPE_USER, PrincipalId: user, TargetType: kind, TargetRef: target, Effect: effect}, &pb.AccessEntry{})
	})
}

func (client Client) DeleteAccess(ctx context.Context, account, org, id string) error {
	if id == "" {
		return fmt.Errorf("Choose an access rule.")
	}
	return client.write(ctx, account, org, func(ctx context.Context, c grpc.ClientConnInterface, a *Session) error {
		return a.Invoke(ctx, c, pb.DeviceAccessService_DeleteAccessEntry_FullMethodName, &pb.DeleteAccessEntryRequest{OrganizationId: org, EntryId: id}, &pb.DeleteAccessEntryResponse{})
	})
}

// Cloud expands a device filter to its site, tags and organization-wide rules.
// Do not try to derive those relationships from display names in the app.
func (client Client) DeviceAccess(ctx context.Context, account, org, device string) ([]*pb.AccessEntry, error) {
	if device == "" {
		return nil, errors.New("Choose a device.")
	}
	a, e := client.session(account, org)
	if e != nil {
		return nil, e
	}
	if a.WithCloud == nil {
		return nil, errors.New("missing Cloud reader")
	}
	var entries []*pb.AccessEntry
	e = a.WithCloud(ctx, func(ctx context.Context, c grpc.ClientConnInterface) error {
		result, e := pb.NewDeviceAccessServiceClient(c).ListAccessEntries(ctx, &pb.ListAccessEntriesRequest{OrganizationId: org, TargetType: pb.AccessTargetType_ACCESS_TARGET_TYPE_DEVICE, TargetRef: device})
		if e == nil {
			entries = result.GetEntries()
		}
		return e
	})
	return entries, e
}

type FleetDevice struct {
	ID, Name, Selector, SiteID, Site, Hardware, Address string
	Online, Lite                                        bool
	LastSeen                                            int64
}
type Fleet struct {
	Devices       []FleetDevice
	PresenceError string
}

// FleetReader exposes the existing authenticated reads to app backends.
// It uses one account session across both reads.
type FleetReader struct{ auth *Session }

func (client Client) NewFleetReader(account, org string) (*FleetReader, error) {
	if org == "" {
		return nil, errors.New("choose an organization")
	}
	auth, err := client.session(account, org)
	if err != nil {
		return nil, err
	}
	if auth.Assets == nil || auth.Selector == nil || auth.IsLite == nil {
		return nil, errors.New("missing inventory services")
	}
	return &FleetReader{auth: auth}, nil
}

func (r *FleetReader) Assets(ctx context.Context, onlineOnly bool) ([]*pb.Asset, error) {
	return r.auth.Assets(ctx, onlineOnly)
}

// FleetOverview retains its sequential lookup behavior.
func (client Client) FleetOverview(ctx context.Context, account, org string) (Fleet, error) {
	reader, err := client.NewFleetReader(account, org)
	if err != nil {
		return Fleet{}, err
	}
	assets, err := reader.Assets(ctx, false)
	if err != nil {
		return Fleet{}, err
	}
	online, presenceErr := reader.Assets(ctx, true)
	return reader.Overview(assets, online, presenceErr)
}

// Overview preserves selector validation and the existing partial-presence result.
func (r *FleetReader) Overview(assets, online []*pb.Asset, presenceErr error) (Fleet, error) {
	auth := r.auth
	present := make(map[string]bool, len(online))
	for _, a := range online {
		present[a.GetId()] = true
	}
	out := Fleet{PresenceError: cloudError(presenceErr)}
	for _, a := range assets {
		selector, err := auth.Selector(a)
		if err != nil {
			return Fleet{}, err
		}
		name := a.GetDisplayName()
		if name == "" {
			name = a.GetName()
		}
		item := FleetDevice{ID: a.GetId(), Name: name, Selector: selector, SiteID: a.GetSiteId(), Site: a.GetSite(), Hardware: a.GetDeviceType(), Address: a.GetIpAddress(), Online: present[a.GetId()], Lite: auth.IsLite(a)}
		if stamp := a.GetLastHeartbeat(); stamp != nil && stamp.IsValid() && stamp.AsTime().Before(time.Now().Add(time.Minute)) {
			item.LastSeen = stamp.GetSeconds()
		}
		out.Devices = append(out.Devices, item)
	}
	return out, nil
}

// Inbox reads the selected signed-in user's inbox. It never registers
// push tokens or changes notification/read state. Cloud derives the recipient.
func (client Client) Inbox(ctx context.Context, account string) ([]*pb.Notification, error) {
	auth, err := client.session(account, "")
	if err != nil {
		return nil, err
	}
	if auth.Tenant == "" {
		return nil, errors.New("Sign in to an organization first")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if auth.WithCloud == nil {
		return nil, errors.New("missing inbox reader")
	}
	var rows []*pb.Notification
	err = auth.WithCloud(ctx, func(ctx context.Context, conn grpc.ClientConnInterface) error {
		var e error
		rows, e = readInbox(ctx, conn, auth.Tenant)
		return e
	})
	return rows, err
}

func readInbox(ctx context.Context, conn grpc.ClientConnInterface, organization string) ([]*pb.Notification, error) {
	if organization == "" {
		return nil, errors.New("Missing inbox organization")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := int32(100)
	stream, err := pb.NewNotificationServiceClient(conn).ListNotifications(ctx, &pb.ListNotificationsRequest{OrganizationId: organization, Limit: &limit})
	if err != nil {
		return nil, err
	}
	rows := make([]*pb.Notification, 0)
	for {
		response, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
		n := response.GetNotification()
		if n == nil || n.GetDeletedAt() != nil {
			continue
		}
		if n.GetOrganizationId() != organization {
			return nil, errors.New("Notification returned for another organization")
		}
		rows = append(rows, n)
		if len(rows) >= int(limit) {
			return rows, nil
		}
	}
}
