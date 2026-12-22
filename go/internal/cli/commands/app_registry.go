package commands

import (
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wendylabsinc/wendy/go/internal/shared/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/cli/swifttoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// The encrypted registry, operator side (T12, registry.proto). Publish
// encrypts an OCI image under a fresh content key and uploads only
// ciphertext; the content key reaches this machine and the custodian as
// release-scope wraps. A deployment seals the content key under its own
// deployment key, wrapped to this machine and the custodian, and each target
// device gets one operator-signed DeviceAssignment carrying its own wrap.
// Device keys are trusted only after their signed registration verifies up
// to a CA of this operator's own pki-core chain; cloud is a courier.

const putBlobChunk = 1 << 20

func newAppPublishCmd() *cobra.Command {
	var p publishArgs
	cmd := &cobra.Command{
		Use:   "publish",
		Short: "Publish an encrypted release of this project's app to the Wendy Cloud registry",
		Long: "Builds the project's container image (or takes --oci-layout), encrypts every blob on this\n" +
			"machine and uploads only ciphertext as a new release tagged --tag. The release key is\n" +
			"wrapped to this machine's registry key and to the Wendy custodian key. An app that does\n" +
			"not exist yet is created first.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := publishProject(cmd, p)
			return err
		},
	}
	p.bind(cmd)
	cmd.Flags().StringVar(&p.appID, "app", "", "App id (default: appId in wendy.json, which it must match)")
	cmd.Flags().StringVar(&p.layoutDir, "oci-layout", "", "Publish this OCI image layout directory instead of building")
	cmd.Flags().StringVar(&p.dockerfile, "dockerfile", "", "Dockerfile, Containerfile or Stagefile to build (default: detected)")
	cmd.Flags().StringVar(&p.product, "product", "", "Swift executable product to publish from Package.swift")
	cmd.Flags().StringVar(&p.gpuArch, "gpu-arch", "", "GPU architecture for a Stagefile CUDA stage")
	return cmd
}

// publishArgs are publish's answers. lastRun publishes the image the last
// wendy run of this app built for platform (its OCI layout cache) instead.
type publishArgs struct {
	tag, appID, layoutDir, platform, dockerfile, cloudGRPC string
	product, gpuArch                                       string
	untagged, lastRun                                      bool
}

// bind adds the flags publish shares with promote.
func (p *publishArgs) bind(cmd *cobra.Command) {
	cmd.Flags().StringVar(&p.tag, "tag", "", "Release tag, the version you give this release, e.g. 1.0.0")
	cmd.Flags().BoolVar(&p.untagged, "untagged", false, "Name the release <git branch>@<manifest digest> instead of a tag")
	cmd.Flags().StringVar(&p.platform, "platform", "linux/arm64", "Image platform to build or pick from the layout")
	cmd.Flags().StringVar(&p.cloudGRPC, "cloud-grpc", "", "Cloud gRPC endpoint of the session to use")
}

// publishedRelease is what publishProject created.
type publishedRelease struct{ app, id, name, digest string }

func publishProject(cmd *cobra.Command, p publishArgs) (*publishedRelease, error) {
	if p.tag != "" && p.untagged {
		return nil, usageErrorf("Give --tag or --untagged, not both.")
	}
	raw, err := os.ReadFile("wendy.json")
	if err != nil {
		return nil, fmt.Errorf("reading wendy.json: %w", err)
	}
	appCfg, def, err := appDefinition(raw, p.appID)
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if p.lastRun {
		// The layout wendy run builds into and chunk-pushes from
		// (deployByChunkDiff), held so no run rebuilds it while it uploads.
		cache, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}
		p.layoutDir = chunkLayoutDir(cache, appCfg.AppID, p.platform)
		unlock, err := lockOCILayoutDir(cmd.Context(), p.layoutDir)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if _, err := os.Stat(filepath.Join(p.layoutDir, "index.json")); err != nil {
			return nil, usageErrorf("Nothing to promote: run the app with wendy run first, or publish it with wendy app publish.")
		}
	}
	var branch string
	switch {
	case p.untagged:
		if branch, err = gitBranch(cwd); err != nil {
			return nil, err
		}
	case p.tag == "" && !isInteractiveTerminal():
		return nil, usageErrorf("No tag given. Add --tag <version>, or run in a terminal to answer.")
	case p.tag == "":
		if p.tag, err = askText("Tag", "The version you want to give this release, for example 1.0.0.", "", func(s string) error { return validateReleaseTag(s) }); err != nil {
			return nil, err
		}
	}
	defaults := releaseDefaults(appCfg)
	auth, err := pickAppAuth(p.cloudGRPC)
	if err != nil {
		return nil, err
	}
	if err := withAppCloud(cmd.Context(), auth, func(ctx context.Context, conn grpc.ClientConnInterface) error {
		return ensureApp(ctx, cmd.OutOrStdout(), conn, auth, appCfg.AppID)
	}); err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp("", "wendy-publish-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	if p.layoutDir == "" {
		p.layoutDir = filepath.Join(work, "oci")
		if err := buildPublishImage(cmd, cwd, work, appCfg, p); err != nil {
			return nil, err
		}
	}
	img, err := ociLayoutManifestForPlatform(p.layoutDir, p.platform)
	if err != nil {
		return nil, err
	}
	if p.lastRun {
		// What the last run built, to match against what the device runs.
		digest, err := img.Digest()
		if err != nil {
			return nil, err
		}
		built := "at an unknown time"
		if fi, err := os.Stat(filepath.Join(p.layoutDir, "index.json")); err == nil {
			built = fi.ModTime().Format("2006-01-02 15:04:05")
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Promoting the image wendy run last built for %s: %s, built %s.\n", p.platform, digest, built)
	}
	if img, err = withAppDefinition(img, def); err != nil {
		return nil, err
	}
	if p.untagged {
		digest, err := img.Digest()
		if err != nil {
			return nil, err
		}
		p.tag = branch + "@" + digest.String()
	}
	var out *publishedRelease
	err = withAppCloud(cmd.Context(), auth, func(ctx context.Context, conn grpc.ClientConnInterface) error {
		op, err := newRegistryOp(ctx, conn, auth)
		if err != nil {
			return err
		}
		releaseID, err := createAppRelease(ctx, conn, auth, op.org, appCfg.AppID, p.tag, defaults, appCfg.RequiredEnv)
		if err != nil {
			return err
		}
		manifest, err := op.publish(ctx, releaseID, img, work)
		if err != nil {
			return fmt.Errorf("release %s was created but not published: %w", releaseID, err)
		}
		cliLogln("Published release %s of %s: %s = %s", releaseID, appCfg.AppID, p.tag, manifest.GetManifestDigest())
		out = &publishedRelease{app: appCfg.AppID, id: releaseID, name: p.tag, digest: manifest.GetManifestDigest()}
		return nil
	})
	return out, err
}

