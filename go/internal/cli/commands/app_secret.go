package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// App secrets (WDY-4691). The value is sealed on this machine by
// registrycrypto.SecretSession, the operation the dashboard runs as WASM, and
// never printed, logged, taken from a flag or read back. Cloud serves secrets
// itself, also when the registry service serves the releases.

// Limits of one deployment (DeviceAssignment.secrets).
const (
	maxDeploySecrets     = 64
	maxDeploySecretBytes = 64 << 10
	gcmTagSize           = 16
	// A terminal hands over at most one line of 1024 bytes on macOS and drops
	// the rest, so a longer value must be piped.
	maxTypedSecret = 1000
)

func newAppSecretCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secret",
		Short: "Set, share and list the secrets of an app",
	}
	var cloudGRPC string
	cmd.PersistentFlags().StringVar(&cloudGRPC, "cloud-grpc", "", "Cloud gRPC endpoint of the session to use")
	withOp := func(cmd *cobra.Command, run func(context.Context, *registryOp) error) error {
		auth, err := pickAuthEntry(cloudGRPC)
		if err != nil {
			return err
		}
		return withCloud(cmd.Context(), auth, func(ctx context.Context, conn grpc.ClientConnInterface) error {
			op, err := newRegistryOp(ctx, conn, auth)
			if err != nil {
				return err
			}
			return run(ctx, op)
		})
	}

	var s secretInput
	set := &cobra.Command{
		Use:   "set <app>/<NAME>",
		Short: "Set a new version of a secret",
		Long: "Asks for the value without showing it, or reads it from standard input, and encrypts it on\n" +
			"this computer. Deployments keep the version they have until you update them.",
		Example: "  wendy app secret set camera-gateway/DATABASE_PASSWORD\n" +
			"  wendy app secret set camera-gateway/TLS_KEY --yes < key.pem",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var err error
			if s.app, s.name, err = parseSecretName(args[0]); err != nil {
				return err
			}
			interactive := isInteractiveTerminal()
			if !interactive && !s.yes {
				return usageErrorf("Not confirmed. Add --yes to set it without a terminal.")
			}
			s.read = func() ([]byte, error) { return readSecretValue(cmd.InOrStdin(), cmd.OutOrStdout()) }
			return withOp(cmd, func(ctx context.Context, op *registryOp) error {
				return op.setSecret(ctx, s, cmd.OutOrStdout(), interactive)
			})
		},
	}
	set.Flags().StringArrayVar(&s.readers, "reader", nil, "Share only with this approved session, by key id (repeatable)")
	set.Flags().BoolVarP(&s.yes, "yes", "y", false, "Set it without asking; shares only with the --reader sessions")

	list := &cobra.Command{
		Use:   "list <app>",
		Short: "List an app's secrets, never their values",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withOp(cmd, func(ctx context.Context, op *registryOp) error {
				return op.listSecrets(ctx, args[0], cmd.OutOrStdout())
			})
		},
	}
	var readers []string
	share := &cobra.Command{
		Use:   "share <app>/<NAME>[@VERSION]",
		Short: "Give other approved sessions access to a secret that is already set",
		Long: "Asks which approved sessions get access and shares only this version, the current one by\n" +
			"default. The value does not change, and deployments keep the version they have.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var ref registrycrypto.SecretRef
			var err error
			name, version, pinned := args[0], "", false
			if i := strings.LastIndex(name, "/"); i >= 0 { // an app id may hold an @
				var secret string
				secret, version, pinned = strings.Cut(name[i+1:], "@")
				name = name[:i+1] + secret
			}
			if ref.AppID, ref.Name, err = parseSecretName(name); err != nil {
				return err
			}
			if pinned {
				if ref.Version, err = parseSecretVersion(version); err != nil {
					return err
				}
			}
			if !isInteractiveTerminal() {
				return usageErrorf("Share a secret in a terminal, so you can check who gets access.")
			}
			return withOp(cmd, func(ctx context.Context, op *registryOp) error {
				return op.shareSecret(ctx, ref, readers, cmd.OutOrStdout())
			})
		},
	}
	share.Flags().StringArrayVar(&readers, "reader", nil, "Share with this approved session, by key id (repeatable); asks about each one otherwise")
	cmd.AddCommand(set, share, list)
	return cmd
}

