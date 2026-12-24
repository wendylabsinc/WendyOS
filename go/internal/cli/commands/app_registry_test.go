package commands

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wendylabsinc/wendy/go/deployment"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrykey"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"github.com/wendylabsinc/wendy/go/release"
)

// The conformance vectors' device with a valid key registration (service-protos
// conformance/reqsig, recipient-key-valid) in testOperatorTenant.
const (
	vectorDevice      = "7c1d3e5f-2a4b-4c6d-8e9f-0a1b2c3d4e5f"
	vectorOtherDevice = "3f8e2d1c-9b7a-4e6f-8d5c-4b3a2f1e0d9c"
)

type recipientVectors struct {
	Root    string `json:"root_cert_der_b64"`
	Vectors []struct {
		Name          string `json:"name"`
		RecipientKey  string `json:"recipient_key_b64"`
		ExpectedKeyID string `json:"expected_key_id"`
	} `json:"recipient_key_vectors"`
}

func loadRecipientVectors(t *testing.T) recipientVectors {
	t.Helper()
	raw, err := os.ReadFile("../../shared/registrycrypto/testdata/device-signed-request-vectors-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var v recipientVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func vectorRecipientKey(t *testing.T, v recipientVectors, name string) (*cloudpb.RecipientKey, string) {
	t.Helper()
	for _, rv := range v.Vectors {
		if rv.Name == name {
			raw, _ := base64.StdEncoding.DecodeString(rv.RecipientKey)
			var k cloudpb.RecipientKey
			if err := proto.Unmarshal(raw, &k); err != nil {
				t.Fatal(err)
			}
			return &k, rv.ExpectedKeyID
		}
	}
	t.Fatalf("no recipient vector %s", name)
	return nil, ""
}

// signedCall is one operator-signed request the fake cloud received.
type signedCall struct {
	method   string
	header   map[string]any
	claims   map[string]any
	payload  proto.Message
	resource string
}

// fakeRegistry is cloud's registry, deployments and key directory as far as
// the CLI sees them. It enforces what cloud's handlers enforce on the CLI's
// input: payload types, signed resources, manifest digest, unique blobs,
// promised digest and size on upload, write-once releases and wrap slots.
type fakeRegistry struct {
	report func(*cloudpb.AssetApp) // edits each reported row of ListAppDeviceStates
	cloudpb.UnimplementedArtifactRegistryServiceServer
	cloudpb.UnimplementedDeploymentServiceServer
	cloudpb.UnimplementedKeyDirectoryServiceServer
	cloudpb.UnimplementedAssetServiceServer

	t            *testing.T
	mu           sync.Mutex
	keys         []*cloudpb.RecipientKey
	calls        []signedCall
	missing      func([]string) []string // which ciphertext digests to ask for; nil = all
	releases     map[string]*cloudpb.ArtifactManifest
	blobs        map[string][]byte // ciphertext digest -> stored bytes
	wraps        []*cloudpb.KeyWrap
	sealed       []*cloudpb.SealedContentKey
	deploys      map[string]*cloudpb.Deployment
	assigned     []*cloudpb.DeviceAssignment
	removed      []*cloudpb.UnassignDeviceRequest
	detached     []*cloudpb.DetachDeviceRequest
	sel          map[string]*cloudpb.DeviceSelection // deployment -> current selection
	defaults     map[string]string                   // release -> default_config_json
	required     map[string][]string                 // release -> required_config_names
	extra        []*cloudpb.PendingDeviceStatement   // rows cloud adds to to_sign
	history      map[string][]*cloudpb.DeploymentRevision
	revDevices   map[string][]string // "<deployment>/<revision>" -> devices
	pending      map[string][]*cloudpb.PendingDeviceStatement
	tamper       func(*cloudpb.Deployment) // cloud records something else
	assets       []*cloudpb.Asset
	sites        []*cloudpb.Site
	sitesErr     error // ListSites fails with it
	lifecycle    *cloudpb.LifecycleSettings
	policyErr    error
	online       map[string]bool
	states       []*cloudpb.AppDeviceState
	apps         map[string]*cloudpb.App // app id -> app
	users        map[string]string       // member user id -> email
	noNotify     bool                    // the caller may not turn notifications on
	keyCalls     []int                   // principals asked for by each GetRecipientKeys
	rejectAssign string                  // device whose assignment Cloud refuses
	wrapsErr     error                   // AddWraps fails with it
	secrets      secretStore
	correlation  []string // the signed correlation id of each assigned
	omit         bool     // a change answers without the statements it needs
	registerErr  error    // RegisterUserEncryptionKey fails with it
	hold         bool     // AssignDevice holds the statement: the device has not reported support for secrets
}

func newFakeRegistry(t *testing.T, keys ...*cloudpb.RecipientKey) *fakeRegistry {
	return &fakeRegistry{t: t, keys: keys, releases: map[string]*cloudpb.ArtifactManifest{}, blobs: map[string][]byte{}, deploys: map[string]*cloudpb.Deployment{},
		sel: map[string]*cloudpb.DeviceSelection{}, defaults: map[string]string{}, required: map[string][]string{},
		history: map[string][]*cloudpb.DeploymentRevision{}, revDevices: map[string][]string{}, pending: map[string][]*cloudpb.PendingDeviceStatement{},
		apps: map[string]*cloudpb.App{}, users: map[string]string{"u-ana": "ana@example.com"},
		lifecycle: &cloudpb.LifecycleSettings{ // plan 50/100/365, the organization's per-app limit 20 tagged
			PlanLimit:     &cloudpb.LifecyclePolicy{KeepTagged: proto.Int32(50), KeepUntagged: proto.Int32(100), UntaggedMaxAgeDays: proto.Int32(365)},
			DefaultPolicy: &cloudpb.LifecyclePolicy{KeepTagged: proto.Int32(5), KeepUntagged: proto.Int32(10), UntaggedMaxAgeDays: proto.Int32(180)},
			PerAppLimit:   &cloudpb.LifecyclePolicy{KeepTagged: proto.Int32(20)},
		}}
}

// appRoleIDs are the fake's built-in app role ids, by Cloud's role name.
var appRoleIDs = map[string]string{"app-owner": "r-owner", "app-developer": "r-dev", "app-operator": "r-op", "app-viewer": "r-view"}

// fakeApps serves AppService, AccessService, RoleService, members and users
// from the same fake.
type fakeApps struct {
	*fakeRegistry
	cloudpb.UnimplementedAppServiceServer
	cloudpb.UnimplementedSiteServiceServer
	cloudpb.UnimplementedAccessServiceServer
	cloudpb.UnimplementedRoleServiceServer
	cloudpb.UnimplementedOrganizationServiceServer
	cloudpb.UnimplementedUserServiceServer
	cloudpb.UnimplementedOrganizationRealmGroupRoleServiceServer
}

func (f fakeApps) GetApp(_ context.Context, in *cloudpb.GetAppRequest) (*cloudpb.App, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.apps[in.GetId()]; ok && in.GetOrganizationId() == testOperatorTenant {
		a.LifecyclePolicyLimit = createLimit(f.lifecycle)
		a.EffectiveLifecyclePolicy = proto.Clone(f.lifecycle.GetDefaultPolicy()).(*cloudpb.LifecyclePolicy)
		proto.Merge(a.EffectiveLifecyclePolicy, a.GetLifecyclePolicy())
		return a, nil
	}
	return nil, status.Error(codes.NotFound, "app not found")
}

func (f fakeApps) UpsertApp(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.App, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.UpsertAppRequest
	if err := f.accept(cloudpb.AppService_UpsertApp_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	f.apps[req.GetId()] = &cloudpb.App{Id: req.GetId(), OrganizationId: req.GetOrganizationId(), Name: req.GetName(), Details: req.GetDetails(), LifecyclePolicy: req.GetLifecyclePolicy()}
	return f.apps[req.GetId()], nil
}

func (f fakeApps) UpdateApp(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.App, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.UpdateAppRequest
	if err := f.accept(cloudpb.AppService_UpdateApp_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	if req.CanSendNotifications != nil && f.noNotify {
		return nil, status.Error(codes.PermissionDenied, "app:set-notification-capability required")
	}
	a := f.apps[req.GetId()]
	if req.CanSendNotifications != nil {
		a.CanSendNotifications = req.GetCanSendNotifications()
	}
	if req.LifecyclePolicy != nil {
		a.LifecyclePolicy = req.GetLifecyclePolicy()
	}
	return a, nil
}

func (f fakeApps) CreateBinding(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.Binding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.CreateBindingRequest
	if err := f.accept(cloudpb.AccessService_CreateBinding_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	return &cloudpb.Binding{Id: uuid.NewString()}, nil
}

func (f fakeApps) ListRoles(context.Context, *cloudpb.ListRolesRequest) (*cloudpb.ListRolesResponse, error) {
	resp := &cloudpb.ListRolesResponse{Roles: []*cloudpb.Role{{Id: "r-org-owner", Name: "Owner", IsBuiltin: true, Kind: cloudpb.RoleKind_ROLE_KIND_ORGANIZATION}}}
	for name, id := range appRoleIDs {
		resp.Roles = append(resp.Roles, &cloudpb.Role{Id: id, Name: name, IsBuiltin: true, Kind: cloudpb.RoleKind_ROLE_KIND_APP})
	}
	return resp, nil
}

func (f fakeApps) ListOrganizationRealmGroups(_ context.Context, req *cloudpb.ListOrganizationRealmGroupsRequest) (*cloudpb.ListOrganizationRealmGroupsResponse, error) {
	if req.GetOrganizationId() != testOperatorTenant {
		return nil, status.Error(codes.NotFound, "unknown organization")
	}
	return &cloudpb.ListOrganizationRealmGroupsResponse{Groups: []*cloudpb.OrganizationRealmGroup{
		{Name: "Operations", GroupName: "https://issuer.example#ops"},
	}}, nil
}

func (f fakeApps) ListMembers(context.Context, *cloudpb.ListMembersRequest) (*cloudpb.ListMembersResponse, error) {
	resp := &cloudpb.ListMembersResponse{}
	for id := range f.users {
		resp.Members = append(resp.Members, &cloudpb.OrganizationMember{UserId: id})
	}
	return resp, nil
}

func (f fakeApps) GetUser(_ context.Context, in *cloudpb.GetUserRequest) (*cloudpb.User, error) {
	return &cloudpb.User{Id: in.GetId(), Email: f.users[in.GetId()]}, nil
}

// fakeDeployments serves DeploymentService from the same fake: its moved
// AssignDevice and UnassignDevice return DeviceStatementResponse. Like cloud,
// it accepts a statement only at the deployment's current revision with that
// revision's release, configuration and desired state.
type fakeDeployments struct{ *fakeRegistry }

func (f fakeDeployments) AssignDevice(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.DeviceStatementResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var a cloudpb.DeviceAssignment
	if err := f.accept(cloudpb.DeploymentService_AssignDevice_FullMethodName, in, &a); err != nil {
		return nil, err
	}
	if a.GetDevice() == f.rejectAssign {
		return nil, status.Error(codes.FailedPrecondition, "device assignment refused")
	}
	d := f.deploys[a.GetDeploymentId()]
	if d == nil || a.GetRevision() != d.GetRevision() || a.GetAppReleaseId() != d.GetAppReleaseId() || a.GetConfigJson() != d.GetConfigJson() || a.GetDesiredState() != d.GetDesiredState() || !f.carries(&a, d.GetSecrets()) {
		return nil, status.Error(codes.FailedPrecondition, "the statement does not match the deployment's current revision")
	}
	f.pending[d.GetId()] = slices.DeleteFunc(f.pending[d.GetId()], func(r *cloudpb.PendingDeviceStatement) bool {
		return r.GetDevice() == a.GetDevice() && r.GetRevision() == a.GetRevision()
	})
	f.assigned = append(f.assigned, &a)
	f.correlation = append(f.correlation, fmt.Sprint(f.calls[len(f.calls)-1].claims["correlation_id"]))
	if f.hold {
		return &cloudpb.DeviceStatementResponse{}, nil
	}
	return &cloudpb.DeviceStatementResponse{PostboxEntryId: int64(len(f.assigned))}, nil
}

func (f fakeDeployments) UnassignDevice(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.DeviceStatementResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.UnassignDeviceRequest
	if err := f.accept(cloudpb.DeploymentService_UnassignDevice_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	if d := f.deploys[req.GetDeploymentId()]; d == nil || (req.GetRevision() != d.GetRevision() && (d.GetRemovedAt() == nil || req.GetRevision() != maxRevision)) {
		return nil, status.Error(codes.FailedPrecondition, "a removal carries the deployment's current revision")
	}
	f.removed = append(f.removed, &req)
	return &cloudpb.DeviceStatementResponse{PostboxEntryId: 1}, nil
}

// accept decodes a signed request into msg and records it.
func (f *fakeRegistry) accept(method string, in *cloudpb.SignedRequest, msg proto.Message) error {
	if in.GetPayloadType() != string(msg.ProtoReflect().Descriptor().FullName()) {
		return status.Errorf(codes.InvalidArgument, "payload_type %q", in.GetPayloadType())
	}
	if err := proto.Unmarshal(in.GetPayload(), msg); err != nil {
		return err
	}
	parts := strings.Split(string(in.GetSignature()), ".")
	if len(parts) != 3 {
		return status.Error(codes.Unauthenticated, "no JWS")
	}
	claims := decodeJWSPart(f.t, parts[1])
	sum := sha256.Sum256(in.GetPayload())
	if claims["operation"] != strings.TrimPrefix(method, "/") || claims["body_sha256"] != base64.RawURLEncoding.EncodeToString(sum[:]) {
		return status.Error(codes.PermissionDenied, "descriptor does not bind the call")
	}
	target, _ := claims["target"].(map[string]any)
	f.calls = append(f.calls, signedCall{method: method, header: decodeJWSPart(f.t, parts[0]), claims: claims, payload: msg, resource: fmt.Sprint(target["resource"])})
	return nil
}

func (f *fakeRegistry) signed(method string) []signedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []signedCall
	for _, c := range f.calls {
		if c.method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeRegistry) GetRecipientKeys(_ context.Context, in *cloudpb.GetRecipientKeysRequest) (*cloudpb.GetRecipientKeysResponse, error) {
	f.mu.Lock()
	f.keyCalls = append(f.keyCalls, len(in.GetPrincipals()))
	f.mu.Unlock()
	if len(in.GetPrincipals()) > 500 {
		return nil, status.Error(codes.InvalidArgument, "at most 500 principals per call")
	}
	resp := &cloudpb.GetRecipientKeysResponse{}
	for _, k := range f.keys {
		for _, p := range slices.Compact(slices.Sorted(slices.Values(in.GetPrincipals()))) { // as Cloud: duplicates dropped
			if k.GetPrincipal() == p {
				resp.Keys = append(resp.Keys, k)
			}
		}
	}
	return resp, nil
}

func (f *fakeRegistry) CreateAppRelease(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.AppRelease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.CreateAppReleaseRequest
	if err := f.accept(cloudpb.DeploymentService_CreateAppRelease_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	return &cloudpb.AppRelease{Id: uuid.NewString(), OrganizationId: req.GetOrganizationId(), AppId: req.GetAppId(), Name: req.GetName()}, nil
}

func (f *fakeRegistry) PublishArtifact(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.PublishArtifactResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.PublishArtifactRequest
	if err := f.accept(cloudpb.ArtifactRegistryService_PublishArtifact_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	m := req.GetManifest()
	sum := sha256.Sum256(m.GetOciManifest())
	if m.GetManifestDigest() != "sha256:"+hex.EncodeToString(sum[:]) || m.GetAead() != cloudpb.AeadSuite_AEAD_SUITE_AES_256_GCM_CHUNKED {
		return nil, status.Error(codes.InvalidArgument, "manifest_digest must be sha256:<hex> of oci_manifest")
	}
	seen := map[string]bool{}
	var digests []string
	for _, b := range m.GetBlobs() {
		if seen[b.GetCiphertextDigest()] {
			return nil, status.Error(codes.InvalidArgument, "ciphertext digests must be unique within an artifact")
		}
		seen[b.GetCiphertextDigest()] = true
		digests = append(digests, b.GetCiphertextDigest())
	}
	if prior, ok := f.releases[req.GetAppReleaseId()]; ok && !proto.Equal(prior, m) {
		return nil, status.Error(codes.FailedPrecondition, "this release already has a different artifact")
	}
	f.releases[req.GetAppReleaseId()] = m
	if f.missing != nil {
		digests = f.missing(digests)
	}
	return &cloudpb.PublishArtifactResponse{UploadId: req.GetAppReleaseId(), MissingCiphertextDigests: digests}, nil
}

func (f *fakeRegistry) PutBlob(stream grpc.ClientStreamingServer[cloudpb.PutBlobRequest, cloudpb.PutBlobResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	header := first.GetHeader()
	if header == nil {
		return status.Error(codes.InvalidArgument, "the first message is the header")
	}
	f.mu.Lock()
	m := f.releases[header.GetUploadId()]
	f.mu.Unlock()
	var promised *cloudpb.EncryptedBlob
	for _, b := range m.GetBlobs() {
		if b.GetCiphertextDigest() == header.GetCiphertextDigest() {
			promised = b
		}
	}
	if promised == nil {
		return status.Error(codes.NotFound, "upload or blob not found")
	}
	if header.GetCiphertextSize() != promised.GetCiphertextSize() {
		return status.Error(codes.InvalidArgument, "ciphertext_size differs from the published manifest")
	}
	var got bytes.Buffer
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if msg.GetHeader() != nil {
			return status.Error(codes.InvalidArgument, "only the first message is a header")
		}
		got.Write(msg.GetData())
	}
	sum := sha256.Sum256(got.Bytes())
	if uint64(got.Len()) != header.GetCiphertextSize() || "sha256:"+hex.EncodeToString(sum[:]) != header.GetCiphertextDigest() {
		return status.Error(codes.InvalidArgument, "the bytes do not match ciphertext_digest and ciphertext_size")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, stored := f.blobs[header.GetCiphertextDigest()]; !stored { // write-once: its digest is its address
		f.blobs[header.GetCiphertextDigest()] = got.Bytes()
	}
	return stream.SendAndClose(&cloudpb.PutBlobResponse{CiphertextDigest: header.GetCiphertextDigest()})
}

func (f *fakeRegistry) AddWraps(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.AddWrapsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.wrapsErr != nil {
		return nil, f.wrapsErr
	}
	var req cloudpb.AddWrapsRequest
	if err := f.accept(cloudpb.ArtifactRegistryService_AddWraps_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	for _, w := range req.GetWraps() {
		if w.GetRecipientKind() == cloudpb.RecipientKind_RECIPIENT_KIND_DEVICE {
			return nil, status.Error(codes.InvalidArgument, "a device's wrap travels in its DeviceAssignment (AssignDevice)")
		}
		for _, held := range f.wraps {
			if proto.Equal(held.GetScope(), w.GetScope()) && held.GetRecipientKeyId() == w.GetRecipientKeyId() && !bytes.Equal(held.GetEnc(), w.GetEnc()) {
				return nil, status.Error(codes.AlreadyExists, "wrap slot taken")
			}
		}
	}
	f.wraps = append(f.wraps, req.GetWraps()...)
	f.sealed = append(f.sealed, req.GetSealedContentKeys()...)
	return &cloudpb.AddWrapsResponse{Stored: uint32(len(req.GetWraps()) + len(req.GetSealedContentKeys()))}, nil
}

func (f *fakeRegistry) GetArtifact(_ context.Context, in *cloudpb.GetArtifactRequest) (*cloudpb.GetArtifactResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.releases[in.GetAppReleaseId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "app release not found")
	}
	return &cloudpb.GetArtifactResponse{Manifest: m}, nil
}

// GetMyWraps serves every user wrap in scope; the CLI picks its own.
func (f *fakeRegistry) GetMyWraps(_ context.Context, in *cloudpb.GetMyWrapsRequest) (*cloudpb.GetMyWrapsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &cloudpb.GetMyWrapsResponse{}
	for _, w := range f.wraps {
		s := w.GetScope()
		if w.GetRecipientKind() == cloudpb.RecipientKind_RECIPIENT_KIND_USER && s.GetDeploymentId() == in.GetScope().GetDeploymentId() &&
			s.GetAppReleaseId() == in.GetScope().GetAppReleaseId() && (in.GetScope().GetKeyId() == "" || s.GetKeyId() == in.GetScope().GetKeyId()) {
			resp.Wraps = append(resp.Wraps, w)
		}
	}
	for _, s := range f.sealed {
		if s.GetDeploymentId() == in.GetScope().GetDeploymentId() && len(resp.Wraps) > 0 {
			resp.SealedContentKeys = append(resp.SealedContentKeys, s)
		}
	}
	return resp, nil
}

// ListAppReleases serves every published release as one of the example app's.
func (f *fakeRegistry) ListAppReleases(in *cloudpb.ListAppReleasesRequest, stream grpc.ServerStreamingServer[cloudpb.ListAppReleasesResponse]) error {
	f.mu.Lock()
	page := &cloudpb.ListAppReleasesResponse{}
	for id := range f.releases {
		page.AppReleases = append(page.AppReleases, &cloudpb.AppRelease{Id: id, AppId: "sh.wendy.example", DefaultConfigJson: f.defaults[id], RequiredConfigNames: f.required[id], RequiredSecretNames: f.secrets.required[id]})
	}
	f.mu.Unlock()
	page.Total = int32(len(page.AppReleases))
	return stream.Send(page)
}

// extraRows are f.extra for d.
func (f *fakeRegistry) extraRows(d *cloudpb.Deployment) []*cloudpb.PendingDeviceStatement {
	var out []*cloudpb.PendingDeviceStatement
	for _, r := range f.extra {
		r = proto.Clone(r).(*cloudpb.PendingDeviceStatement)
		r.DeploymentId = d.GetId()
		out = append(out, r)
	}
	return out
}

func (f *fakeRegistry) rows(d *cloudpb.Deployment, kind cloudpb.PendingDeviceStatement_Kind, devices []string) []*cloudpb.PendingDeviceStatement {
	var out []*cloudpb.PendingDeviceStatement
	for _, dev := range devices {
		out = append(out, &cloudpb.PendingDeviceStatement{Kind: kind, DeploymentId: d.GetId(), Device: certs.DeviceSPIFFEURI(testOperatorTenant, dev), Revision: d.GetRevision()})
	}
	return out
}

func (f *fakeRegistry) CreateDeploymentV2(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.DeploymentChangeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.CreateDeploymentRequest
	if err := f.accept(cloudpb.DeploymentService_CreateDeploymentV2_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	d := &cloudpb.Deployment{
		Id: uuid.NewString(), OrganizationId: req.GetOrganizationId(), AppReleaseId: req.GetAppReleaseId(), AppId: "sh.wendy.example",
		Name: req.GetName(), ConfigJson: req.GetConfigJson(), DesiredState: req.GetRunning(), Revision: 1, TargetDeviceIds: req.GetTargetDeviceIds(),
		Validity: req.GetValidity(), Secrets: req.GetSecrets(),
	}
	devices := f.resolve(&cloudpb.DeviceSelection{TargetDeviceIds: req.GetTargetDeviceIds(), TargetTags: req.GetTargetTags(), TargetSiteIds: req.GetTargetSiteIds()}) // tags resolve at create
	rows := f.rows(d, cloudpb.PendingDeviceStatement_KIND_ASSIGN, devices)
	for _, r := range rows {
		for _, st := range f.states {
			if certs.DeviceSPIFFEURI(testOperatorTenant, st.GetAssetId()) == r.GetDevice() && st.GetState().GetDeploymentId() != "" {
				if !req.GetMoveDevices() {
					return nil, status.Errorf(codes.FailedPrecondition, "%s is in deployment %s", st.GetAssetId(), st.GetState().GetDeploymentId())
				}
				r.ReplacesDeploymentId, r.ReplacesRevision = st.GetState().GetDeploymentId(), 2
			}
		}
	}
	f.deploys[d.Id] = d
	f.sel[d.Id] = &cloudpb.DeviceSelection{TargetDeviceIds: req.GetTargetDeviceIds(), TargetTags: req.GetTargetTags(), TargetSiteIds: req.GetTargetSiteIds()}
	f.record(d, devices)
	f.pending[d.GetId()] = slices.Clone(rows)
	return &cloudpb.DeploymentChangeResponse{Deployment: d, ToSign: append(rows, f.extraRows(d)...)}, nil
}

// record keeps d's current revision in the history with its resolved devices.
func (f *fakeRegistry) record(d *cloudpb.Deployment, devices []string) {
	f.history[d.GetId()] = append(f.history[d.GetId()], &cloudpb.DeploymentRevision{
		DeploymentId: d.GetId(), Revision: d.GetRevision(), AppReleaseId: d.GetAppReleaseId(), ConfigJson: d.GetConfigJson(),
		DesiredState: d.GetDesiredState(), Selection: f.sel[d.GetId()], DeviceCount: int32(len(devices)), Validity: d.GetValidity(), Secrets: d.GetSecrets(),
	})
	f.revDevices[fmt.Sprint(d.GetId(), "/", d.GetRevision())] = devices
}

func (f *fakeRegistry) ListDeploymentRevisions(_ context.Context, in *cloudpb.ListDeploymentRevisionsRequest) (*cloudpb.ListDeploymentRevisionsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := slices.Clone(f.history[in.GetDeploymentId()])
	slices.Reverse(h)
	return &cloudpb.ListDeploymentRevisionsResponse{Revisions: h}, nil
}

func (f *fakeRegistry) ListDeploymentRevisionDevices(_ context.Context, in *cloudpb.ListDeploymentRevisionDevicesRequest) (*cloudpb.ListDeploymentRevisionDevicesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &cloudpb.ListDeploymentRevisionDevicesResponse{DeviceIds: f.revDevices[fmt.Sprint(in.GetDeploymentId(), "/", in.GetRevision())]}, nil
}

func (f *fakeRegistry) ListPendingDeviceStatements(_ context.Context, in *cloudpb.ListPendingDeviceStatementsRequest) (*cloudpb.ListPendingDeviceStatementsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &cloudpb.ListPendingDeviceStatementsResponse{Statements: f.pending[in.GetDeploymentId()+in.GetAppId()]}, nil // exactly one is set
}

func (f *fakeRegistry) ListDeployments(in *cloudpb.ListDeploymentsRequest, stream grpc.ServerStreamingServer[cloudpb.ListDeploymentsResponse]) error {
	f.mu.Lock()
	page := &cloudpb.ListDeploymentsResponse{}
	for _, d := range f.deploys {
		if d.GetAppId() == in.GetAppId() && (in.GetIncludeRemoved() || d.GetRemovedAt() == nil) {
			page.Deployments = append(page.Deployments, d)
		}
	}
	f.mu.Unlock()
	// As Cloud: newest first.
	slices.SortStableFunc(page.Deployments, func(a, b *cloudpb.Deployment) int {
		if c := b.GetCreatedAt().AsTime().Compare(a.GetCreatedAt().AsTime()); c != 0 {
			return c
		}
		return strings.Compare(a.GetId(), b.GetId())
	})
	page.Total = int32(len(page.Deployments))
	return stream.Send(page)
}

// next records a new revision of d and answers it with the statements a
// device now lacks: content changed = every device in the new set.
func (f *fakeRegistry) next(d *cloudpb.Deployment, sel *cloudpb.DeviceSelection, devices []string) *cloudpb.DeploymentChangeResponse {
	old := f.deploys[d.GetId()]
	before := f.revDevices[fmt.Sprint(d.GetId(), "/", old.GetRevision())]
	content := d.GetAppReleaseId() != old.GetAppReleaseId() || d.GetConfigJson() != old.GetConfigJson() || d.GetDesiredState() != old.GetDesiredState() || !sameSecrets(d.GetSecrets(), old.GetSecrets())
	d.Revision = old.GetRevision() + 1
	if f.tamper != nil {
		f.tamper(d)
	}
	f.deploys[d.Id], f.sel[d.Id] = d, sel
	f.record(d, devices)
	var gets, drops []string
	for _, dev := range devices {
		if (content || !slices.Contains(before, dev)) && !f.holds(d, dev) {
			gets = append(gets, dev)
		}
	}
	for _, dev := range before {
		if !slices.Contains(devices, dev) {
			drops = append(drops, dev)
		}
	}
	if f.omit {
		gets = nil
	}
	return &cloudpb.DeploymentChangeResponse{Deployment: d, ToSign: append(append(f.rows(d, cloudpb.PendingDeviceStatement_KIND_ASSIGN, gets),
		f.rows(d, cloudpb.PendingDeviceStatement_KIND_UNASSIGN, drops)...), f.extraRows(d)...)}
}

// holds is Cloud's rule for a statement it no longer needs: the device's last
// one carries the content d has now (pendingStatements).
func (f *fakeRegistry) holds(d *cloudpb.Deployment, dev string) bool {
	for _, a := range slices.Backward(f.assigned) {
		if a.GetDeploymentId() == d.GetId() && a.GetDevice() == certs.DeviceSPIFFEURI(testOperatorTenant, dev) {
			return a.GetAppReleaseId() == d.GetAppReleaseId() && a.GetConfigJson() == d.GetConfigJson() && a.GetDesiredState() == d.GetDesiredState() && f.carries(a, d.GetSecrets())
		}
	}
	return false
}

func (f *fakeRegistry) UpdateDeployment(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.DeploymentChangeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.UpdateDeploymentRequest
	if err := f.accept(cloudpb.DeploymentService_UpdateDeployment_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	old := f.deploys[req.GetDeploymentId()]
	if old == nil || req.GetExpectedRevision() != old.GetRevision() {
		return nil, status.Error(codes.Aborted, "expected_revision is not the current revision")
	}
	d := proto.Clone(old).(*cloudpb.Deployment)
	if req.AppReleaseId != nil {
		d.AppReleaseId = req.GetAppReleaseId()
	}
	if req.ConfigJson != nil {
		d.ConfigJson = req.GetConfigJson()
	}
	if req.DesiredState != nil {
		d.DesiredState = req.GetDesiredState()
	}
	if req.Validity != nil {
		d.Validity = req.GetValidity()
	}
	if req.Secrets != nil {
		d.Secrets = req.GetSecrets().GetSecrets()
	}
	sel, devices := f.sel[d.Id], f.revDevices[fmt.Sprint(d.Id, "/", old.GetRevision())]
	if req.GetDevices() != nil {
		sel, devices = req.GetDevices(), f.resolve(req.GetDevices())
	}
	return f.next(d, sel, devices), nil
}

func (f *fakeRegistry) RollbackDeployment(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.DeploymentChangeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.RollbackDeploymentRequest
	if err := f.accept(cloudpb.DeploymentService_RollbackDeployment_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	old := f.deploys[req.GetDeploymentId()]
	if old == nil || req.GetExpectedRevision() != old.GetRevision() {
		return nil, status.Error(codes.Aborted, "expected_revision is not the current revision")
	}
	to := f.history[old.Id][req.GetToRevision()-1]
	d := proto.Clone(old).(*cloudpb.Deployment)
	d.AppReleaseId, d.ConfigJson, d.DesiredState, d.Validity, d.Secrets = to.GetAppReleaseId(), to.GetConfigJson(), to.GetDesiredState(), to.GetValidity(), to.GetSecrets()
	return f.next(d, to.GetSelection(), f.revDevices[fmt.Sprint(old.Id, "/", to.GetRevision())]), nil
}

func (f *fakeRegistry) RemoveDeployment(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.DeploymentChangeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.RemoveDeploymentRequest
	if err := f.accept(cloudpb.DeploymentService_RemoveDeployment_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	old := f.deploys[req.GetDeploymentId()]
	if old == nil || req.GetExpectedRevision() != old.GetRevision() {
		return nil, status.Error(codes.Aborted, "expected_revision is not the current revision")
	}
	d := proto.Clone(old).(*cloudpb.Deployment)
	d.Revision, d.RemovedAt = old.GetRevision()+1, timestamppb.Now()
	f.deploys[d.Id] = d
	var rows []*cloudpb.PendingDeviceStatement
	for _, dev := range f.revDevices[fmt.Sprint(d.Id, "/", old.GetRevision())] {
		rows = append(rows, &cloudpb.PendingDeviceStatement{Kind: cloudpb.PendingDeviceStatement_KIND_UNASSIGN, DeploymentId: d.Id, Device: certs.DeviceSPIFFEURI(testOperatorTenant, dev), Revision: maxRevision})
	}
	return &cloudpb.DeploymentChangeResponse{Deployment: d, ToSign: rows}, nil
}

func (a fakeApps) GetLifecycleSettings(context.Context, *cloudpb.GetLifecycleSettingsRequest) (*cloudpb.LifecycleSettings, error) {
	return a.lifecycle, a.policyErr
}

func (a fakeApps) ListSites(context.Context, *cloudpb.ListSitesRequest) (*cloudpb.ListSitesResponse, error) {
	return &cloudpb.ListSitesResponse{Sites: a.sites}, a.sitesErr
}

// resolve is a selection's devices among the fake's assets.
func (f *fakeRegistry) resolve(sel *cloudpb.DeviceSelection) []string {
	devices := slices.Clone(sel.GetTargetDeviceIds())
	for _, a := range f.assets {
		for _, tag := range sel.GetTargetTags() {
			if slices.Contains(a.GetTags(), tag) && !slices.Contains(devices, a.GetId()) {
				devices = append(devices, a.GetId())
			}
		}
		if slices.Contains(sel.GetTargetSiteIds(), a.GetSiteId()) && !slices.Contains(devices, a.GetId()) {
			devices = append(devices, a.GetId())
		}
	}
	return devices
}

func (f *fakeRegistry) GetDeployment(_ context.Context, in *cloudpb.GetDeploymentRequest) (*cloudpb.Deployment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.deploys[in.GetId()]; ok {
		return d, nil
	}
	return nil, status.Error(codes.NotFound, "deployment not found")
}

// The deprecated ArtifactRegistryService pair: defined only because both
// embedded servers have the names. The CLI uses DeploymentService's.
func (f *fakeRegistry) AssignDevice(context.Context, *cloudpb.SignedRequest) (*cloudpb.AssignDeviceResponse, error) {
	return nil, status.Error(codes.Unimplemented, "deprecated")
}

func (f *fakeRegistry) UnassignDevice(context.Context, *cloudpb.SignedRequest) (*cloudpb.UnassignDeviceResponse, error) {
	return nil, status.Error(codes.Unimplemented, "deprecated")
}

// registryFixture is an operator session on the dev cloud (whose custodian is
// pinned) dialed to a fake registry, with the vectors' root as its chain.
func registryFixture(t *testing.T, keys ...*cloudpb.RecipientKey) (*registryOp, *fakeRegistry) {
	t.Helper()
	v := loadRecipientVectors(t)
	root, _ := base64.StdEncoding.DecodeString(v.Root)
	session := tenantOperatorSession(t, defaultDevCloudGRPC)
	session.Certificates[0].PemCertificateChain = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root}))
	priv, err := registrykey.SessionKey(&session)
	if err != nil {
		t.Fatal(err)
	}
	session.RegistryKeyID = registrycrypto.KeyID(priv.PublicKey().Bytes()) // bound: no registration call

	fake := newFakeRegistry(t, keys...)
	// Cloud and the registry are two servers: a registry call sent to cloud
	// (or the reverse) is answered Unimplemented.
	serve := func(register func(*grpc.Server)) *grpc.ClientConn {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := grpc.NewServer()
		register(srv)
		go func() { _ = srv.Serve(lis) }()
		t.Cleanup(srv.Stop)
		conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	conn := serve(func(srv *grpc.Server) {
		cloudpb.RegisterDeploymentServiceServer(srv, fakeDeployments{fake})
		cloudpb.RegisterKeyDirectoryServiceServer(srv, fakeDirectory{fake})
		cloudpb.RegisterArtifactRegistryServiceServer(srv, fakeSecrets{reg: fake})
		cloudpb.RegisterAssetServiceServer(srv, fake)
		apps := fakeApps{fakeRegistry: fake}
		cloudpb.RegisterAppServiceServer(srv, apps)
		cloudpb.RegisterAccessServiceServer(srv, apps)
		cloudpb.RegisterRoleServiceServer(srv, apps)
		cloudpb.RegisterOrganizationServiceServer(srv, apps)
		cloudpb.RegisterUserServiceServer(srv, apps)
		cloudpb.RegisterOrganizationRealmGroupRoleServiceServer(srv, apps)
		cloudpb.RegisterSiteServiceServer(srv, apps)
	})
	reg := serve(func(srv *grpc.Server) { cloudpb.RegisterArtifactRegistryServiceServer(srv, fake) })
	prevDial := dialRegistry
	dialRegistry = func(*config.AuthConfig) (grpc.ClientConnInterface, error) { return reg, nil }
	t.Cleanup(func() { dialRegistry = prevDial })
	op, err := newRegistryOp(context.Background(), conn, &session)
	if err != nil {
		t.Fatal(err)
	}
	return op, fake
}

// publishFixture publishes an image whose two layers are the same blob.
func publishFixture(t *testing.T, op *registryOp) (string, *cloudpb.ArtifactManifest) {
	t.Helper()
	layer, err := random.Layer(200_000, "application/vnd.oci.image.layer.v1.tar+gzip")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := random.Layer(10, "application/vnd.oci.image.layer.v1.tar+gzip")
	img, err := mutate.AppendLayers(empty.Image, layer, other, layer)
	if err != nil {
		t.Fatal(err)
	}
	releaseID := uuid.NewString()
	m, err := op.publish(context.Background(), releaseID, img, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return releaseID, m
}

// Publish uploads only ciphertext that decrypts to the image's blobs under a
// content key wrapped to this machine and the custodian; the manifest is the
// image's own, each blob once.
func TestPublishUploadsCiphertextAndWrapsTheReleaseKey(t *testing.T) {
	op, fake := registryFixture(t)
	releaseID, m := publishFixture(t, op)

	calls := fake.signed(cloudpb.ArtifactRegistryService_PublishArtifact_FullMethodName)
	if len(calls) != 1 || calls[0].resource != "org/"+testOperatorTenant+"/release/"+releaseID {
		t.Fatalf("PublishArtifact calls %+v", calls)
	}
	if len(m.GetBlobs()) != 3 || len(fake.blobs) != 3 { // config + two distinct layers
		t.Fatalf("%d blobs in the manifest, %d stored", len(m.GetBlobs()), len(fake.blobs))
	}
	if m.GetChunkSize() != registrycrypto.DefaultChunkSize || m.GetKind() != cloudpb.ReleaseType_CONTAINER {
		t.Fatalf("manifest %v", m)
	}

	// Two release-scope wraps: this machine and the custodian.
	custodianID := op.custodianID
	if len(fake.wraps) != 2 || fake.wraps[0].GetRecipientKeyId() != op.keyID || fake.wraps[0].GetRecipient() != op.me ||
		fake.wraps[1].GetRecipientKind() != cloudpb.RecipientKind_RECIPIENT_KIND_CUSTODIAN || fake.wraps[1].GetRecipientKeyId() != custodianID || fake.wraps[1].GetRecipient() != "" {
		t.Fatalf("wraps %v", fake.wraps)
	}
	contentKey, err := op.contentKey(context.Background(), releaseID, m)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range m.GetBlobs() {
		var plain bytes.Buffer
		want := registrycrypto.Blob{PlaintextDigest: b.PlaintextDigest, CiphertextDigest: b.CiphertextDigest, PlaintextSize: b.PlaintextSize, CiphertextSize: b.CiphertextSize}
		if err := registrycrypto.DecryptBlob(&plain, bytes.NewReader(fake.blobs[b.CiphertextDigest]), contentKey, want, int(m.GetChunkSize())); err != nil {
			t.Fatalf("stored blob %s does not decrypt: %v", b.CiphertextDigest, err)
		}
	}
}

// Publish sends only what Cloud reports missing, and a release that already
// holds another artifact is refused (write-once): nothing more is uploaded.
func TestPublishResumesAndIsWriteOnce(t *testing.T) {
	op, fake := registryFixture(t)
	fake.missing = func(d []string) []string { return d[1:] }
	releaseID, m := publishFixture(t, op)
	if len(fake.blobs) != 2 {
		t.Fatalf("%d blobs uploaded, want the 2 missing", len(fake.blobs))
	}
	if _, ok := fake.blobs[m.GetBlobs()[0].GetCiphertextDigest()]; ok {
		t.Fatal("a blob Cloud already held was uploaded again")
	}

	img, _ := random.Image(64, 1)
	if _, err := op.publish(context.Background(), releaseID, img, t.TempDir()); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("second artifact for one release: %v", err)
	}
	if len(fake.blobs) != 2 || len(fake.wraps) != 2 {
		t.Fatalf("the refused publish uploaded %d blobs, %d wraps", len(fake.blobs), len(fake.wraps))
	}
}

// The upload carries the promised digest and size; a blob whose bytes differ
// from them is refused by the registry and the refusal reaches the caller.
func TestPutBlobRefusedOnDigestMismatch(t *testing.T) {
	op, fake := registryFixture(t)
	releaseID, m := publishFixture(t, op)
	b := proto.Clone(m.GetBlobs()[0]).(*cloudpb.EncryptedBlob)
	path := t.TempDir() + "/tampered"
	if err := os.WriteFile(path, bytes.Repeat([]byte{1}, int(b.GetCiphertextSize())), 0o600); err != nil {
		t.Fatal(err)
	}
	delete(fake.blobs, b.GetCiphertextDigest())
	if err := release.UploadBlob(context.Background(), cloudpb.NewArtifactRegistryServiceClient(op.reg), releaseID, b, path); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("tampered upload: %v", err)
	}
	if _, ok := fake.blobs[b.GetCiphertextDigest()]; ok {
		t.Fatal("tampered bytes were stored")
	}
}

func testDeploy(ctx context.Context, op *registryOp, releaseID, digest, name string, devices []string) (*cloudpb.Deployment, error) {
	m, key, err := op.openRelease(ctx, releaseID, digest)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	keys, err := op.deviceKeys(ctx, devices, nil)
	if err != nil {
		return nil, err
	}
	p := deployPlan{appID: "sh.wendy.example", releaseID: releaseID, name: name, config: `{"LOG_LEVEL":"info"}`,
		desired: cloudpb.Running_RUNNING, validity: 60 * 24 * time.Hour, deviceIDs: devices, devices: devices}
	return op.deploy(ctx, p, m, key, keys)
}

func deployErr(_ *cloudpb.Deployment, err error) error { return err }

// deployFixture publishes a release with default configuration and deploys
// it as "line-3" to the vector device.
func deployFixture(t *testing.T) (*registryOp, *fakeRegistry, string, *cloudpb.ArtifactManifest, string) {
	t.Helper()
	v := loadRecipientVectors(t)
	deviceKey, _ := vectorRecipientKey(t, v, "recipient-key-valid")
	op, fake := registryFixture(t, deviceKey)
	releaseID, m := publishFixture(t, op)
	fake.defaults[releaseID] = `{"LOG_LEVEL":"info"}`
	if err := deployErr(testDeploy(context.Background(), op, releaseID, m.GetManifestDigest(), "line-3", []string{vectorDevice})); err != nil {
		t.Fatal(err)
	}
	var depID string
	for id := range fake.deploys {
		depID = id
	}
	return op, fake, releaseID, m, depID
}

// Deploy creates a named deployment at revision 1 (CreateDeploymentV2, the
// release's defaults as its configuration) and signs each device's statement
// under DeploymentService at revision 1 with that revision's content: the
// stack's agent refuses revision 0.
func TestDeploySignsRevisionOneThroughDeploymentService(t *testing.T) {
	v := loadRecipientVectors(t)
	_, deviceKeyID := vectorRecipientKey(t, v, "recipient-key-valid")
	op, fake, releaseID, m, depID := deployFixture(t)
	if err := deployErr(testDeploy(context.Background(), op, releaseID, "sha256:"+strings.Repeat("0", 64), "other", []string{vectorDevice})); err == nil {
		t.Fatal("a release whose digest is not the pinned one was deployed")
	}
	created := fake.signed(cloudpb.DeploymentService_CreateDeploymentV2_FullMethodName)
	if len(created) != 1 || created[0].resource != "org/"+testOperatorTenant+"/release/"+releaseID {
		t.Fatalf("CreateDeploymentV2 %+v", created)
	}
	req := created[0].payload.(*cloudpb.CreateDeploymentRequest)
	if req.GetName() != "line-3" || req.GetConfigJson() != `{"LOG_LEVEL":"info"}` || req.GetRunning() != cloudpb.Running_RUNNING ||
		len(req.GetTargetDeviceIds()) != 1 || req.GetTargetDeviceIds()[0] != vectorDevice || len(req.GetTargetTags()) != 0 {
		t.Fatalf("deployment request %v", req)
	}
	if len(fake.sealed) != 1 || len(fake.wraps) != 4 {
		t.Fatalf("%d sealed keys, %d wraps", len(fake.sealed), len(fake.wraps))
	}
	s := fake.sealed[0]
	assigns := fake.signed(cloudpb.DeploymentService_AssignDevice_FullMethodName)
	device := certs.DeviceSPIFFEURI(testOperatorTenant, vectorDevice)
	if len(assigns) != 1 || assigns[0].resource != "org/"+testOperatorTenant+"/deployment/"+depID+"/device/"+vectorDevice || assigns[0].header["x5c"] == nil || assigns[0].header["kid"] != nil {
		t.Fatalf("AssignDevice %+v", assigns)
	}
	a := assigns[0].payload.(*cloudpb.DeviceAssignment)
	w := a.GetDeviceWrap()
	if a.GetRevision() != 1 || a.GetConfigJson() != `{"LOG_LEVEL":"info"}` || a.GetDevice() != device || a.GetAppId() != "sh.wendy.example" ||
		a.GetAppReleaseId() != releaseID || a.GetManifestDigest() != m.GetManifestDigest() ||
		a.GetDeploymentKeyId() != s.GetDeploymentKeyId() || a.GetDesiredState() != cloudpb.Running_RUNNING || a.GetExpiresAt() == nil ||
		w.GetRecipientKind() != cloudpb.RecipientKind_RECIPIENT_KIND_DEVICE || w.GetRecipient() != device || w.GetRecipientKeyId() != deviceKeyID ||
		w.GetScope().GetDeploymentId() != depID || w.GetScope().GetKeyId() != s.GetDeploymentKeyId() || len(w.GetEnc()) == 0 {
		t.Fatalf("statement %v", a)
	}
}

// A statement cloud lists that the operator did not ask for (another device,
// or a move) is refused and never signed; the asked-for device still is.
func TestDeployRefusesStatementsNotAskedFor(t *testing.T) {
	v := loadRecipientVectors(t)
	deviceKey, _ := vectorRecipientKey(t, v, "recipient-key-valid")
	op, fake := registryFixture(t, deviceKey)
	releaseID, m := publishFixture(t, op)
	fake.extra = []*cloudpb.PendingDeviceStatement{
		{Kind: cloudpb.PendingDeviceStatement_KIND_ASSIGN, Device: certs.DeviceSPIFFEURI(testOperatorTenant, vectorOtherDevice), Revision: 1},
		{Kind: cloudpb.PendingDeviceStatement_KIND_ASSIGN, Device: certs.DeviceSPIFFEURI(testOperatorTenant, vectorDevice), Revision: 1, ReplacesDeploymentId: uuid.NewString(), ReplacesRevision: 4},
	}
	err := deployErr(testDeploy(context.Background(), op, releaseID, m.GetManifestDigest(), "line-3", []string{vectorDevice}))
	if err == nil || !strings.Contains(err.Error(), "Cloud asked to give it the deployment, which was not asked for") || !strings.Contains(err.Error(), "Cloud asked to move it from deployment") {
		t.Fatalf("an unasked-for statement: %v", err)
	}
	if len(fake.assigned) != 1 || fake.assigned[0].GetDevice() != certs.DeviceSPIFFEURI(testOperatorTenant, vectorDevice) {
		t.Fatalf("signed %v", fake.assigned)
	}
}

// Once device keys are verified, a failed assignment leaves only that device
// pending. Resume can deliver it without re-sending the other four.
func TestDeployResumesOneFailedAssignmentOfFive(t *testing.T) {
	op, fake, releaseID := stepsFixture(t)
	ctx := context.Background()
	m, key, err := op.openRelease(ctx, releaseID, "")
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	devices := []string{vectorDevice}
	recipients, err := op.deviceKeys(ctx, devices, fake.assets)
	if err != nil {
		t.Fatal(err)
	}
	for range 4 {
		id := uuid.NewString()
		deviceKey, err := registrycrypto.KEM.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		devices = append(devices, id)
		recipients.Verified[certs.DeviceSPIFFEURI(op.org, id)] = deviceKey.PublicKey().Bytes()
	}
	plan := deployPlan{appID: "sh.wendy.example", releaseID: releaseID, name: "line-3",
		desired: cloudpb.Running_RUNNING, validity: 60 * 24 * time.Hour, deviceIDs: devices, devices: devices, config: "{}"}
	fake.rejectAssign = certs.DeviceSPIFFEURI(op.org, vectorDevice)
	d, err := op.deploy(ctx, plan, m, key, recipients)
	if err == nil || !strings.Contains(err.Error(), "device assignment refused") || len(fake.assigned) != 4 {
		t.Fatalf("assigned %d of five devices: %v", len(fake.assigned), err)
	}
	pending := fake.pending[d.GetId()]
	if len(pending) != 1 || pending[0].GetDevice() != fake.rejectAssign {
		t.Fatalf("pending assignments: %v", pending)
	}
	pendingDevice := fake.rejectAssign
	fake.rejectAssign = ""
	if err := runResume(ctx, op, plan.appID, plan.name, changeFlags{yes: true}, io.Discard, false); err != nil {
		t.Fatal(err)
	}
	if len(fake.assigned) != 5 || fake.assigned[4].GetDevice() != pendingDevice || len(fake.pending[d.GetId()]) != 0 {
		t.Fatalf("resume left %d assignments and %d pending", len(fake.assigned), len(fake.pending[d.GetId()]))
	}
}

// Rotation keeps the content key, seals it under a new deployment key and
// re-signs the named devices at the current revision; later changes use it.
func TestRotateResignsAtTheCurrentRevisionWithTheNewKey(t *testing.T) {
	op, fake, _, m, depID := deployFixture(t)
	ctx := context.Background()
	first := fake.sealed[0].GetDeploymentKeyId()
	if err := op.rotate(ctx, depID, "sh.wendy.example", nil); err == nil {
		t.Fatal("rotate re-assigned devices nobody named")
	}
	if err := op.rotate(ctx, depID, "sh.wendy.example", []string{vectorDevice}); err != nil {
		t.Fatal(err)
	}
	if len(fake.sealed) != 2 || fake.sealed[1].GetDeploymentKeyId() == first || fake.sealed[1].GetContentKeyId() != m.GetContentKeyId() {
		t.Fatalf("rotation sealed %v", fake.sealed)
	}
	if len(fake.assigned) != 2 || fake.assigned[1].GetDeploymentKeyId() != fake.sealed[1].GetDeploymentKeyId() || fake.assigned[1].GetRevision() != 1 {
		t.Fatalf("rotation re-signed %v", fake.assigned)
	}
	kd, err := op.current(ctx, depID, false)
	if err != nil || registrycrypto.KeyID(kd.key) != fake.sealed[1].GetDeploymentKeyId() {
		t.Fatalf("current key after rotation: %v", err)
	}
}

// The registry refuses a session whose cloud has no pinned custodian key,
// rather than publishing without the custodian.
func TestRegistryRefusesWithoutCustodianPin(t *testing.T) {
	for _, cloud := range []string{"cloud.example:443"} {
		session := tenantOperatorSession(t, cloud)
		if _, err := newRegistryOp(context.Background(), nil, &session); err == nil || err.Error() != "this version of wendy cannot use the app registry on "+cloud+"; update wendy and try again" {
			t.Fatalf("%s, no custodian pin: %v", cloud, err)
		}
	}
	for _, cloud := range []string{defaultDevCloudGRPC, "api.dev.wendy.dev:443", defaultProdCloudGRPC} {
		session := tenantOperatorSession(t, cloud)
		if _, err := newRegistryOp(context.Background(), nil, &session); err == nil || !strings.Contains(err.Error(), "CA chain") {
			t.Fatalf("%s, no chain: %v", cloud, err)
		}
	}
}

// The digest signed is the manifest of the release the deployment uses now:
// a change Cloud recorded before its key (release B, newest key sealed for
// A) is refused by rotate, and nothing is signed or made.
func TestSigningRefusesAKeyForAnotherRelease(t *testing.T) {
	op, fake, _, _, depID := deployFixture(t)
	releaseB, _ := publishFixture(t, op)
	fake.deploys[depID].AppReleaseId = releaseB
	n, sealed := len(fake.assigned), len(fake.sealed)
	err := op.rotate(context.Background(), depID, "sh.wendy.example", []string{vectorDevice})
	if err == nil || !strings.Contains(err.Error(), "nothing was signed") || len(fake.assigned) != n || len(fake.sealed) != sealed {
		t.Fatalf("a key for another release: %v, %d signed", err, len(fake.assigned)-n)
	}
}

// M17: device keys are fetched in batches, so neither gRPC's 4 MiB reply
// limit nor Cloud's 500 principals per call is reached on a large fleet.
func TestDeviceKeysFetchInBatches(t *testing.T) {
	v := loadRecipientVectors(t)
	deviceKey, _ := vectorRecipientKey(t, v, "recipient-key-valid")
	op, fake := registryFixture(t, deviceKey)
	devices := slices.Repeat([]string{vectorDevice}, 300)
	keys, err := op.deviceKeys(context.Background(), devices, nil)
	if err != nil || len(keys.Verified) != 1 || len(keys.Blocked) != 0 {
		t.Fatalf("deviceKeys for 300 entries: %d verified, blocked %v, error %v", len(keys.Verified), keys.Problems(), err)
	}
	if len(fake.keyCalls) != 5 || slices.Max(fake.keyCalls) > deployment.RecipientKeyBatch {
		t.Fatalf("calls %v: want 5 batches of at most %d", fake.keyCalls, deployment.RecipientKeyBatch)
	}
}

// M13: when an update's key upload failed, Cloud names the new release but
// this machine's key is for the old one. Rotate refuses and names resume,
// which makes the key; rotate then works.
func TestRotateRefusalNamesACommandThatWorks(t *testing.T) {
	op, fake, _, _, depID := deployFixture(t)
	ctx := context.Background()
	releaseB, _ := publishFixture(t, op)
	fake.wrapsErr = errors.New("registry down")
	if err := runUpdate(ctx, op, "sh.wendy.example", "line-3", changeFlags{release: releaseB, yes: true}, io.Discard, false); err == nil {
		t.Fatal("setup: update with a failed key upload succeeded")
	}
	fake.wrapsErr = nil
	err := op.rotate(ctx, depID, "sh.wendy.example", []string{vectorDevice})
	const advice = "wendy app deployment resume sh.wendy.example/line-3"
	if err == nil || !strings.Contains(err.Error(), advice) {
		t.Fatalf("rotate's refusal: %v", err)
	}
	device := certs.DeviceSPIFFEURI(testOperatorTenant, vectorDevice)
	fake.pending[depID] = []*cloudpb.PendingDeviceStatement{{Kind: cloudpb.PendingDeviceStatement_KIND_ASSIGN, DeploymentId: depID, Device: device, Revision: fake.deploys[depID].GetRevision()}}
	if err := runResume(ctx, op, "sh.wendy.example", "line-3", changeFlags{yes: true}, io.Discard, false); err != nil {
		t.Fatalf("%s: %v", advice, err)
	}
	if err := op.rotate(ctx, depID, "sh.wendy.example", []string{vectorDevice}); err != nil {
		t.Fatalf("rotate after resume: %v", err)
	}
}