// A container build file takes precedence over a bare Swift package, as in wendy run.
func buildPublishImage(cmd *cobra.Command, dir, work string, cfg *appconfig.AppConfig, p publishArgs) error {
	file, err := resolveDockerfile(dir, p.dockerfile, false, p.gpuArch, frameworkStagefileOptions(cfg.Frameworks)...)
	if err != nil {
		return err
	}
	ctx, stdout, stderr := cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr()
	if file == "" {
		if _, err := os.Stat(filepath.Join(dir, "Package.swift")); err != nil {
			if !os.IsNotExist(err) {
				return err
			}
			return usageErrorf("No container build file or Package.swift found. Specify --dockerfile or --oci-layout.")
		}
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			return usageErrorf("Building a Swift package for publish requires macOS or Linux. Use --dockerfile or --oci-layout on %s.", runtime.GOOS)
		}
		if p.platform != "linux/arm64" && p.platform != "linux/amd64" && p.platform != "linux/arm64/v8" {
			return usageErrorf("Unsupported Swift target %q. Use --platform linux/arm64 or linux/amd64.", p.platform)
		}
		if err := swifttoolchain.EnsureSwiftVersion(ctx, stdout, stderr); err != nil {
			return err
		}
		product, err := swifttoolchain.FindSwiftProductWithOptions(dir, p.product, isInteractiveTerminal())
		if err != nil {
			return err
		}
		_, arch := parseOCIPlatform(p.platform)
		imageDir := filepath.Join(work, "swift-image")
		if err := prepareSwiftImageContext(ctx, dir, imageDir, product, arch, "release", filepath.Join(work, "swift-build"), stdout, stderr); err != nil {
			return err
		}
		dir, file = imageDir, "Dockerfile"
	} else if p.product != "" {
		return usageErrorf("--product applies only when building from Package.swift.")
	}
	return buildImageToOCILayoutDir(ctx, dir, file, p.platform, nil, "", p.layoutDir, stdout, stderr)
}

// releaseDefaults is the default configuration a release of cfg carries:
// wendy.json's env.
func releaseDefaults(cfg *appconfig.AppConfig) string {
	if cfg.Env == nil {
		return "{}"
	}
	b, _ := json.Marshal(cfg.Env)
	return string(b)
}

// appConfigLabel carries the release's app definition to the device
// (agent services.AppConfigLabel), at most maxAppDefinition bytes.
const (
	appConfigLabel   = "sh.wendy/app-config"
	maxAppDefinition = 64 << 10
)

// appDefinition is wendy.json as a release carries it: compact JSON holding
// only the fields AppConfig knows. What the device would refuse is refused
// here, in its words, before anything is built or uploaded.
func appDefinition(raw []byte, app string) (*appconfig.AppConfig, []byte, error) {
	cfg, err := appconfig.LoadFromBytes(raw)
	if err != nil {
		return nil, nil, err
	}
	if app != "" && app != cfg.AppID {
		return nil, nil, usageErrorf("--app must match appId in wendy.json (%s).", cfg.AppID)
	}
	if len(cfg.Services) > 0 || cfg.ServiceName != "" {
		return nil, nil, errors.New("apps with several services cannot be deployed yet; deploy each service as its own app")
	}
	if err := validateNewAppID(cfg.AppID); err != nil {
		return nil, nil, err
	}
	if err := appconfig.ValidateRequiredEnv(cfg.RequiredEnv, cfg.Env); err != nil {
		return nil, nil, fmt.Errorf("wendy.json: %w", err)
	}
	def, err := json.Marshal(cfg)
	if err != nil {
		return nil, nil, err
	}
	if warnings := append(appconfig.ValidateJSON(raw), appconfig.ValidateJSON(def)...); len(warnings) > 0 {
		return nil, nil, fmt.Errorf("%s. A device refuses an app with warnings; fix wendy.json first", strings.Join(warnings, "; "))
	}
	if len(def) > maxAppDefinition {
		return nil, nil, fmt.Errorf("wendy.json is %d bytes as published, over the %d a device accepts", len(def), maxAppDefinition)
	}
	return cfg, def, nil
}

// withAppDefinition labels img's config with def; the manifest digest the
// operator signs covers it.
func withAppDefinition(img v1.Image, def []byte) (v1.Image, error) {
	cf, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	cfg := cf.Config
	cfg.Labels = maps.Clone(cfg.Labels)
	if cfg.Labels == nil {
		cfg.Labels = map[string]string{}
	}
	cfg.Labels[appConfigLabel] = string(def)
	return mutate.Config(img, cfg)
}

// gitBranch is the branch checked out in dir.
func gitBranch(dir string) (string, error) {
	out, err := exec.Command("git", "-C", dir, "branch", "--show-current").Output()
	if branch := strings.TrimSpace(string(out)); err == nil && branch != "" {
		return branch, nil
	}
	return "", usageErrorf("--untagged names the release after the current git branch, and this folder has none checked out.")
}

// ensureApp creates appID first, asking the create questions, when Cloud
// does not have it.
func ensureApp(ctx context.Context, out io.Writer, conn grpc.ClientConnInterface, auth *config.AuthConfig, appID string) error {
	org, err := operatorOrg(auth)
	if err != nil {
		return err
	}
	_, err = cloudpb.NewAppServiceClient(conn).GetApp(ctx, &cloudpb.GetAppRequest{Id: appID, OrganizationId: org})
	if status.Code(err) != codes.NotFound {
		if err != nil {
			return fmt.Errorf("reading app %s: %w", appID, err)
		}
		return nil
	}
	if !isInteractiveTerminal() {
		return fmt.Errorf("%s doesn't exist yet. Run wendy app create --app %s first, or run this in a terminal.", appID, appID)
	}
	a := &appAnswers{id: appID, name: appID}
	if err := a.ask(func(f string) bool { return f == "app" }); err != nil {
		return err
	}
	return createApp(ctx, out, conn, auth, a, false)
}

func newAppRotateCmd() *cobra.Command {
	var devices []string
	var cloudGRPC, deployment string
	cmd := &cobra.Command{
		Use:   "rotate",
		Short: "Replace a deployment's key and re-assign the named devices",
		Long: "Seals the release key under a new deployment key and re-assigns each --device at it.\n" +
			"Name every device that should keep the deployment: devices not named stay on the old key.\n" +
			"Only the deployment's creator can rotate (Cloud accepts its custodian wrap from them only).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !canonicalUUID(deployment) {
				return usageErrorf("--deployment must be a deployment id (lower-case UUID)")
			}
			if len(devices) == 0 {
				return usageErrorf("name each target device with --device <uuid>")
			}
			for _, d := range devices {
				if !canonicalUUID(d) {
					return usageErrorf("--device must be a device UUID (lower-case), got %q", d)
				}
			}
			appCfg, err := appconfig.LoadFromFile("wendy.json")
			if err != nil {
				return err
			}
			auth, err := pickAuthEntry(cloudGRPC)
			if err != nil {
				return err
			}
			return withCloud(cmd.Context(), auth, func(ctx context.Context, conn grpc.ClientConnInterface) error {
				op, err := newRegistryOp(ctx, conn, auth)
				if err != nil {
					return err
				}
				return op.rotate(ctx, deployment, appCfg.AppID, devices)
			})
		},
	}
	cmd.Flags().StringArrayVar(&devices, "device", nil, "Target device UUID (repeatable)")
	cmd.Flags().StringVar(&cloudGRPC, "cloud-grpc", "", "Cloud gRPC endpoint of the session to use")
	cmd.Flags().StringVar(&deployment, "deployment", "", "Deployment id (required)")
	return cmd
}

