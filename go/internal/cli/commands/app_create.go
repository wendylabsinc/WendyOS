package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// `wendy app create` asks the dashboard's questions, in its order and words.

// The questions and the session; tests replace them.
var (
	askText = func(prompt, hint, def string, validate tui.ValidateFunc) (string, error) {
		return tui.PromptTextWithDefault(prompt, hint, def, validate)
	}
	askConfirm    = func(question string) (bool, error) { return tui.ConfirmDefaultNo(question) }
	pickAppAccess = runAppAccessPicker
	pickAppAuth   = pickAuthEntry
	withAppCloud  = withCloud
)

const notifyHint = "This app may send notifications. People with access to this app can receive them."

// newAppIDPattern is the one app id rule: wendy init writes such ids and
// app create, publish and promote take only these. A device names a release
// image after its app id, and containerd image names are lowercase.
var newAppIDPattern = regexp.MustCompile(`^[a-z0-9.-]+$`)

func checkAppID(id string) error {
	if !newAppIDPattern.MatchString(id) || appconfig.ValidateAppID(id) != nil {
		return fmt.Errorf("app id %q is not allowed: use lowercase letters, digits, dots and hyphens, for example %q", id, appIDFromName(id))
	}
	return nil
}

// validateNewAppID is checkAppID with the fix for an id from wendy.json.
func validateNewAppID(id string) error {
	if err := checkAppID(id); err != nil {
		return fmt.Errorf("%w. Rename appId in wendy.json.", err)
	}
	return nil
}

// appIDFromName turns a directory or project name into an id that follows
// the rule: lowercase, any other character a hyphen.
func appIDFromName(name string) string {
	id := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(strings.TrimSpace(name)))
	if id = strings.Trim(id, ".-"); id == "" {
		return "app"
	}
	return id
}

// The picker starts with viewer. Cloud calls each built-in role app-<name>.
var appRoles = []string{"viewer", "operator", "developer", "owner"}

func appRoleLabel(role string) string { return "App " + role }

type appGrant struct {
	who, role string
	userID    string // set for a person selected from the directory
}

// parseGrant reads who=role. Who is a member's email or a realm group spelled
// <realm-issuer>#<group>, as bindings name it.
func parseGrant(s string) (appGrant, error) {
	i := strings.LastIndex(s, "=")
	if i < 0 {
		return appGrant{}, fmt.Errorf("%q: give who=role, for example ana@example.com=developer", s)
	}
	who, role := strings.TrimSpace(s[:i]), strings.ToLower(strings.TrimSpace(s[i+1:]))
	role = strings.TrimPrefix(role, "app ")
	if !slices.Contains(appRoles, role) {
		return appGrant{}, fmt.Errorf("%q: the role is one of owner, developer, operator, viewer", s)
	}
	if !strings.Contains(who, "@") && !strings.Contains(who, "#") {
		return appGrant{}, fmt.Errorf("%q: name a person by email, or a group as <realm-issuer>#<group>", s)
	}
	return appGrant{who: who, role: role}, nil
}