type secretInput struct {
	app, name string
	readers   []string
	yes       bool
	read      func() ([]byte, error)
}

// parseSecretName reads <app>/<NAME>. An app id is free text; a secret name
// has no slash.
func parseSecretName(arg string) (app, name string, err error) {
	i := strings.LastIndex(arg, "/")
	if i < 1 || i == len(arg)-1 {
		return "", "", usageErrorf("Name the secret as <app>/<NAME>, e.g. camera-gateway/DATABASE_PASSWORD.")
	}
	return arg[:i], arg[i+1:], checkSecretName(arg[i+1:])
}

func parseSecretVersion(s string) (int32, error) {
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil || n < 1 {
		return 0, usageErrorf("A secret version is a number from 1: NAME@<version>.")
	}
	return int32(n), nil
}

func checkSecretName(name string) error {
	if strings.Contains(name, "=") || appconfig.ValidateEnvEntries([]string{name + "="}) != nil || appconfig.IsAgentEnvName(name) {
		// The name is not repeated: it may be a value typed in the wrong place.
		return usageErrorf("That secret name is not allowed. Use letters, digits and underscores, not starting with a digit or with a name reserved for the device.")
	}
	return nil
}

// readSecretValue asks for the value without echo on a terminal, or reads
// standard input as it is, line endings included.
func readSecretValue(in io.Reader, out io.Writer) ([]byte, error) {
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		_, _ = fmt.Fprint(out, "Value (not shown): ")
		value, err := term.ReadPassword(int(f.Fd()))
		_, _ = fmt.Fprintln(out)
		if err != nil {
			return nil, fmt.Errorf("reading the value: %w", err)
		}
		if len(value) > maxTypedSecret {
			clear(value)
			return nil, usageErrorf("A typed value is at most %d bytes. Read a longer one from a file: wendy app secret set <app>/<NAME> --yes < <file>", maxTypedSecret)
		}
		if len(value) == 0 {
			return nil, usageErrorf("No value entered. Nothing was set.")
		}
		return value, nil
	}
	value, err := io.ReadAll(io.LimitReader(in, registrycrypto.MaxSecretValue+1))
	if err != nil {
		clear(value)
		return nil, fmt.Errorf("reading the value: %w", err)
	}
	if len(value) == 0 {
		return nil, usageErrorf("Standard input is empty. Nothing was set.")
	}
	return value, nil
}

// secretSession is this operator as the shared secret operation sees it. The
// audience is what cloudrequest signs with, never one Cloud names.
func (op *registryOp) secretSession() registrycrypto.SecretSession {
	return registrycrypto.SecretSession{OrganizationID: op.org, Principal: op.me, Audience: registrycrypto.BrokerAudience, Anchors: op.roots, Key: op.key}
}

// appSecrets lists appID's secrets at their current version, by name.
func (op *registryOp) appSecrets(ctx context.Context, appID string) (map[string]*cloudpb.SecretInfo, []string, error) {
	rows, err := pages(func(token string) ([]*cloudpb.SecretInfo, string, error) {
		page, err := cloudpb.NewArtifactRegistryServiceClient(op.conn).ListSecrets(ctx, &cloudpb.ListSecretsRequest{OrganizationId: op.org, AppId: appID, PageToken: token})
		return page.GetSecrets(), page.GetNextPageToken(), err
	})
	if err != nil {
		return nil, nil, fmt.Errorf("reading the secrets of %s: %w", appID, err)
	}
	byName, names := map[string]*cloudpb.SecretInfo{}, []string{}
	for _, s := range rows {
		if s.GetAppId() != appID {
			continue
		}
		byName[s.GetName()] = s
		names = append(names, s.GetName())
	}
	return byName, names, nil
}

func (op *registryOp) listSecrets(ctx context.Context, appID string, out io.Writer) error {
	secrets, names, err := op.appSecrets(ctx, appID)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		_, _ = fmt.Fprintf(out, "%s has no secrets. Set one with: wendy app secret set %s\n", appID, shellQuoteArg(appID+"/<NAME>"))
		return nil
	}
	people := op.people(ctx)
	for _, name := range names {
		s := secrets[name]
		_, _ = fmt.Fprintf(out, "%s  version %d, set by %s on %s\n", tui.StripControl(name), s.GetVersion(), people.name(s.GetSetBy()), day(s.GetSetAt().AsTime()))
	}
	return nil
}