// sentStatement is an assignment Cloud accepted: its postbox entry, 0 while
// Cloud holds it, and its signed correlation id.
type sentStatement struct {
	entry         int64
	correlationID string
}

// registryOp is one operator session's view of the registry.
type registryOp struct {
	conn        grpc.ClientConnInterface // cloud
	reg         grpc.ClientConnInterface // the registry: ArtifactRegistryService
	auth        *config.AuthConfig
	org, me     string
	key         hpke.PrivateKey
	keyID       string
	roots       []*x509.Certificate
	custodian   []byte
	custodianID string
	sent        map[string]sentStatement // device URI -> the statement this run signed for it
}

// newRegistryOp loads this machine's registry key (registering it when Cloud
// has not acknowledged it), the custodian pin and the CAs device keys are
// verified against.
func newRegistryOp(ctx context.Context, conn grpc.ClientConnInterface, auth *config.AuthConfig) (*registryOp, error) {
	if len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() == "" {
		return nil, errors.New("the registry needs an operator session; run 'wendy auth login'")
	}
	custodian, custodianID, err := registrycrypto.CustodianKey(auth.CloudGRPC)
	if errors.Is(err, registrycrypto.ErrNoCustodian) {
		return nil, fmt.Errorf("this version of wendy cannot use the app registry on %s; update wendy and try again", auth.CloudGRPC)
	}
	if err != nil {
		return nil, err
	}
	roots, err := sessionCAs(auth.Certificates[0].PemCertificateChain)
	if err != nil {
		return nil, err
	}
	key, err := sessionRegistryKey(auth)
	if err != nil {
		return nil, err
	}
	keyID := registrycrypto.KeyID(key.PublicKey().Bytes())
	if auth.RegistryKeyID != keyID {
		if err := bindRegistryKey(ctx, conn, auth, key); err != nil {
			return nil, err
		}
		if err := persistRegistryKey(auth); err != nil {
			return nil, err
		}
	}
	reg, err := dialRegistry(auth)
	if err != nil {
		return nil, err
	}
	return &registryOp{
		conn: conn, reg: reg, auth: auth, org: auth.Certificates[0].TenantUUID(), me: auth.Certificates[0].PrincipalURI,
		key: key, keyID: keyID, roots: roots, custodian: custodian, custodianID: custodianID,
	}, nil
}

// dialRegistry connects to the registry with the operator's certificate,
// chain and key in the TLS handshake (operator mTLS), like cloud.
// ponytail: the connection lives until the CLI exits; close it if a long-lived
// caller appears.
var dialRegistry = func(auth *config.AuthConfig) (grpc.ClientConnInterface, error) {
	addr, err := cloudrelay.RegistryEndpoint(auth.CloudGRPC, os.Getenv("WENDY_REGISTRY"))
	if err != nil {
		return nil, err
	}
	var cert *config.CertificateInfo
	if len(auth.Certificates) > 0 {
		cert = &auth.Certificates[0]
	}
	creds, err := clouddefaults.CloudTransportCredentials(addr, cert)
	if err != nil {
		return nil, err
	}
	// The DPoP proof names the registry (htu), but the token comes from the
	// session itself: a refresh saves the session, never this copy.
	htu := *auth
	htu.CloudGRPC = addr
	opts := append([]grpc.DialOption{grpc.WithTransportCredentials(creds)}, cloudrequest.DPoPDialOptions(&htu, cliDPoPTokenProvider(auth))...)
	conn, err := grpc.NewClient(addr, opts...)
	if err != nil {
		return nil, fmt.Errorf("connecting to the registry: %w", err)
	}
	return conn, nil
}

// sessionCAs are the CA certificates of the operator's own chain, which
// pki-core issued at sign-in: the anchors a served key registration must
// chain to. Cloud never supplies them.
func sessionCAs(chainPEM string) ([]*x509.Certificate, error) {
	chain, err := certs.ParseCertsFromPEM([]byte(chainPEM))
	if err != nil {
		chain = nil
	}
	var cas []*x509.Certificate
	for _, c := range chain {
		if c.BasicConstraintsValid && c.IsCA {
			cas = append(cas, c)
		}
	}
	if len(cas) == 0 {
		return nil, errors.New("the operator session has no CA chain to verify device keys against; run 'wendy auth login'")
	}
	return cas, nil
}