func parseGrants(list []string) ([]appGrant, error) {
	var out []appGrant
	for _, s := range list {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		g, err := parseGrant(s)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, nil
}

type appAnswers struct {
	name, id, details string
	notify            bool
	access            []string // who=role
	grants            []appGrant
	pickAccess        bool
	policy            *cloudpb.LifecyclePolicy // nil: not answered; empty: the organization default
}

// ask fills what the flags (given) did not, in a terminal; without one a
// missing required answer names its flag.
func (a *appAnswers) ask(given func(string) bool) error {
	terminal := isInteractiveTerminal()
	section := func(title string, flags ...string) {
		for _, f := range flags {
			if terminal && !given(f) {
				fmt.Fprintln(tui.PromptWriter(), "\n"+title)
				return
			}
		}
	}
	text := func(flag, what, prompt, hint string, v *string, required bool, check tui.ValidateFunc) error {
		switch {
		case given(flag):
			if check != nil {
				return markUsage(check(*v))
			}
			return nil
		case !terminal && required:
			return usageErrorf("No %s given. Add --%s <%s>, or run in a terminal to answer.", what, flag, strings.TrimPrefix(what, "app "))
		case !terminal:
			return nil
		}
		ans, err := askText(prompt, hint, *v, check)
		*v = ans
		return err
	}
	nonEmpty := func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New("a name is required")
		}
		return nil
	}

	section("What is the app called?", "name", "app")
	if err := text("name", "name", "Name", "Shown in lists and on devices.", &a.name, true, nonEmpty); err != nil {
		return err
	}
	if err := text("app", "app id", "App id", "Use the same id in your project's wendy.json. Lowercase letters, digits, dots and hyphens.", &a.id, true, validateNewAppID); err != nil {
		return err
	}

	section("What does the app do?", "details", "notifications")
	if err := text("details", "details", "What it does", "Optional.", &a.details, false, nil); err != nil {
		return err
	}
	if terminal && !given("notifications") {
		ok, err := askConfirm(notifyHint + " Allow?")
		if err != nil {
			return err
		}
		a.notify = ok
	}

	a.pickAccess = terminal && !given("access")
	var err error
	a.grants, err = parseGrants(a.access)
	return markUsage(err)
}

func newAppCreateCmd() *cobra.Command {
	var a appAnswers
	var notify, noNotify, yes bool
	var cloudGRPC string
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create an app in Wendy Cloud",
		Long: "Asks what the app is called, what it does, who has access to it and how long its releases\n" +
			"are kept, shows the answers and creates the app once you confirm. Each answer has a flag; with\n" +
			"all of them nothing is asked. Without a terminal and lifecycle flags, the app uses the\n" +
			"organization default.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if notify && noNotify {
				return usageErrorf("Give --notifications or --no-notifications, not both.")
			}
			a.notify = notify
			if cfg, err := appconfig.LoadFromFile("wendy.json"); err == nil && cfg.AppID != "" {
				if !cmd.Flags().Changed("app") {
					a.id = cfg.AppID
				}
				if !cmd.Flags().Changed("name") {
					a.name = cfg.AppID
				}
			}
			given := func(f string) bool {
				if f == "notifications" {
					return cmd.Flags().Changed(f) || cmd.Flags().Changed("no-notifications")
				}
				return cmd.Flags().Changed(f)
			}
			if err := a.ask(given); err != nil {
				return err
			}
			var err error
			if a.policy, err = policyFromFlags(cmd.Flags(), nil); err != nil {
				return err
			}
			if !yes && !isInteractiveTerminal() {
				return usageErrorf("Nothing is created without confirming. Add --yes, or run in a terminal to answer.")
			}
			auth, err := pickAppAuth(cloudGRPC)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			return withAppCloud(cmd.Context(), auth, func(ctx context.Context, conn grpc.ClientConnInterface) error {
				if err := createApp(ctx, out, conn, auth, &a, yes); err != nil {
					return err
				}
				fmt.Fprintf(out, "Publish its first release:\n  wendy app publish --app %s --tag 1.0.0\nRun this in the project folder. The tag is the version you want to give this release.\n", a.id)
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&a.name, "name", "", "Name, shown in lists and on devices (required)")
	cmd.Flags().StringVar(&a.id, "app", "", "App id, the appId in your project's wendy.json (required)")
	cmd.Flags().StringVar(&a.details, "details", "", "What the app does")
	cmd.Flags().BoolVar(&notify, "notifications", false, "The app may send notifications")
	cmd.Flags().BoolVar(&noNotify, "no-notifications", false, "The app sends no notifications (default)")
	cmd.Flags().StringArrayVar(&a.access, "access", nil, "Give access: <email or realm-issuer#group>=<owner|developer|operator|viewer> (repeatable)")
	bindPolicyFlags(cmd.Flags())
	cmd.Flags().BoolVar(&yes, "yes", false, "Create without asking to confirm")
	cmd.Flags().StringVar(&cloudGRPC, "cloud-grpc", "", "Cloud gRPC endpoint of the session to use")
	return cmd
}