// secretReaders returns Cloud's keys for appID with the other sessions a secret
// may be shared with: verified, approved and without a root conflict. This
// computer must be approved too; Create and Grant refuse otherwise, but here
// nobody has typed or confirmed anything yet.
func (op *registryOp) secretReaders(ctx context.Context, appID string, people memberNames, say func(string, ...any)) (*cloudpb.GetRecipientKeysResponse, []registrycrypto.Recipient, error) {
	resp, err := cloudpb.NewKeyDirectoryServiceClient(op.conn).GetRecipientKeys(ctx, &cloudpb.GetRecipientKeysRequest{OrganizationId: op.org, AppId: appID})
	if err != nil {
		return nil, nil, fmt.Errorf("reading who can read %s: %w", appID, err)
	}
	keys, conflicted := registrycrypto.VerifyRecipients(resp, op.roots, op.org)
	own := slices.IndexFunc(keys, func(k registrycrypto.Recipient) bool { return k.KeyID == op.keyID && k.Principal == op.me })
	switch {
	case own < 0:
		return nil, nil, fmt.Errorf("Cloud does not list this computer among those that can read %s. Check your access to the app, then run: wendy registry key show", appID)
	case conflicted[op.me]:
		return nil, nil, errors.New("your approved sessions do not agree on one first session. " + startOver)
	case !keys[own].Approved:
		return nil, nil, errors.New("this computer is not approved, so it cannot set or share secrets. Approve it first: wendy registry session approve")
	}
	var readers []registrycrypto.Recipient
	refused := map[string]bool{}
	for _, k := range keys {
		switch k.Status(conflicted) {
		case registrycrypto.StatusConflict:
			if !refused[k.Principal] {
				say("Cannot share with %s: their approved sessions do not agree on one first session. Tell an organization admin.", people.name(k.Principal))
			}
			refused[k.Principal] = true
		case registrycrypto.StatusApproved:
			if k.KeyID != op.keyID {
				readers = append(readers, k)
			}
		}
	}
	return resp, readers, nil
}

// namedReaders is the readers ids name, each of which must be one.
func namedReaders(readers []registrycrypto.Recipient, ids []string, appID string) ([]registrycrypto.Recipient, error) {
	for _, id := range ids {
		if !slices.ContainsFunc(readers, func(k registrycrypto.Recipient) bool { return k.KeyID == id }) {
			return nil, usageErrorf("--reader %s is not another approved session that can read %s.", id, appID)
		}
	}
	return slices.DeleteFunc(readers, func(k registrycrypto.Recipient) bool { return !slices.Contains(ids, k.KeyID) }), nil
}

func (m memberNames) reader(k registrycrypto.Recipient) string {
	return fmt.Sprintf("%s, %s, signed in %s, key %s", m.name(k.Principal), machineName(k), day(k.RegisteredAt), k.KeyID)
}

// reviewReaders shows each reader and points out a changed first session.
func (m memberNames) reviewReaders(readers []registrycrypto.Recipient, roots map[string]string, say func(string, ...any)) {
	for _, k := range readers {
		say("     Shared with %s", m.reader(k))
		if known := roots[k.Principal]; known != "" && known != k.RootKeyID {
			say("     Warning: the first approved session of %s changed since you last shared with them. That happens only when an admin removed and re-added them. Check with them before you go on.", m.name(k.Principal))
		}
	}
}

// rememberRoots records the first session of everyone just shared with.
func rememberRoots(roots map[string]string, readers []registrycrypto.Recipient, say func(string, ...any)) {
	for _, k := range readers {
		roots[k.Principal] = k.RootKeyID
	}
	if len(readers) == 0 {
		return
	}
	if err := saveSecretRoots(roots); err != nil {
		say("Could not remember who this was shared with, so a later change will not be pointed out: %v", err)
	}
}