// verified returns the registered public key of principal from keys, verified
// against the session's CAs, and refuses a principal with none or several.
func (op *registryOp) verified(keys []*cloudpb.RecipientKey, principal string) ([]byte, error) {
	var found [][]byte
	registered := false
	for _, k := range keys {
		if k.GetPrincipal() != principal {
			continue
		}
		registered = true
		for _, root := range op.roots {
			pub, err := registrycrypto.VerifyRegistration(k.GetRegistration(), k.GetChainDer(), root, principal, op.org)
			if err == nil {
				if !slices.ContainsFunc(found, func(f []byte) bool { return string(f) == string(pub) }) {
					found = append(found, pub)
				}
				break
			}
		}
	}
	switch len(found) {
	case 0:
		if !registered {
			return nil, errNoRegisteredKey
		}
		return nil, errors.New("could not verify the registry key against the organization certificate chain")
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("found %d verified registry keys and cannot tell which one is in use", len(found))
}

// recipientKeyBatch is how many principals one GetRecipientKeys call asks
// for. Cloud takes at most 500, and the reply must fit gRPC's 4 MiB receive
// limit. A real ML-DSA-65 device key is about 27.7 kB (a 16.5 kB signed
// registration and two 5.5 kB CA certificates), so one call broke at about
// 150 devices. The largest key the CLI accepts is about 50 kB (the 32 KiB
// registration cap and two ML-DSA-87 CAs): 64 of those are 3.2 MB.
const recipientKeyBatch = 64

var errNoRegisteredKey = errors.New("no registry key registered")

type deviceRecipients struct {
	verified map[string][]byte
	blocked  map[string]error
}

func (r deviceRecipients) problems() error {
	var errs []error
	for _, uri := range slices.Sorted(maps.Keys(r.blocked)) {
		errs = append(errs, r.blocked[uri])
	}
	return errors.Join(errs...)
}

// A directory failure affects the lookup as a whole. A missing or invalid
// registration blocks only that device's assignment.
func (op *registryOp) deviceKeys(ctx context.Context, devices []string, assets []*cloudpb.Asset) (deviceRecipients, error) {
	principals := make([]string, len(devices))
	for i, d := range devices {
		principals[i] = certs.DeviceSPIFFEURI(op.org, d)
	}
	var served []*cloudpb.RecipientKey
	for batch := range slices.Chunk(principals, recipientKeyBatch) {
		resp, err := cloudpb.NewKeyDirectoryServiceClient(op.conn).GetRecipientKeys(ctx, &cloudpb.GetRecipientKeysRequest{OrganizationId: op.org, Principals: batch})
		if err != nil {
			return deviceRecipients{}, fmt.Errorf("fetching device keys: %w", err)
		}
		served = append(served, resp.GetKeys()...)
	}
	keys := deviceRecipients{verified: map[string][]byte{}, blocked: map[string]error{}}
	for i, uri := range principals {
		pub, err := op.verified(served, uri)
		if err == nil {
			keys.verified[uri] = pub
			continue
		}
		name := deviceNames(assets, []string{devices[i]})
		if errors.Is(err, errNoRegisteredKey) {
			selector := cloudDeviceSelector{Endpoint: op.auth.CloudGRPC, TenantUUID: op.org, AssetUUID: devices[i]}
			keys.blocked[uri] = fmt.Errorf("Cloud has no registry key for %s. Check that the device is connected to Cloud. If its agent is out of date, run wendy device update --device %s", name, selector)
		} else {
			keys.blocked[uri] = fmt.Errorf("%s: %w. Check the device's registry key registration", name, err)
		}
	}
	return keys, nil
}

// wrap seals key (named keyID) for one recipient public key in scope.
func (op *registryOp) wrap(scope byte, scopeID, keyID string, key []byte, kind cloudpb.RecipientKind, recipient string, pub []byte) (*cloudpb.KeyWrap, error) {
	w := registrycrypto.Wrap{
		OrganizationID: op.org, Scope: scope, ScopeID: scopeID, KeyID: keyID,
		RecipientKind: byte(kind), Recipient: recipient, RecipientKeyID: registrycrypto.KeyID(pub),
	}
	enc, ciphertext, err := w.Seal(pub, key)
	if err != nil {
		return nil, err
	}
	ws := &cloudpb.WrapScope{KeyId: keyID}
	if scope == registrycrypto.ScopeDeployment {
		ws.Scope = &cloudpb.WrapScope_DeploymentId{DeploymentId: scopeID}
	} else {
		ws.Scope = &cloudpb.WrapScope_AppReleaseId{AppReleaseId: scopeID}
	}
	return &cloudpb.KeyWrap{
		Scope: ws, RecipientKind: kind, Recipient: recipient, RecipientKeyId: w.RecipientKeyID,
		Suite: cloudpb.KemSuite_KEM_SUITE_MLKEM768_X25519, Enc: enc, Ciphertext: ciphertext,
	}, nil
}

// ownWraps wraps key to this machine and to the custodian.
func (op *registryOp) ownWraps(scope byte, scopeID string, key []byte) ([]*cloudpb.KeyWrap, error) {
	keyID := registrycrypto.KeyID(key)
	mine, err := op.wrap(scope, scopeID, keyID, key, cloudpb.RecipientKind_RECIPIENT_KIND_USER, op.me, op.key.PublicKey().Bytes())
	if err != nil {
		return nil, err
	}
	custodian, err := op.wrap(scope, scopeID, keyID, key, cloudpb.RecipientKind_RECIPIENT_KIND_CUSTODIAN, "", op.custodian)
	if err != nil {
		return nil, err
	}
	return []*cloudpb.KeyWrap{mine, custodian}, nil
}

func (op *registryOp) addWraps(ctx context.Context, wraps []*cloudpb.KeyWrap, sealed []*cloudpb.SealedContentKey) error {
	var resp cloudpb.AddWrapsResponse
	err := cloudrequest.Invoke(ctx, op.reg, op.auth, cloudpb.ArtifactRegistryService_AddWraps_FullMethodName,
		&cloudpb.AddWrapsRequest{OrganizationId: op.org, Wraps: wraps, SealedContentKeys: sealed}, &resp)
	if err != nil {
		return fmt.Errorf("adding key wraps: %w", err)
	}
	return nil
}

// imageBlob is one OCI blob: the descriptor digest and its plaintext.
type imageBlob struct {
	digest string
	open   func() (io.ReadCloser, error)
}

// imageBlobs lists the config and layer blobs of img, each digest once (one
// content key gives equal plaintexts equal ciphertexts, which the registry
// refuses twice in one artifact).
func imageBlobs(img v1.Image) ([]imageBlob, error) {
	configName, err := img.ConfigName()
	if err != nil {
		return nil, err
	}
	rawConfig, err := img.RawConfigFile()
	if err != nil {
		return nil, err
	}
	blobs := []imageBlob{{configName.String(), func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(rawConfig)), nil }}}
	layers, err := img.Layers()
	if err != nil {
		return nil, err
	}
	for _, l := range layers {
		d, err := l.Digest()
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(blobs, func(b imageBlob) bool { return b.digest == d.String() }) {
			blobs = append(blobs, imageBlob{d.String(), l.Compressed})
		}
	}
	return blobs, nil
}

// publish encrypts img into work, opens the artifact for releaseID, uploads
// the ciphertext Cloud is missing and wraps the content key to this machine,
// the custodian and every auto-grant key that verifies.
func (op *registryOp) publish(ctx context.Context, releaseID string, img v1.Image, work string) (*cloudpb.ArtifactManifest, error) {
	rawManifest, err := img.RawManifest()
	if err != nil {
		return nil, err
	}
	blobs, err := imageBlobs(img)
	if err != nil {
		return nil, err
	}
	contentKey := registrycrypto.NewKey()
	defer clear(contentKey)
	sum := sha256.Sum256(rawManifest)
	manifest := &cloudpb.ArtifactManifest{
		ManifestDigest: "sha256:" + hex.EncodeToString(sum[:]), OciManifest: rawManifest, Kind: cloudpb.ReleaseType_CONTAINER,
		ContentKeyId: registrycrypto.KeyID(contentKey), Aead: cloudpb.AeadSuite_AEAD_SUITE_AES_256_GCM_CHUNKED,
		// Always 64 KiB: the manifest digest does not cover chunk_size, so the
		// agent refuses chunks below 4 KiB (T14) and nothing here varies it.
		ChunkSize: registrycrypto.DefaultChunkSize,
	}
	files := map[string]string{} // ciphertext digest -> encrypted file
	for i, b := range blobs {
		path := filepath.Join(work, fmt.Sprintf("blob-%d", i))
		enc, err := encryptBlobFile(path, b, contentKey)
		if err != nil {
			return nil, fmt.Errorf("encrypting %s: %w", b.digest, err)
		}
		files[enc.CiphertextDigest] = path
		manifest.Blobs = append(manifest.Blobs, &cloudpb.EncryptedBlob{
			PlaintextDigest: enc.PlaintextDigest, CiphertextDigest: enc.CiphertextDigest,
			PlaintextSize: enc.PlaintextSize, CiphertextSize: enc.CiphertextSize,
		})
	}

	var resp cloudpb.PublishArtifactResponse
	if err := cloudrequest.Invoke(ctx, op.reg, op.auth, cloudpb.ArtifactRegistryService_PublishArtifact_FullMethodName,
		&cloudpb.PublishArtifactRequest{OrganizationId: op.org, AppReleaseId: releaseID, Manifest: manifest}, &resp); err != nil {
		return nil, fmt.Errorf("publishing the artifact: %w", err)
	}
	for _, digest := range resp.GetMissingCiphertextDigests() {
		i := slices.IndexFunc(manifest.Blobs, func(b *cloudpb.EncryptedBlob) bool { return b.CiphertextDigest == digest })
		if i < 0 {
			return nil, fmt.Errorf("Cloud asked for blob %s, which is not in this artifact", digest)
		}
		if err := op.putBlob(ctx, resp.GetUploadId(), manifest.Blobs[i], files[digest]); err != nil {
			return nil, err
		}
	}

	wraps, err := op.ownWraps(registrycrypto.ScopeRelease, releaseID, contentKey)
	if err != nil {
		return nil, err
	}
	granted := map[string]bool{op.keyID: true}
	for _, k := range resp.GetAutoGrantKeys() {
		pub, err := op.verified([]*cloudpb.RecipientKey{k}, k.GetPrincipal())
		if err != nil {
			cliLogln("Not granting %s: %v", k.GetPrincipal(), err)
			continue
		}
		if granted[registrycrypto.KeyID(pub)] {
			continue
		}
		granted[registrycrypto.KeyID(pub)] = true
		w, err := op.wrap(registrycrypto.ScopeRelease, releaseID, manifest.ContentKeyId, contentKey, cloudpb.RecipientKind_RECIPIENT_KIND_USER, k.GetPrincipal(), pub)
		if err != nil {
			return nil, err
		}
		wraps = append(wraps, w)
	}
	if err := op.addWraps(ctx, wraps, nil); err != nil {
		return nil, err
	}
	return manifest, nil
}