func operatorOrg(auth *config.AuthConfig) (string, error) {
	if len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() == "" {
		return "", errors.New("this needs an operator session; run 'wendy auth login'")
	}
	return auth.Certificates[0].TenantUUID(), nil
}

// createApp checks the id is free and every grant resolves, shows the
// answers, and after confirmation (or yes) creates the app, its notification
// choice and its bindings.
func createApp(ctx context.Context, out io.Writer, conn grpc.ClientConnInterface, auth *config.AuthConfig, a *appAnswers, yes bool) error {
	org, err := operatorOrg(auth)
	if err != nil {
		return err
	}
	_, err = cloudpb.NewAppServiceClient(conn).GetApp(ctx, &cloudpb.GetAppRequest{Id: a.id, OrganizationId: org})
	switch status.Code(err) {
	case codes.NotFound:
	case codes.OK:
		return usageErrorf("The app id %s is taken. Choose another one.", a.id)
	default:
		return fmt.Errorf("checking app id %s: %w", a.id, err)
	}
	var roleIDs map[string]string
	if a.pickAccess || len(a.grants) > 0 {
		roleIDs, err = readAppRoleIDs(ctx, conn, org)
		if err != nil {
			if !a.pickAccess {
				return err
			}
			fmt.Fprintln(tui.PromptWriter(), tui.StripControl(err.Error()))
		}
	}
	if a.pickAccess {
		fmt.Fprintln(tui.PromptWriter(), "\nWho has access to this app?\nYou are its owner. Add the people and groups who work with it.")
		cert := auth.Certificates[0]
		principal := cert.PrincipalURI
		if principal == "" {
			principal = cert.CertificatePrincipal()
		}
		operator, _ := certs.ParsePrincipal(principal) // operatorOrg already validated the tenant.
		a.grants, err = pickAppAccess(ctx, conn, org, operator.EntityID, roleIDs)
		if err != nil {
			return err
		}
	}
	bindings, err := resolveGrants(ctx, conn, org, a.id, a.grants, roleIDs)
	if err != nil {
		return err
	}

	a.policy, err = createLifecyclePolicy(ctx, conn, org, a.policy)
	if err != nil {
		return err
	}

	notifications := "This app sends no notifications"
	if a.notify {
		notifications = notifyHint
	}
	access := []string{"You (App owner)"}
	for _, g := range a.grants {
		access = append(access, tui.StripControl(g.who)+" ("+appRoleLabel(g.role)+")")
	}
	fmt.Fprintf(out, "Review and create\n  Name: %s\n  App id: %s\n  What it does: %s\n  Notifications: %s\n  Access: %s\n  Lifecycle: %s\nNothing is created until you confirm.\n",
		a.name, a.id, a.details, notifications, strings.Join(access, ", "), policySummary(a.policy))
	if !yes {
		ok, err := askConfirm("Create app?")
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("nothing was created")
		}
	}

	upsert := &cloudpb.UpsertAppRequest{Id: a.id, OrganizationId: org, Name: &a.name, Details: &a.details, LifecyclePolicy: a.policy}
	if err := cloudrequest.Invoke(ctx, conn, auth, cloudpb.AppService_UpsertApp_FullMethodName, upsert, new(cloudpb.App)); err != nil {
		return fmt.Errorf("creating %s: %w", a.id, err)
	}
	if a.notify {
		err := cloudrequest.Invoke(ctx, conn, auth, cloudpb.AppService_UpdateApp_FullMethodName,
			&cloudpb.UpdateAppRequest{Id: a.id, OrganizationId: org, CanSendNotifications: proto.Bool(true)}, new(cloudpb.App))
		switch {
		case status.Code(err) == codes.PermissionDenied:
			fmt.Fprintln(out, "Your organization role doesn't allow notifications. Ask an admin.")
		case err != nil:
			return fmt.Errorf("%s is created, but its notifications were not turned on: %w", a.id, err)
		}
	}
	for i, b := range bindings {
		if err := cloudrequest.Invoke(ctx, conn, auth, cloudpb.AccessService_CreateBinding_FullMethodName, b, new(cloudpb.Binding)); err != nil {
			return fmt.Errorf("%s is created, but %s was not given access: %w", a.id, a.grants[i].who, err)
		}
	}
	fmt.Fprintf(out, "%s is created. It has no release yet.\n", a.name)
	return nil
}