// shareSecret gives sessions the person picks access to a version that
// exists (WDY-4375). The version and its value stay as they are; nothing is
// preselected and nothing is sent before the names are confirmed.
func (op *registryOp) shareSecret(ctx context.Context, ref registrycrypto.SecretRef, ids []string, out io.Writer) error {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	if ref.Version == 0 {
		secrets, _, err := op.appSecrets(ctx, ref.AppID)
		if err != nil {
			return err
		}
		if secrets[ref.Name] == nil {
			return usageErrorf("%s has no secret %s. See them with: wendy app secret list %s", ref.AppID, ref.Name, shellQuoteArg(ref.AppID))
		}
		ref.Version = secrets[ref.Name].GetVersion()
	}
	people := op.people(ctx)
	keys, readers, err := op.secretReaders(ctx, ref.AppID, people, say)
	if err != nil {
		return err
	}
	held, v, err := op.heldSecret(ctx, ref)
	if err != nil {
		return err
	}
	roots, err := loadSecretRoots()
	if err != nil {
		return err
	}
	say("Secret %s of %s, version %d, set by %s on %s.", ref.Name, ref.AppID, ref.Version, people.name(v.SetBy), day(v.SignedAt))
	switch {
	case len(readers) == 0:
		return fmt.Errorf("no other approved session can read %s", ref.AppID)
	case len(ids) > 0:
		if readers, err = namedReaders(readers, ids, ref.AppID); err != nil {
			return err
		}
	default:
		// ponytail: one question per session; a list to pick from when members have dozens
		var chosen []registrycrypto.Recipient
		for _, k := range readers {
			yes, err := askConfirm("Give access to " + people.reader(k) + "?")
			if err != nil {
				return err
			}
			if yes {
				chosen = append(chosen, k)
			}
		}
		if readers = chosen; len(readers) == 0 {
			return errors.New("nobody was chosen. Nothing was shared")
		}
	}
	people.reviewReaders(readers, roots, say)
	if err := confirmOrYes(false, true, "Share this version with exactly these sessions?", nil, errors.New("nothing was shared")); err != nil {
		return err
	}
	confirmed := make([]string, 0, len(readers))
	for _, k := range readers {
		confirmed = append(confirmed, k.KeyID)
	}
	grant, err := op.secretSession().Grant(held, keys, ref, confirmed)
	if err != nil {
		return err
	}
	// One request per reader: Cloud refuses a whole request when one of them
	// already holds a copy. Grant's wraps are in the order of its readers.
	var shared []registrycrypto.Recipient
	var errs []error
	for i, k := range grant.Readers {
		err := op.addSecretWraps(ctx, &cloudpb.AddWrapsRequest{OrganizationId: op.org, Wraps: grant.Wraps.GetWraps()[i : i+1]})
		switch {
		case status.Code(err) == codes.AlreadyExists:
			say("%s already has a copy. If it does not open there, set the secret again.", people.reader(k))
		case err != nil:
			errs = append(errs, fmt.Errorf("not shared with %s: %w", people.reader(k), err))
		default:
			shared = append(shared, k)
			say("Shared with %s.", people.reader(k))
		}
	}
	rememberRoots(roots, shared, say)
	return errors.Join(errs...)
}