// encryptBlobFile writes b's ciphertext to path.
func encryptBlobFile(path string, b imageBlob, contentKey []byte) (registrycrypto.Blob, error) {
	src, err := b.open()
	if err != nil {
		return registrycrypto.Blob{}, err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return registrycrypto.Blob{}, err
	}
	enc, err := registrycrypto.EncryptBlob(dst, src, contentKey, b.digest, registrycrypto.DefaultChunkSize)
	if closeErr := dst.Close(); err == nil {
		err = closeErr
	}
	return enc, err
}

// putBlob streams one encrypted blob under the upload.
func (op *registryOp) putBlob(ctx context.Context, uploadID string, blob *cloudpb.EncryptedBlob, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	stream, err := cloudpb.NewArtifactRegistryServiceClient(op.reg).PutBlob(ctx)
	if err != nil {
		return fmt.Errorf("uploading %s: %w", blob.CiphertextDigest, err)
	}
	err = stream.Send(&cloudpb.PutBlobRequest{Part: &cloudpb.PutBlobRequest_Header{Header: &cloudpb.PutBlobHeader{
		UploadId: uploadID, CiphertextDigest: blob.CiphertextDigest, CiphertextSize: blob.CiphertextSize,
	}}})
	buf := make([]byte, putBlobChunk)
	for err == nil {
		var n int
		n, err = f.Read(buf)
		if n > 0 {
			if sendErr := stream.Send(&cloudpb.PutBlobRequest{Part: &cloudpb.PutBlobRequest_Data{Data: buf[:n]}}); sendErr != nil {
				err = sendErr
			}
		}
	}
	if err != io.EOF {
		// A failed Send is explained by the stream's status.
		if _, recvErr := stream.CloseAndRecv(); recvErr != nil {
			err = recvErr
		}
		return fmt.Errorf("uploading %s: %w", blob.CiphertextDigest, err)
	}
	resp, err := stream.CloseAndRecv()
	if err != nil {
		return fmt.Errorf("uploading %s: %w", blob.CiphertextDigest, err)
	}
	if resp.GetCiphertextDigest() != blob.CiphertextDigest {
		return fmt.Errorf("Cloud stored %q for blob %s", resp.GetCiphertextDigest(), blob.CiphertextDigest)
	}
	return nil
}

// artifact is the release's manifest, checked against its own digest (the
// one thing a served manifest can be checked against here) and, when set,
// against the digest the operator expects.
func (op *registryOp) artifact(ctx context.Context, releaseID, want string) (*cloudpb.ArtifactManifest, error) {
	resp, err := cloudpb.NewArtifactRegistryServiceClient(op.reg).GetArtifact(ctx, &cloudpb.GetArtifactRequest{OrganizationId: op.org, AppReleaseId: releaseID})
	if err != nil {
		return nil, fmt.Errorf("reading release %s: %w", releaseID, err)
	}
	m := resp.GetManifest()
	sum := sha256.Sum256(m.GetOciManifest())
	if m.GetManifestDigest() != "sha256:"+hex.EncodeToString(sum[:]) {
		return nil, fmt.Errorf("release %s: the served manifest does not match its digest", releaseID)
	}
	if want != "" && m.GetManifestDigest() != want {
		return nil, fmt.Errorf("release %s is %s, not %s", releaseID, m.GetManifestDigest(), want)
	}
	return m, nil
}

// openRelease checks the manifest and opens the release key for deployment.
func (op *registryOp) openRelease(ctx context.Context, id, digest string) (*cloudpb.ArtifactManifest, []byte, error) {
	m, err := op.artifact(ctx, id, digest)
	if err != nil {
		return nil, nil, err
	}
	key, err := op.contentKey(ctx, id, m)
	return m, key, err
}

// contentKey opens this machine's release-scope wrap of the content key.
func (op *registryOp) contentKey(ctx context.Context, releaseID string, m *cloudpb.ArtifactManifest) ([]byte, error) {
	resp, err := cloudpb.NewArtifactRegistryServiceClient(op.reg).GetMyWraps(ctx, &cloudpb.GetMyWrapsRequest{
		OrganizationId: op.org, Scope: &cloudpb.WrapScope{Scope: &cloudpb.WrapScope_AppReleaseId{AppReleaseId: releaseID}, KeyId: m.GetContentKeyId()},
	})
	if err != nil {
		return nil, fmt.Errorf("reading this machine's wraps of release %s: %w", releaseID, err)
	}
	for _, w := range resp.GetWraps() {
		if w.GetRecipientKeyId() != op.keyID {
			continue
		}
		return op.open(w, registrycrypto.ScopeRelease, releaseID)
	}
	return nil, errors.New("this computer does not have the key to open this release. Deploy from the computer or browser that published it.\nTo deploy from here, run wendy app publish in the app's project directory and choose a new tag.")
}

func (op *registryOp) open(w *cloudpb.KeyWrap, scope byte, scopeID string) ([]byte, error) {
	return registrycrypto.Wrap{
		OrganizationID: op.org, Scope: scope, ScopeID: scopeID, KeyID: w.GetScope().GetKeyId(),
		RecipientKind: byte(cloudpb.RecipientKind_RECIPIENT_KIND_USER), Recipient: op.me, RecipientKeyID: op.keyID,
	}.Open(op.key, w.GetEnc(), w.GetCiphertext())
}

// keyedDeployment is a deployment and its deployment key.
type keyedDeployment struct {
	deployment     *cloudpb.Deployment
	manifestDigest string
	key            []byte
	sealed         *cloudpb.SealedContentKey
	validity       time.Duration  // the keep-trying time the operator was shown; 0 = the stated default
	secrets        []deploySecret // the revision's secrets, verified
}