func readAppRoleIDs(ctx context.Context, conn grpc.ClientConnInterface, org string) (map[string]string, error) {
	roles, err := cloudpb.NewRoleServiceClient(conn).ListRoles(ctx, &cloudpb.ListRolesRequest{OrganizationId: org})
	if err != nil {
		return nil, fmt.Errorf("reading the app roles: %w", err)
	}
	ids := make(map[string]string)
	for _, r := range roles.GetRoles() {
		role, ok := strings.CutPrefix(r.GetName(), "app-")
		if ok && r.GetIsBuiltin() && r.GetKind() == cloudpb.RoleKind_ROLE_KIND_APP && slices.Contains(appRoles, role) {
			ids[role] = r.GetId()
		}
	}
	return ids, nil
}

// resolveGrants turns each grant into an APP-scope binding: the built-in
// role by its Cloud name, a group as written, a person by their email among the
// organization's members.
func resolveGrants(ctx context.Context, conn grpc.ClientConnInterface, org, app string, grants []appGrant, roleIDs map[string]string) ([]*cloudpb.CreateBindingRequest, error) {
	var emails map[string]string // lower-case email -> user id, read once
	var out []*cloudpb.CreateBindingRequest
	for _, g := range grants {
		b := &cloudpb.CreateBindingRequest{OrganizationId: org, ScopeType: cloudpb.BindingScopeType_BINDING_SCOPE_TYPE_APP, ScopeRef: app, Effect: cloudpb.BindingEffect_BINDING_EFFECT_ALLOW}
		b.RoleId = roleIDs[g.role]
		if b.RoleId == "" {
			return nil, fmt.Errorf("your organization has no %s role", appRoleLabel(g.role))
		}
		if g.userID != "" {
			b.PrincipalType, b.PrincipalId = cloudpb.BindingPrincipalType_BINDING_PRINCIPAL_TYPE_USER, g.userID
		} else if strings.Contains(g.who, "#") {
			b.PrincipalType, b.PrincipalId = cloudpb.BindingPrincipalType_BINDING_PRINCIPAL_TYPE_GROUP, g.who
		} else {
			if emails == nil {
				var err error
				if emails, err = memberEmails(ctx, conn, org); err != nil {
					return nil, err
				}
			}
			b.PrincipalType, b.PrincipalId = cloudpb.BindingPrincipalType_BINDING_PRINCIPAL_TYPE_USER, emails[strings.ToLower(g.who)]
			if b.PrincipalId == "" {
				return nil, fmt.Errorf("%s is not a member of your organization. Invite them first", g.who)
			}
		}
		out = append(out, b)
	}
	return out, nil
}

// memberEmails resolves email addresses supplied through --access.
func memberEmails(ctx context.Context, conn grpc.ClientConnInterface, org string) (map[string]string, error) {
	people, err := appPeople(ctx, conn, org, "")
	if err != nil {
		return nil, err
	}
	emails := make(map[string]string, len(people))
	for _, person := range people {
		emails[strings.ToLower(person.who)] = person.id
	}
	return emails, nil
}