// setSecret creates the next version of one secret: it reviews the approved
// sessions that will read it, then signs SetSecret and AddWraps.
func (op *registryOp) setSecret(ctx context.Context, in secretInput, out io.Writer, interactive bool) error {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	secrets, _, err := op.appSecrets(ctx, in.app)
	if err != nil {
		return err
	}
	current := secrets[in.name].GetVersion()
	ref := registrycrypto.SecretRef{AppID: in.app, Name: in.name, Version: current + 1}

	people := op.people(ctx)
	resp, readers, err := op.secretReaders(ctx, in.app, people, say)
	if err != nil {
		return err
	}
	if len(in.readers) > 0 || !interactive || in.yes {
		// Without a review only the sessions named are given the secret.
		if readers, err = namedReaders(readers, in.readers, in.app); err != nil {
			return err
		}
	}

	value, err := in.read()
	if err != nil {
		return err
	}
	defer clear(value)

	roots, err := loadSecretRoots()
	if err != nil {
		return err
	}
	say("Secret %s of %s, version %d.", in.name, in.app, ref.Version)
	if current > 0 {
		say("     Deployments stay at the version they have until you update them.")
	}
	say("     This computer can use it.")
	ids := make([]string, 0, len(readers))
	for _, k := range readers {
		ids = append(ids, k.KeyID)
	}
	people.reviewReaders(readers, roots, say)
	if len(readers) == 0 {
		say("     It is shared with no other session.")
	}
	if err := confirmOrYes(in.yes, interactive, "Set this secret?", usageErrorf("Not confirmed. Add --yes to set it without a terminal."), errors.New("nothing was set")); err != nil {
		return err
	}

	made, err := op.secretSession().Create(resp, ref, value, ids)
	if err != nil {
		return err
	}
	var set cloudpb.SetSecretResponse
	if err := cloudrequest.Invoke(ctx, op.conn, op.auth, cloudpb.ArtifactRegistryService_SetSecret_FullMethodName, made.Set, &set); err != nil {
		if status.Code(err) == codes.Aborted {
			return fmt.Errorf("someone else set %s in the meantime. Nothing was set; run the command again: %w", in.name, err)
		}
		return fmt.Errorf("setting %s: %w", in.name, err)
	}
	if err := op.addSecretWraps(ctx, made.Wraps); err != nil {
		return fmt.Errorf("version %d of %s was recorded, but its key was not stored, so nobody can use it. Set it again: %w", ref.Version, in.name, err)
	}
	if _, err := op.openSecret(ctx, ref); err != nil {
		return fmt.Errorf("version %d of %s was recorded but does not verify. Set it again: %w", ref.Version, in.name, err)
	}
	rememberRoots(roots, made.Readers, say)
	say("Set %s of %s, version %d.", in.name, in.app, ref.Version)
	return nil
}

// addSecretWraps stores the wraps of a version that already exists. The same
// request is accepted again, so a lost reply is retried.
func (op *registryOp) addSecretWraps(ctx context.Context, req *cloudpb.AddWrapsRequest) (err error) {
	for try := range 3 {
		if try > 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(secretRetryDelay):
			}
		}
		if err = cloudrequest.Invoke(ctx, op.conn, op.auth, cloudpb.ArtifactRegistryService_AddWraps_FullMethodName, req, new(cloudpb.AddWrapsResponse)); err == nil {
			return nil
		}
		if c := status.Code(err); c == codes.AlreadyExists || c == codes.PermissionDenied {
			return err
		}
	}
	return err
}

var secretRetryDelay = time.Second

// deploySecret is one verified secret version, held sealed: the signed value
// and this machine's own wrap of its key.
type deploySecret struct {
	registrycrypto.SecretRef
	setBy    string
	signedAt time.Time
	value    *cloudpb.SealedSecret // as signed
	held     registrycrypto.Wrap
	wrap     *cloudpb.KeyWrap
}

func (s deploySecret) scopeID() string {
	return s.AppID + "/" + s.Name + "/" + strconv.Itoa(int(s.Version))
}