// newDeploymentKey seals the content key under a fresh deployment key and
// wraps that key to this machine and the custodian.
func (op *registryOp) newDeploymentKey(ctx context.Context, d *cloudpb.Deployment, m *cloudpb.ArtifactManifest, contentKey []byte) (*keyedDeployment, error) {
	key := registrycrypto.NewKey()
	sk := registrycrypto.SealedKey{
		OrganizationID: op.org, DeploymentID: d.GetId(), ManifestDigest: m.GetManifestDigest(),
		ContentKeyID: m.GetContentKeyId(), DeploymentKeyID: registrycrypto.KeyID(key),
	}
	nonce, ciphertext, err := sk.Seal(key, contentKey)
	if err != nil {
		return nil, err
	}
	sealed := &cloudpb.SealedContentKey{
		DeploymentId: d.GetId(), ManifestDigest: sk.ManifestDigest, ContentKeyId: sk.ContentKeyID,
		DeploymentKeyId: sk.DeploymentKeyID, Nonce: nonce, Ciphertext: ciphertext,
	}
	wraps, err := op.ownWraps(registrycrypto.ScopeDeployment, d.GetId(), key)
	if err != nil {
		return nil, err
	}
	if err := op.addWraps(ctx, wraps, []*cloudpb.SealedContentKey{sealed}); err != nil {
		return nil, err
	}
	return &keyedDeployment{deployment: d, manifestDigest: m.GetManifestDigest(), key: key, sealed: sealed}, nil
}

// deployPlan is a deploy as the operator confirmed it.
type deployPlan struct {
	appID, releaseID, name, config, note string
	desired                              cloudpb.Running
	validity                             time.Duration
	deviceIDs, tags, siteIDs             []string          // the selection as given
	devices                              []string          // every device it resolved to, as shown
	moves                                map[string]string // device UUID -> the deployment it moves out of
	secrets                              []deploySecret
}

// deploy creates the deployment at revision 1 and signs each device's
// statement.
func (op *registryOp) deploy(ctx context.Context, p deployPlan, m *cloudpb.ArtifactManifest, contentKey []byte, keys deviceRecipients) (*cloudpb.Deployment, error) {
	moves := map[string]string{}
	for dev, from := range p.moves {
		moves[certs.DeviceSPIFFEURI(op.org, dev)] = from
	}
	resp := new(cloudpb.DeploymentChangeResponse)
	if err := cloudrequest.Invoke(ctx, op.conn, op.auth, cloudpb.DeploymentService_CreateDeploymentV2_FullMethodName, &cloudpb.CreateDeploymentRequest{
		OrganizationId: op.org, AppReleaseId: p.releaseID, Running: p.desired, TargetDeviceIds: p.deviceIDs, TargetTags: p.tags, TargetSiteIds: p.siteIDs,
		Name: p.name, ConfigJson: p.config, Note: p.note, MoveDevices: len(moves) > 0, Validity: durationpb.New(p.validity),
		Secrets: secretRefs(p.secrets),
	}, resp); err != nil {
		return nil, fmt.Errorf("creating the deployment: %w", err)
	}
	d := resp.GetDeployment()
	if !canonicalUUID(d.GetId()) || d.GetAppReleaseId() != p.releaseID || d.GetAppId() != p.appID || d.GetName() != p.name || d.GetRevision() != 1 ||
		d.GetConfigJson() != p.config || d.GetDesiredState() != p.desired || !sameSecrets(d.GetSecrets(), secretRefs(p.secrets)) {
		return nil, fmt.Errorf("Cloud created a deployment that differs from the one asked for (%s, revision %d); nothing was sent to devices", d.GetId(), d.GetRevision())
	}
	kd, err := op.newDeploymentKey(ctx, d, m, contentKey)
	if err != nil {
		return d, fmt.Errorf("deployment %s: %w", d.GetId(), err)
	}
	kd.validity, kd.secrets = p.validity, p.secrets
	must := uris(op.org, p.devices)
	return d, op.signPending(ctx, confirmed{d: d, kd: kd, appID: p.appID, revision: 1, assign: keys, moves: moves, must: must}, resp.GetToSign(), resp.GetNextPageToken())
}

// releases lists appID's releases, newest first.
func (op *registryOp) releases(ctx context.Context, appID string) ([]*cloudpb.AppRelease, error) {
	out, err := streamAll(func(offset int32) (grpc.ServerStreamingClient[cloudpb.ListAppReleasesResponse], error) {
		return cloudpb.NewDeploymentServiceClient(op.conn).ListAppReleases(ctx, &cloudpb.ListAppReleasesRequest{OrganizationId: op.org, AppId: appID, Offset: offset})
	}, func(page *cloudpb.ListAppReleasesResponse) ([]*cloudpb.AppRelease, int32) {
		var rels []*cloudpb.AppRelease
		for _, r := range page.GetAppReleases() {
			if r.GetAppId() == appID {
				rels = append(rels, r)
			}
		}
		return rels, page.GetTotal()
	})
	if err != nil {
		return nil, fmt.Errorf("reading the releases of %s: %w", appID, err)
	}
	slices.SortStableFunc(out, func(a, b *cloudpb.AppRelease) int {
		return b.GetCreatedAt().AsTime().Compare(a.GetCreatedAt().AsTime())
	})
	return out, nil
}

// current is a deployment with this machine's newest deployment key sealed
// for the release the deployment uses now. With repair (resume and a
// configuration-only update), a missing key is made now: a change recorded
// in Cloud whose key upload failed left it out, and Cloud takes a key only
// for the deployment's current release. Without (rotate), a newest key
// sealed for another release refuses: Cloud's unsigned release is not
// trusted to name what gets signed.
func (op *registryOp) current(ctx context.Context, deploymentID string, repair bool) (*keyedDeployment, error) {
	d, err := cloudpb.NewDeploymentServiceClient(op.conn).GetDeployment(ctx, &cloudpb.GetDeploymentRequest{Id: deploymentID})
	if err != nil {
		return nil, fmt.Errorf("reading deployment %s: %w", deploymentID, err)
	}
	// The digest signed must be the manifest of the release the deployment
	// uses now, not only what a key was sealed for.
	m, err := op.artifact(ctx, d.GetAppReleaseId(), "")
	if err != nil {
		return nil, fmt.Errorf("deployment %s: %w", deploymentID, err)
	}
	resp, err := cloudpb.NewArtifactRegistryServiceClient(op.reg).GetMyWraps(ctx, &cloudpb.GetMyWrapsRequest{
		OrganizationId: op.org, Scope: &cloudpb.WrapScope{Scope: &cloudpb.WrapScope_DeploymentId{DeploymentId: deploymentID}},
	})
	if err != nil {
		return nil, fmt.Errorf("reading this machine's wraps of deployment %s: %w", deploymentID, err)
	}
	wraps := resp.GetWraps()
	for i := len(wraps) - 1; i >= 0; i-- { // newest last
		w := wraps[i]
		j := slices.IndexFunc(resp.GetSealedContentKeys(), func(s *cloudpb.SealedContentKey) bool { return s.GetDeploymentKeyId() == w.GetScope().GetKeyId() })
		if w.GetRecipientKeyId() != op.keyID || j < 0 {
			continue
		}
		if resp.GetSealedContentKeys()[j].GetManifestDigest() != m.GetManifestDigest() {
			if repair {
				continue
			}
			return nil, fmt.Errorf("deployment %s: its key does not match release %s, so nothing was signed. Make the key for its release with: wendy app deployment resume %s/%s", deploymentID, d.GetAppReleaseId(), d.GetAppId(), d.GetName())
		}
		key, err := op.open(w, registrycrypto.ScopeDeployment, deploymentID)
		if err != nil {
			return nil, fmt.Errorf("deployment %s: %w", deploymentID, err)
		}
		// Open the sealed key so the digest signed into assignments is the
		// one it is bound to, not just what Cloud lists beside it.
		sealed := resp.GetSealedContentKeys()[j]
		contentKey, err := registrycrypto.SealedKey{
			OrganizationID: op.org, DeploymentID: deploymentID, ManifestDigest: sealed.GetManifestDigest(),
			ContentKeyID: sealed.GetContentKeyId(), DeploymentKeyID: sealed.GetDeploymentKeyId(),
		}.Open(key, sealed.GetNonce(), sealed.GetCiphertext())
		if err != nil {
			return nil, fmt.Errorf("deployment %s: its sealed release key does not open: %w", deploymentID, err)
		}
		clear(contentKey)
		return &keyedDeployment{deployment: d, manifestDigest: sealed.GetManifestDigest(), key: key, sealed: sealed}, nil
	}
	if !repair {
		return nil, fmt.Errorf("this computer does not have the key for %s/%s. Run this command on the computer that created the deployment", d.GetAppId(), d.GetName())
	}
	contentKey, err := op.contentKey(ctx, d.GetAppReleaseId(), m)
	if err != nil {
		return nil, fmt.Errorf("deployment %s has no key for its release yet, and making one failed: %w", deploymentID, err)
	}
	defer clear(contentKey)
	kd, err := op.newDeploymentKey(ctx, d, m, contentKey)
	if err != nil {
		return nil, fmt.Errorf("deployment %s has no key for its release yet, and making one failed: %w", deploymentID, err)
	}
	cliLogln("Made the missing key of %s for its release.", d.GetName())
	return kd, nil
}

