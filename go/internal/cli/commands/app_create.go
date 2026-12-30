package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/wendylabsinc/wendy/go/appregistry"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"github.com/wendylabsinc/wendy/go/release"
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

func checkAppID(id string) error       { return release.CheckAppID(id) }
func validateNewAppID(id string) error { return release.ValidateNewAppID(id) }
func appIDFromName(name string) string { return release.AppIDFromName(name) }

// The picker starts with viewer. Cloud calls each built-in role app-<name>.
var appRoles = appregistry.Roles()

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

func appRegistryClient(conn grpc.ClientConnInterface, auth *config.AuthConfig, org string) appregistry.Client {
	return appregistry.Client{
		OrganizationID: org,
		Conn:           conn,
		Invoke: func(ctx context.Context, method string, req, resp proto.Message) error {
			return cloudrequest.Invoke(ctx, conn, auth, method, req, resp)
		},
		Sign: func(ctx context.Context, method string, req proto.Message) (*cloudpb.SignedRequest, error) {
			return cloudrequest.Sign(ctx, auth, method, req)
		},
	}
}

// createApp checks the id is free and every grant resolves, shows the
// answers, and after confirmation (or yes) creates the app, its notification
// choice and its bindings.
func createApp(ctx context.Context, out io.Writer, conn grpc.ClientConnInterface, auth *config.AuthConfig, a *appAnswers, yes bool) error {
	org, err := operatorOrg(auth)
	if err != nil {
		return err
	}
	plan, err := appRegistryClient(conn, auth, org).PrepareCreate(ctx, a.id)
	if errors.Is(err, appregistry.ErrIDTaken) {
		return usageErrorf("The app id %s is taken. Choose another one.", a.id)
	}
	if err != nil {
		return err
	}
	var roleIDs map[string]string
	if a.pickAccess || len(a.grants) > 0 {
		roleIDs, err = plan.RoleIDs(ctx)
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
	grants := make([]appregistry.Grant, len(a.grants))
	for i, g := range a.grants {
		grants[i] = appregistry.Grant{Principal: g.who, Role: g.role, UserID: g.userID}
	}
	if err := plan.ResolveAccess(ctx, grants, func(ctx context.Context) (map[string]string, error) {
		return memberEmails(ctx, conn, org)
	}); err != nil {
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

	plan.Name, plan.Details, plan.Notify, plan.Policy = a.name, a.details, a.notify, a.policy
	result, err := plan.Create(ctx)
	if result.NotificationsDenied {
		fmt.Fprintln(out, "Your organization role doesn't allow notifications. Ask an admin.")
	}
	if err != nil {
		switch {
		case !result.Created:
			return fmt.Errorf("creating %s: %w", a.id, err)
		case a.notify && !result.NotificationsEnabled && !result.NotificationsDenied:
			return fmt.Errorf("%s is created, but its notifications were not turned on: %w", a.id, err)
		default:
			return fmt.Errorf("%s is created, but %s was not given access: %w", a.id, a.grants[result.Granted].who, err)
		}
	}
	fmt.Fprintf(out, "%s is created. It has no release yet.\n", a.name)
	return nil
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