// heldSecret reads one version with this computer's wraps and runs every check
// of SignedSecretVersion on it.
func (op *registryOp) heldSecret(ctx context.Context, ref registrycrypto.SecretRef) (*cloudpb.GetMyWrapsResponse, *registrycrypto.VerifiedSecret, error) {
	resp, err := cloudpb.NewArtifactRegistryServiceClient(op.conn).GetMyWraps(ctx, &cloudpb.GetMyWrapsRequest{
		OrganizationId: op.org, RecipientKeyId: op.keyID,
		Scope: &cloudpb.WrapScope{Scope: &cloudpb.WrapScope_SecretVersion{SecretVersion: deploySecret{SecretRef: ref}.scopeID()}},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("reading secret %s version %d: %w", ref.Name, ref.Version, err)
	}
	v, err := op.secretSession().Verify(resp, ref)
	if r, ok := errors.AsType[*registrycrypto.Refusal](err); ok && r.Code == registrycrypto.CodeNoWrap {
		return nil, nil, lockedSecret(resp.GetMissing(), ref)
	}
	return resp, v, err
}

// lockedSecret says why this session cannot open ref (WDY-4375). Cloud
// explains only an item the caller may read.
func lockedSecret(m *cloudpb.MissingAccess, ref registrycrypto.SecretRef) error {
	item := fmt.Sprintf("secret %s version %d", ref.Name, ref.Version)
	share := fmt.Sprintf("They run: wendy app secret share %s", shellQuoteArg(fmt.Sprintf("%s/%s@%d", ref.AppID, ref.Name, ref.Version)))
	switch {
	case m == nil:
		return fmt.Errorf("this computer cannot open %s of %s. Check the version and your access to the app", item, ref.AppID)
	case !m.GetSessionApproved():
		return fmt.Errorf("you cannot access %s because this session has not been approved from your trusted device. Approve it with: wendy registry session approve", item)
	case m.GetMemberSince() != nil && m.GetItemCreatedAt().AsTime().Before(m.GetMemberSince().AsTime()):
		return fmt.Errorf("%s has been created before you joined the organization and is encrypted. Ask someone else with access to it to unlock it for you. %s", item, share)
	default:
		return fmt.Errorf("%s is encrypted and has not been unlocked for you. Ask someone with access to it to unlock it for you. %s", item, share)
	}
}

// openSecret is heldSecret, keeping the signed value with a wrap this machine
// opens.
func (op *registryOp) openSecret(ctx context.Context, ref registrycrypto.SecretRef) (*deploySecret, error) {
	resp, v, err := op.heldSecret(ctx, ref)
	if err != nil {
		return nil, err
	}
	out := &deploySecret{SecretRef: ref}
	// Verify accepted exactly this payload and its key id.
	var set cloudpb.SetSecretRequest
	if err := proto.Unmarshal(resp.GetSecretVersions()[0].GetSetRequest().GetPayload(), &set); err != nil {
		return nil, err
	}
	out.setBy, out.signedAt, out.value = v.SetBy, v.SignedAt, set.GetValue()
	out.held = registrycrypto.Wrap{
		OrganizationID: op.org, Scope: registrycrypto.ScopeSecret, ScopeID: out.scopeID(), KeyID: v.KeyID,
		RecipientKind: registrycrypto.RecipientUser, Recipient: op.me, RecipientKeyID: op.keyID,
	}
	for _, w := range resp.GetWraps() {
		if w.GetRecipientKeyId() != op.keyID || w.GetScope().GetKeyId() != v.KeyID {
			continue
		}
		if key, err := out.held.Open(op.key, w.GetEnc(), w.GetCiphertext()); err == nil {
			clear(key)
			out.wrap = w
			return out, nil
		}
	}
	return nil, fmt.Errorf("this computer's key for secret %s version %d does not open", ref.Name, ref.Version)
}

// openSecrets verifies every secret of a deployment of appID with config,
// before anything is recorded, and refuses what a device would refuse.
func (op *registryOp) openSecrets(ctx context.Context, appID, config string, refs []*cloudpb.SecretRef) ([]deploySecret, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if len(refs) > maxDeploySecrets {
		return nil, usageErrorf("A deployment carries at most %d secrets.", maxDeploySecrets)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal([]byte(config), &settings); err != nil {
		return nil, fmt.Errorf("the configuration is not a JSON object: %w", err)
	}
	seen, total := map[string]bool{}, 0
	out := make([]deploySecret, 0, len(refs))
	for _, r := range refs {
		if _, both := settings[r.GetName()]; both {
			return nil, usageErrorf("%s is both a setting and a secret. Leave out one: --remove-config %s, or do not select the secret.", r.GetName(), r.GetName())
		}
		if seen[r.GetName()] {
			return nil, usageErrorf("The secret %s is selected twice.", r.GetName())
		}
		seen[r.GetName()] = true
		s, err := op.openSecret(ctx, registrycrypto.SecretRef{AppID: appID, Name: r.GetName(), Version: r.GetVersion()})
		if err != nil {
			return nil, err
		}
		if total += len(s.value.GetCiphertext()) - gcmTagSize; total > maxDeploySecretBytes {
			return nil, usageErrorf("The secrets of one deployment are at most 64 KiB together.")
		}
		out = append(out, *s)
	}
	return out, nil
}

// deviceSecrets is DeviceAssignment.secrets for one device: each signed value
// unchanged, its key wrapped to the device's verified key pub.
func (op *registryOp) deviceSecrets(secrets []deploySecret, device string, pub []byte) ([]*cloudpb.DeviceSecret, error) {
	var out []*cloudpb.DeviceSecret
	for _, s := range secrets {
		onward := s.held
		onward.RecipientKind, onward.Recipient, onward.RecipientKeyID = registrycrypto.RecipientDevice, device, registrycrypto.KeyID(pub)
		enc, ciphertext, err := registrycrypto.Rewrap(op.key, s.held, s.wrap.GetEnc(), s.wrap.GetCiphertext(), onward, pub)
		if err != nil {
			return nil, fmt.Errorf("secret %s version %d: %w", s.Name, s.Version, err)
		}
		out = append(out, &cloudpb.DeviceSecret{Value: s.value, DeviceWrap: &cloudpb.KeyWrap{
			Scope:         &cloudpb.WrapScope{Scope: &cloudpb.WrapScope_SecretVersion{SecretVersion: s.scopeID()}, KeyId: s.held.KeyID},
			RecipientKind: cloudpb.RecipientKind_RECIPIENT_KIND_DEVICE, Recipient: device, RecipientKeyId: onward.RecipientKeyID,
			Suite: cloudpb.KemSuite_KEM_SUITE_MLKEM768_X25519, Enc: enc, Ciphertext: ciphertext,
		}})
	}
	return out, nil
}

// checkSecretArgs refuses --secret arguments that are not NAME or
// NAME@VERSION, without repeating them: NAME=VALUE typed here holds a value.
func checkSecretArgs(args []string) error {
	seen := map[string]bool{}
	for _, arg := range args {
		name, version, pinned := strings.Cut(arg, "@")
		if checkSecretName(name) != nil {
			return usageErrorf("--secret takes a secret's NAME, or NAME@VERSION, never a value. Set values with wendy app secret set.")
		}
		if pinned {
			if _, err := parseSecretVersion(version); err != nil {
				return err
			}
		}
		if seen[name] {
			return usageErrorf("The secret %s is selected twice.", name)
		}
		seen[name] = true
	}
	return nil
}

// selectSecrets is current changed by --secret NAME or NAME@VERSION and
// --remove-secret NAME, sorted by name. NAME alone is its current version.
func (op *registryOp) selectSecrets(ctx context.Context, appID string, current []*cloudpb.SecretRef, add, remove []string) ([]*cloudpb.SecretRef, error) {
	want := map[string]int32{}
	for _, r := range current {
		want[r.GetName()] = r.GetVersion()
	}
	for _, name := range remove {
		if _, ok := want[name]; !ok {
			return nil, usageErrorf("--remove-secret: the deployment has no such secret.")
		}
		delete(want, name)
	}
	var known map[string]*cloudpb.SecretInfo
	if err := checkSecretArgs(add); err != nil {
		return nil, err
	}
	var err error
	for _, arg := range add {
		name, version, _ := strings.Cut(arg, "@") // checkSecretArgs passed
		if version != "" {
			if want[name], err = parseSecretVersion(version); err != nil {
				return nil, err
			}
			continue
		}
		if known == nil {
			if known, _, err = op.appSecrets(ctx, appID); err != nil {
				return nil, err
			}
		}
		if known[name] == nil {
			return nil, usageErrorf("%s has no secret %s. Set it first: wendy app secret set %s", appID, name, shellQuoteArg(appID+"/"+name))
		}
		want[name] = known[name].GetVersion()
	}
	out := make([]*cloudpb.SecretRef, 0, len(want))
	for name, version := range want {
		out = append(out, &cloudpb.SecretRef{Name: name, Version: version})
	}
	sortSecrets(out)
	return out, nil
}

// deploySecrets is what a new deployment of rel carries: the secrets asked for
// and the current version of each one rel requires.
func (op *registryOp) deploySecrets(ctx context.Context, rel *cloudpb.AppRelease, config string, asked []string) ([]deploySecret, error) {
	add := slices.Clone(asked)
	for _, name := range rel.GetRequiredSecretNames() {
		if !slices.ContainsFunc(asked, func(s string) bool { return s == name || strings.HasPrefix(s, name+"@") }) {
			add = append(add, name)
		}
	}
	if len(add) == 0 {
		return nil, nil
	}
	refs, err := op.selectSecrets(ctx, rel.GetAppId(), nil, add, nil)
	if err != nil {
		return nil, err
	}
	return op.openSecrets(ctx, rel.GetAppId(), config, refs)
}

// checkRequiredSecrets refuses a selection without a secret rel requires.
func checkRequiredSecrets(rel *cloudpb.AppRelease, refs []*cloudpb.SecretRef) error {
	for _, name := range rel.GetRequiredSecretNames() {
		if !slices.ContainsFunc(refs, func(r *cloudpb.SecretRef) bool { return r.GetName() == name }) {
			return usageErrorf("Release %s needs the secret %s. Add --secret %s.", rel.GetName(), name, name)
		}
	}
	return nil
}

func sortSecrets(refs []*cloudpb.SecretRef) {
	slices.SortFunc(refs, func(a, b *cloudpb.SecretRef) int { return strings.Compare(a.GetName(), b.GetName()) })
}

// sameSecrets reports whether a and b name the same versions, in any order.
func sameSecrets(a, b []*cloudpb.SecretRef) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	sortSecrets(a)
	sortSecrets(b)
	return slices.EqualFunc(a, b, func(x, y *cloudpb.SecretRef) bool {
		return x.GetName() == y.GetName() && x.GetVersion() == y.GetVersion()
	})
}

func secretRefs(secrets []deploySecret) []*cloudpb.SecretRef {
	var out []*cloudpb.SecretRef
	for _, s := range secrets {
		out = append(out, &cloudpb.SecretRef{Name: s.Name, Version: s.Version})
	}
	return out
}

func secretNames(refs []*cloudpb.SecretRef) string {
	if len(refs) == 0 {
		return "none"
	}
	var out []string
	for _, r := range refs {
		out = append(out, fmt.Sprintf("%s version %d", tui.StripControl(r.GetName()), r.GetVersion()))
	}
	return strings.Join(out, ", ")
}

// reviewSecrets shows each version with its verified setter.
func (op *registryOp) reviewSecrets(ctx context.Context, secrets []deploySecret, say func(string, ...any)) {
	if len(secrets) == 0 {
		return
	}
	people := op.people(ctx)
	for _, s := range secrets {
		say("     Secret %s version %d, set by %s on %s", s.Name, s.Version, people.name(s.setBy), day(s.signedAt))
	}
}

// memberNames maps a wendy-auth subject to how the member is shown.
type memberNames map[string]string

// people names the organization's members. The names come from Cloud and are
// for display; the key ids and principals beside them are what is verified.
func (op *registryOp) people(ctx context.Context) memberNames {
	out := memberNames{}
	resp, err := cloudpb.NewOrganizationServiceClient(op.conn).ListMembers(ctx, &cloudpb.ListMembersRequest{OrganizationId: op.org})
	if err != nil {
		return out // the review shows the verified identity instead
	}
	for _, m := range resp.GetMembers() {
		if m.GetSubject() == "" {
			continue
		}
		if who := m.GetEmail(); who != "" {
			out[m.GetSubject()] = tui.StripControl(who)
		} else if who := m.GetName(); who != "" {
			out[m.GetSubject()] = tui.StripControl(who)
		}
	}
	return out
}

func (m memberNames) name(principal string) string {
	id, err := certs.ParsePrincipal(principal)
	if err != nil {
		return tui.StripControl(principal)
	}
	if who := m[id.EntityID]; who != "" {
		return who
	}
	return tui.StripControl(id.EntityID)
}

func machineName(k registrycrypto.Recipient) string {
	if k.MachineName == "" {
		return "unnamed session"
	}
	return tui.StripControl(k.MachineName)
}

func day(t time.Time) string { return t.Local().Format("2 Jan 2006") }

// The first approved session of every member a secret was shared with, by
// principal (registry.proto RecipientKey): a later change is pointed out in
// the review. Key ids are public.

func secretRootsPath() (string, error) {
	dir, err := config.ConfigDir()
	return filepath.Join(dir, "session-roots.json"), err
}

func loadSecretRoots() (map[string]string, error) {
	path, err := secretRootsPath()
	if err != nil {
		return nil, err
	}
	roots := map[string]string{}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return roots, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &roots)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the sessions you shared with (%s): %w", path, err)
	}
	return roots, nil
}

func saveSecretRoots(roots map[string]string) error {
	path, err := secretRootsPath()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(roots)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, raw, 0o600)
}