// confirmed is one revision as the operator confirmed it: every statement
// cloud lists must be part of it.
type confirmed struct {
	d        *cloudpb.Deployment
	kd       *keyedDeployment // nil when no device gets the deployment
	appID    string
	revision int32             // what the statements carry: d's, or the maximum for a terminal removal
	assign   deviceRecipients  // keys and verification failures for confirmed devices
	remove   map[string]bool   // device URIs that may leave it
	moves    map[string]string // device URI -> the deployment of the app it moves out of
	must     map[string]bool   // device URIs cloud must ask for
}

// signPending signs every statement cloud lists (rows, then the pending
// list from next), refusing any the operator did not confirm. Every device
// is tried.
func (op *registryOp) signPending(ctx context.Context, c confirmed, rows []*cloudpb.PendingDeviceStatement, next string) error {
	asked := map[string]bool{}
	var errs []error
	for {
		for _, row := range rows {
			asked[row.GetDevice()] = true
			if err := op.signRow(ctx, c, row); err != nil {
				if err != c.assign.blocked[row.GetDevice()] {
					err = fmt.Errorf("%s: %w", row.GetDevice(), err)
				}
				errs = append(errs, err)
			}
		}
		if next == "" {
			break
		}
		page, err := cloudpb.NewDeploymentServiceClient(op.conn).ListPendingDeviceStatements(ctx, &cloudpb.ListPendingDeviceStatementsRequest{DeploymentId: c.d.GetId(), PageToken: next})
		if err != nil {
			errs = append(errs, fmt.Errorf("reading the rest of the devices: %w", err))
			break
		}
		rows, next = page.GetStatements(), page.GetNextPageToken()
	}
	var missing []string
	for _, dev := range slices.Sorted(maps.Keys(c.must)) {
		if !asked[dev] {
			missing = append(missing, dev)
		}
	}
	holds := map[string]bool{}
	if len(missing) > 0 {
		var err error
		if holds, err = op.holding(ctx, c); err != nil {
			errs = append(errs, err)
		}
	}
	for _, dev := range missing {
		if holds[dev] {
			cliLogln("%s already has the instruction for this content", dev)
			continue
		}
		errs = append(errs, fmt.Errorf("%s: Cloud did not ask for its instruction", dev))
	}
	return errors.Join(errs...)
}

// holding is the devices that already have c's content from an earlier
// revision, so Cloud rightly asks for no statement: one that missed the
// revision a rollback undoes. Cloud must say it owes the device nothing, and
// the history must show an earlier revision with the same content that
// reached for the device. A removal is never excused.
func (op *registryOp) holding(ctx context.Context, c confirmed) (map[string]bool, error) {
	rows, err := op.appDeviceStates(ctx, c.appID, c.d.GetId())
	if err != nil {
		return nil, err
	}
	current := map[string]bool{}
	for _, r := range rows {
		uri, s := certs.DeviceSPIFFEURI(op.org, r.GetAssetId()), r.GetState()
		current[uri] = !c.remove[uri] && !s.GetStatementPending() && !s.GetUnassigned() && s.GetDeploymentId() == c.d.GetId() &&
			s.GetAppReleaseId() == c.d.GetAppReleaseId() && s.GetDesiredState() == c.d.GetDesiredState()
	}
	history, err := pages(func(token string) ([]*cloudpb.DeploymentRevision, string, error) {
		page, err := cloudpb.NewDeploymentServiceClient(op.conn).ListDeploymentRevisions(ctx, &cloudpb.ListDeploymentRevisionsRequest{DeploymentId: c.d.GetId(), PageSize: 50, PageToken: token})
		return page.GetRevisions(), page.GetNextPageToken(), err
	})
	if err != nil {
		return nil, fmt.Errorf("reading the history: %w", err)
	}
	out := map[string]bool{}
	for _, r := range history {
		if r.GetRevision() >= c.revision || r.GetRemoved() || r.GetAppReleaseId() != c.d.GetAppReleaseId() || r.GetConfigJson() != c.d.GetConfigJson() ||
			r.GetDesiredState() != c.d.GetDesiredState() || !sameSecrets(r.GetSecrets(), c.d.GetSecrets()) {
			continue
		}
		ids, err := op.revisionDevices(ctx, c.d.GetId(), r.GetRevision())
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if uri := certs.DeviceSPIFFEURI(op.org, id); current[uri] {
				out[uri] = true
			}
		}
	}
	return out, nil
}

// signRow signs one listed statement if it is one the operator confirmed.
func (op *registryOp) signRow(ctx context.Context, c confirmed, row *cloudpb.PendingDeviceStatement) error {
	if row.GetDeploymentId() != c.d.GetId() || row.GetRevision() != c.revision {
		return fmt.Errorf("Cloud asked for deployment %s revision %d, not %s revision %d", row.GetDeploymentId(), row.GetRevision(), c.d.GetId(), c.revision)
	}
	switch row.GetKind() {
	case cloudpb.PendingDeviceStatement_KIND_ASSIGN:
		if err := c.assign.blocked[row.GetDevice()]; err != nil {
			return err
		}
		key, ok := c.assign.verified[row.GetDevice()]
		if !ok || c.kd == nil || c.revision == maxRevision {
			return errors.New("Cloud asked to give it the deployment, which was not asked for")
		}
		move := row.GetReplacesDeploymentId() != "" || row.GetReplacesRevision() != 0
		if move && (c.moves[row.GetDevice()] == "" || c.moves[row.GetDevice()] != row.GetReplacesDeploymentId() || row.GetReplacesRevision() < 1 || row.GetReplacesRevision() == maxRevision) {
			return fmt.Errorf("Cloud asked to move it from deployment %s, which was not asked for", row.GetReplacesDeploymentId())
		}
		return op.signAssign(ctx, c.d, c.kd, c.appID, row.GetDevice(), key, row.GetReplacesDeploymentId(), row.GetReplacesRevision())
	case cloudpb.PendingDeviceStatement_KIND_UNASSIGN:
		if !c.remove[row.GetDevice()] {
			return errors.New("Cloud asked to remove it, which was not asked for")
		}
		valid, _ := cloudrequest.ValidUntil(time.Now(), cloudrequest.MaxValidity) // removals: the platform cap, not the tenant's
		var resp cloudpb.DeviceStatementResponse
		if err := cloudrequest.Invoke(ctx, op.conn, op.auth, cloudpb.DeploymentService_UnassignDevice_FullMethodName, &cloudpb.UnassignDeviceRequest{
			OrganizationId: op.org, DeploymentId: c.d.GetId(), Device: row.GetDevice(), Revision: c.revision, ValidUntil: timestamppb.New(valid),
		}, &resp); err != nil {
			return err
		}
		cliLogln("Sent %s its removal from deployment %s (postbox entry %d)", row.GetDevice(), c.d.GetId(), resp.GetPostboxEntryId())
		return nil
	}
	return fmt.Errorf("Cloud asked for a statement of kind %s, which was not asked for", row.GetKind())
}

// maxRevision is the revision of a terminal removal (UnassignDeviceRequest).
const maxRevision = 2147483647

// signAssign signs device's statement for revision d at kd's key, carrying
// the device's own wrap of that key.
func (op *registryOp) signAssign(ctx context.Context, d *cloudpb.Deployment, kd *keyedDeployment, appID, device string, pub []byte, replaces string, replacesRevision int32) error {
	// Never a statement without the secrets its revision carries.
	if !sameSecrets(d.GetSecrets(), secretRefs(kd.secrets)) {
		return fmt.Errorf("the deployment's secrets (%s) are not the ones confirmed (%s)", secretNames(d.GetSecrets()), secretNames(secretRefs(kd.secrets)))
	}
	secrets, err := op.deviceSecrets(kd.secrets, device, pub)
	if err != nil {
		return err
	}
	keyID := registrycrypto.KeyID(kd.key)
	w, err := op.wrap(registrycrypto.ScopeDeployment, d.GetId(), keyID, kd.key, cloudpb.RecipientKind_RECIPIENT_KIND_DEVICE, device, pub)
	if err != nil {
		return err
	}
	expires, err := cloudrequest.ValidUntil(time.Now(), kd.validity) // capped at MaxSigned
	if err != nil {
		return err
	}
	// Signed with the statement and repeated in the device's report of it.
	correlationID, err := cloudrequest.CorrelationID(ctx)
	if err != nil {
		return err
	}
	ctx = metadata.AppendToOutgoingContext(ctx, "x-correlation-id", correlationID)
	var resp cloudpb.DeviceStatementResponse
	if err := cloudrequest.Invoke(ctx, op.conn, op.auth, cloudpb.DeploymentService_AssignDevice_FullMethodName, &cloudpb.DeviceAssignment{
		OrganizationId: op.org, DeploymentId: d.GetId(), Device: device, AppId: appID, AppReleaseId: d.GetAppReleaseId(),
		ManifestDigest: kd.manifestDigest, DeploymentKeyId: keyID, DesiredState: d.GetDesiredState(), DeviceWrap: w,
		ExpiresAt: timestamppb.New(expires), ConfigJson: d.GetConfigJson(), Revision: d.GetRevision(),
		ReplacesDeploymentId: replaces, ReplacesRevision: replacesRevision, Secrets: secrets,
	}, &resp); err != nil {
		return err
	}
	if op.sent == nil {
		op.sent = map[string]sentStatement{}
	}
	op.sent[device] = sentStatement{entry: resp.GetPostboxEntryId(), correlationID: correlationID}
	if resp.GetPostboxEntryId() == 0 {
		cliLogln("Signed for %s: deployment %s revision %d. %s", device, d.GetId(), d.GetRevision(), heldDetail)
		return nil
	}
	cliLogln("Sent %s deployment %s revision %d (postbox entry %d)", device, d.GetId(), d.GetRevision(), resp.GetPostboxEntryId())
	return nil
}

// rotate seals the same content key under a new deployment key (Q6: blobs
// are not re-encrypted) and re-signs the named devices' statements at it, at
// the deployment's current revision with its current content.
func (op *registryOp) rotate(ctx context.Context, deploymentID, appID string, devices []string) error {
	old, err := op.current(ctx, deploymentID, false)
	if err != nil {
		return err
	}
	// Named, never defaulted: the deployment's create-time targets would
	// re-grant devices unassigned since and miss devices assigned since.
	if len(devices) == 0 {
		return usageErrorf("name each device to re-assign with --device")
	}
	d := old.deployment
	if d.GetAppId() != appID {
		return fmt.Errorf("deployment %s is of app %s, not %s (wendy.json)", deploymentID, d.GetAppId(), appID)
	}
	if d.GetRevision() < 1 || d.GetRemovedAt() != nil {
		return fmt.Errorf("deployment %s cannot be changed: it has no current revision", deploymentID)
	}
	keys, err := op.deviceKeys(ctx, devices, nil)
	if err != nil {
		return err
	}
	if err := keys.problems(); err != nil {
		return err
	}
	secrets, err := op.openSecrets(ctx, appID, d.GetConfigJson(), d.GetSecrets())
	if err != nil {
		return err
	}
	s := old.sealed
	contentKey, err := registrycrypto.SealedKey{
		OrganizationID: op.org, DeploymentID: deploymentID, ManifestDigest: s.GetManifestDigest(),
		ContentKeyID: s.GetContentKeyId(), DeploymentKeyID: s.GetDeploymentKeyId(),
	}.Open(old.key, s.GetNonce(), s.GetCiphertext())
	if err != nil {
		return fmt.Errorf("deployment %s: opening its sealed release key: %w", deploymentID, err)
	}
	defer clear(contentKey)
	m := &cloudpb.ArtifactManifest{ManifestDigest: s.GetManifestDigest(), ContentKeyId: s.GetContentKeyId()}
	kd, err := op.newDeploymentKey(ctx, d, m, contentKey)
	if err != nil {
		return fmt.Errorf("deployment %s: %w", deploymentID, err)
	}
	kd.validity, kd.secrets = d.GetValidity().AsDuration(), secrets
	cliLogln("Deployment %s now uses key %s; offline devices keep trying for %s", deploymentID, registrycrypto.KeyID(kd.key), keepTryingFor(kd.validity))
	var errs []error
	for _, device := range slices.Sorted(maps.Keys(keys.verified)) {
		if err := op.signAssign(ctx, d, kd, appID, device, keys.verified[device], "", 0); err != nil {
			cliLogln("Not sent to %s: %v", device, err)
			errs = append(errs, fmt.Errorf("%s: %w", device, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("deployment %s: %d of %d devices not re-assigned: %w", deploymentID, len(errs), len(keys.verified), err)
	}
	return nil
}

func canonicalUUID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}
