package sessionbroker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/netmesh/carriers"
	"github.com/wendylabsinc/wendy/go/internal/cli/operatormesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshappstream"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperator"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// encoding/json can expand one valid URI byte (for example &) to six bytes.
const operatorJSONPrincipalBytes = 6 * meshoperator.MaxPrincipalBytes
const operatorRecipeBytes = operatorJSONPrincipalBytes + 4096
const operatorStateBytes = 4*operatorJSONPrincipalBytes + 4096

// OperatorSpec is a non-secret recipe. Credentials remain in the selected
// persistent profile. One context belongs to an exact operator principal and
// that profile's persisted endpoint instance, independently of its first hop.
type OperatorSpec struct {
	Version      int    `json:"version"`
	Disconnected bool   `json:"disconnected,omitempty"`
	Enabled      bool   `json:"enabled,omitempty"`
	Principal    string `json:"principal"`
	Session      string `json:"session,omitempty"` // Changes after disconnect to fence delayed helpers.
	Attempt      string `json:"attempt,omitempty"` // Most recent explicit connect in this session.
}

// MeshSelector is the canonical full tenant/device selector. Parsing conveys
// identity intent only; the broker's primary TLS verifier supplies trust.
func MeshSelector(device meshid.Device) string {
	return "mesh://" + device.Tenant().String() + "/" + device.UUID().String()
}
func ParseMeshSelector(text string) (meshid.Device, bool, error) {
	if !strings.HasPrefix(text, "mesh:") {
		return meshid.Device{}, false, nil
	}
	u, err := url.Parse(text)
	if err != nil || u.Scheme != "mesh" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return meshid.Device{}, true, errors.New("mesh selector must be mesh://<tenant-uuid>/<device-uuid>")
	}
	tenant, err := meshid.ParseTenant(u.Host)
	if err != nil {
		return meshid.Device{}, true, err
	}
	device, err := meshid.ParseDevice(tenant, strings.TrimPrefix(u.Path, "/"))
	if err != nil || MeshSelector(device) != text {
		return meshid.Device{}, true, errors.New("mesh selector requires canonical tenant and device UUIDs")
	}
	return device, true, nil
}
func operatorPrincipal(cert config.CertificateInfo) (meshoperator.Operator, error) {
	chain, err := certs.ParseCertsFromPEM([]byte(cert.PemCertificate))
	if err != nil || len(chain) == 0 {
		return meshoperator.Operator{}, errOperatorProfile
	}
	id, known, err := certs.IdentityFromCert(chain[0])
	if err != nil || !known {
		return meshoperator.Operator{}, errOperatorProfile
	}
	operator, err := meshoperator.ParsePrincipal(id.Principal)
	if err != nil {
		return meshoperator.Operator{}, errOperatorProfile
	}
	return operator, nil
}
func operatorExpected(device meshid.Device) certs.WendyIdentity {
	return certs.WendyIdentity{EntityType: certs.EntityAsset, EntityID: device.UUID().String(), TenantUUID: device.Tenant().String(), Principal: device.Principal()}
}
func operatorKey(principal string) string { return "operator-context:" + principal }
func (s Spec) paths(dir string) (string, string) {
	if s.Operator != nil {
		return paths(dir, s.Key, certs.WendyIdentity{})
	}
	return paths(dir, s.Key, s.Expected)
}
func (s Spec) validateOperator() error {
	recipe := s.Operator
	if recipe.Version != 2 {
		return fmt.Errorf("saved Wendy Net settings use unsupported format version %d; update the CLI or select a compatible profile", recipe.Version)
	}
	operator, err := meshoperator.ParsePrincipal(recipe.Principal)
	if err != nil {
		return err
	}
	if s.Key != operatorKey(recipe.Principal) || s.Expected != (certs.WendyIdentity{}) || s.Host != operator.Principal() || s.Addr != s.Host || s.CertFingerprint == "" {
		return errors.New("saved Wendy Net connection details do not match the selected account; check your sign-in profile and reconnect")
	}
	return nil
}
func operatorSpec(recipe OperatorSpec, cert config.CertificateInfo) (Spec, error) {
	operator, err := operatorPrincipal(cert)
	if err != nil || operator.Principal() != recipe.Principal {
		return Spec{}, errors.New("saved Wendy Net settings belong to a different sign-in identity; select the matching profile or reconnect")
	}
	s := Spec{Operator: &recipe, Key: operatorKey(recipe.Principal), Host: operator.Principal(), Addr: operator.Principal(), CertFingerprint: certificateFingerprint(cert)}
	return s, s.validate()
}

func operatorRecipePath(directory, principal string) string {
	sum := sha256.Sum256([]byte(principal))
	return filepath.Join(directory, "operator-contexts", hex.EncodeToString(sum[:])+".json")
}
func configuredOperator() (config.CertificateInfo, meshoperator.Operator, error) {
	cfg, err := loadConfig()
	if err != nil {
		return config.CertificateInfo{}, meshoperator.Operator{}, err
	}
	auth, err := config.ResolveAuth(cfg, "", nil)
	if err != nil {
		return config.CertificateInfo{}, meshoperator.Operator{}, err
	}
	if len(auth.Certificates) == 0 {
		return config.CertificateInfo{}, meshoperator.Operator{}, errors.New("the selected sign-in profile has no certificate for joining Wendy Net; run 'wendy auth login' for your organization")
	}
	certificate := auth.Certificates[0]
	operator, err := operatorPrincipal(certificate)
	return certificate, operator, err
}

func prepareOperatorRecipe(ctx context.Context, certificate config.CertificateInfo, recipe OperatorSpec) (*grpcclient.AgentConnection, error) {
	spec, err := operatorSpec(recipe, certificate)
	if err != nil {
		return nil, err
	}
	if !configDirOwnershipSafe() {
		return nil, errors.New("the Wendy settings directory is owned by another user; use a profile owned by your account")
	}
	directory, err := configDir()
	if err != nil {
		return nil, err
	}
	path := operatorRecipePath(directory, recipe.Principal)
	if err = ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err = writeOperatorRecipe(ctx, spec, path, recipe); err != nil {
		return nil, err
	}
	return connectOrStartOperator(ctx, spec, &certificate)
}
func writeOperatorRecipe(ctx context.Context, spec Spec, path string, recipe OperatorSpec) error {
	if !recipe.Enabled || recipe.Disconnected {
		return errOperatorDisconnected
	}
	if existing, migrated, err := readOperatorRecipeRecord(path); err == nil && !migrated && existing == recipe {
		// Reusing unchanged intent must not wait behind another command's
		// potentially slow join. The connection path rechecks stop intent.
		return nil
	}
	dir, err := brokerDir()
	if err != nil {
		return err
	}
	if err = ensurePrivateDir(dir); err != nil {
		return err
	}
	socket, _ := spec.paths(dir)
	startup, err := lockOperatorStartup(ctx, socket)
	if err != nil {
		return err
	}
	defer func() { releaseLock(startup); startup.Close() }()
	intent, err := lockOperatorFile(ctx, socket+".intent")
	if err != nil {
		return err
	}
	defer func() { releaseLock(intent); _ = intent.Close() }()
	existing, migrated, err := readOperatorRecipeRecord(path)
	if os.IsNotExist(err) || (err == nil && (!existing.Enabled || existing.Disconnected)) {
		return errOperatorDisconnected
	}
	if err != nil {
		return err
	}
	if !sameOperatorRecipe(existing, recipe) {
		return errors.New("your Wendy Net connection settings changed while this command was running; retry the command")
	}
	if migrated {
		return saveOperatorRecipe(path, existing)
	}
	return nil
}

func saveOperatorRecipe(path string, recipe OperatorSpec) error {
	data, err := json.Marshal(recipe)
	if err != nil {
		return err
	}
	return writePrivateFile(path, data)
}

func lockOperatorStartup(ctx context.Context, socket string) (*os.File, error) {
	return lockOperatorFile(ctx, socket+".startup")
}

func lockOperatorFile(ctx context.Context, path string) (*os.File, error) {
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return waitOperatorFile(wait, path)
}

func waitOperatorFile(wait context.Context, path string) (*os.File, error) {
	for {
		if err := wait.Err(); err != nil {
			return nil, err
		}
		file, locked, err := acquireIdentityLock(path)
		if err != nil {
			return nil, err
		}
		if locked {
			return file, nil
		}
		select {
		case <-wait.Done():
			return nil, wait.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

var errOperatorDisconnected = errors.New("this computer is disconnected from Wendy Net; run 'wendy net connect' to rejoin")

func operatorRecipeCurrent(spec Spec) error {
	directory, err := configDir()
	if err != nil {
		return err
	}
	current, err := readEnabledOperatorRecipe(operatorRecipePath(directory, spec.Operator.Principal))
	if err != nil {
		return err
	}
	if !sameOperatorRecipe(current, *spec.Operator) {
		return errors.New("your Wendy Net connection settings changed while this command was running; retry the command")
	}
	return nil
}

func readEnabledOperatorRecipe(path string) (OperatorSpec, error) {
	recipe, err := readOperatorRecipe(path)
	if os.IsNotExist(err) || (err == nil && (!recipe.Enabled || recipe.Disconnected)) {
		return recipe, errOperatorDisconnected
	}
	return recipe, err
}

func readOperatorRecipe(path string) (OperatorSpec, error) {
	recipe, _, err := readOperatorRecipeRecord(path)
	return recipe, err
}

// readOperatorRecipeRecord also reports whether the on-disk format needs rewriting.
func readOperatorRecipeRecord(path string) (OperatorSpec, bool, error) {
	var recipe OperatorSpec
	if err := validatePrivateFile(path, false); err != nil {
		return recipe, false, err
	}
	file, err := os.Open(path)
	if err != nil {
		return recipe, false, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, operatorRecipeBytes+1))
	if err != nil {
		return recipe, false, err
	}
	if len(data) > operatorRecipeBytes {
		return recipe, false, errors.New("saved Wendy Net settings exceed the supported size limit")
	}
	err = json.Unmarshal(data, &recipe)
	migrated := err == nil && recipe.Version == 1
	if migrated {
		// Pinned version-1 contexts stayed enabled independently of the
		// Enabled bit. Preserve that participation intent while discarding
		// their first-hop selection. Automatic contexts retain their idle policy.
		var legacy struct {
			Automatic bool `json:"automatic"`
		}
		if err := json.Unmarshal(data, &legacy); err != nil {
			return recipe, false, err
		}
		recipe.Enabled = recipe.Enabled || !legacy.Automatic
		recipe.Version = 2
	}
	return recipe, migrated, err
}

// ConnectOperator resolves an explicit target through the selected operator
// context. A remote target authenticates independently over its native agent
// TLS connection; the adjacent peer continues to reuse attachment TLS.
func ConnectOperator(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	device, matched, err := ParseMeshSelector(selector)
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, errors.New("not a mesh selector")
	}
	certificate, operator, err := configuredOperator()
	if err != nil {
		return nil, err
	}
	if device.Tenant() != operator.Tenant() {
		return nil, errors.New("the selected mesh device belongs to a different organization; switch to its sign-in profile")
	}
	directory, err := configDir()
	if err != nil {
		return nil, err
	}
	recipe, err := readEnabledOperatorRecipe(operatorRecipePath(directory, operator.Principal()))
	if err != nil {
		return nil, err
	}
	spec, err := operatorSpec(recipe, certificate)
	if err != nil {
		return nil, err
	}
	return connectOperatorBroker(ctx, spec, &certificate, true, device)
}

var launchOperatorBroker = startSpec

func connectOrStartOperator(ctx context.Context, spec Spec, certificate *config.CertificateInfo) (*grpcclient.AgentConnection, error) {
	return connectOperatorBroker(ctx, spec, certificate, true)
}

func connectOperatorBroker(ctx context.Context, spec Spec, certificate *config.CertificateInfo, allowStart bool, targets ...meshid.Device) (*grpcclient.AgentConnection, error) {
	return connectBroker(ctx, spec, allowStart, func(ctx context.Context, dir string) (*grpcclient.AgentConnection, error) {
		return connectOperatorProxy(ctx, dir, spec, certificate, targets...)
	})
}

var errOperatorCredentialsChanged = errors.New("your Wendy sign-in credentials changed; retry the command")
var errOperatorProtocolChanged = errors.New("the local Wendy Net background router uses an incompatible version and must be restarted")

// DisconnectOperator withdraws the current operator's retained context and
// records that only an explicit connect may start it again. The non-secret
// recipe and installation identity remain available without implicit rejoin.
func DisconnectOperator(ctx context.Context) error {
	certificate, operator, err := configuredOperator()
	if err != nil {
		return err
	}
	directory, err := configDir()
	if err != nil {
		return err
	}
	if !configDirOwnershipSafe() {
		return errors.New("the Wendy settings directory is owned by another user; use a profile owned by your account")
	}
	brokerDirectory, err := brokerDir()
	if err != nil {
		return err
	}
	if err := ensurePrivateDir(brokerDirectory); err != nil {
		return err
	}
	socket, _ := paths(brokerDirectory, operatorKey(operator.Principal()), certs.WendyIdentity{})
	// Do not wait for startup: the connecting command holds that lock while a
	// first handshake can take a minute. Publish stop intent now; the joining
	// owner watches it and cancels its handshake. Hold this short intent lock
	// through shutdown so a concurrent explicit connect linearizes afterward.
	intent, err := lockOperatorFile(ctx, socket+".intent")
	if err != nil {
		return err
	}
	defer func() { releaseLock(intent); _ = intent.Close() }()
	path := operatorRecipePath(directory, operator.Principal())
	recipe, err := readOperatorRecipe(path)
	if os.IsNotExist(err) {
		recipe = OperatorSpec{Version: 2, Principal: operator.Principal()}
	} else if err != nil {
		return err
	}
	spec, err := operatorSpec(recipe, certificate)
	if err != nil {
		return err
	}
	return stopOperator(ctx, path, recipe, spec)
}

// Caller holds the intent lock through owner shutdown.
func stopOperator(ctx context.Context, path string, recipe OperatorSpec, spec Spec) error {
	recipe.Disconnected = true
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	if err := saveOperatorRecipe(path, recipe); err != nil {
		return err
	}
	return disconnectOperatorSpec(ctx, spec)
}
func disconnectOperatorSpec(ctx context.Context, spec Spec) error {
	dir, err := brokerDir()
	if err != nil {
		return err
	}
	if !configDirOwnershipSafe() {
		return errors.New("the Wendy settings directory is owned by another user; use a profile owned by your account")
	}
	if err = ensurePrivateDir(dir); err != nil {
		return err
	}
	socket, state := spec.paths(dir)
	until, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		// State may not exist yet while the owner is still doing its first TLS
		// handshake. Keep joining that owner; remove only this context's IPC paths.
		if err = os.Remove(state); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err = os.Remove(socket); err != nil && !os.IsNotExist(err) {
			return err
		}
		file, locked, err := acquireIdentityLock(socket)
		if err != nil {
			return err
		}
		if locked {
			releaseLock(file)
			file.Close()
			return nil
		}
		select {
		case <-until.Done():
			return until.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ReadOperatorStatus only probes an existing local broker. Unlike a normal
// connection, this must never launch or replace a helper to obtain a result.
func ReadOperatorStatus(ctx context.Context) (grpcclient.OperatorCarrierStatus, error) {
	var empty grpcclient.OperatorCarrierStatus
	certificate, operator, err := configuredOperator()
	if err != nil {
		return empty, err
	}
	if !configDirOwnershipSafe() {
		return empty, errors.New("the Wendy settings directory is owned by another user")
	}
	directory, err := configDir()
	if err != nil {
		return empty, err
	}
	recipe, err := readEnabledOperatorRecipe(operatorRecipePath(directory, operator.Principal()))
	if err != nil {
		return empty, err
	}
	spec, err := operatorSpec(recipe, certificate)
	if err != nil {
		return empty, err
	}
	dir, err := brokerDir()
	if err != nil {
		return empty, err
	}
	if err = validatePrivateDir(dir); err == nil {
		var client *grpcclient.AgentConnection
		client, err = connectOperatorProxy(ctx, dir, spec, &certificate)
		if err == nil {
			defer client.Close()
			return client.OperatorCarrierStatus, nil
		}
	}
	if os.IsNotExist(err) {
		return empty, errors.New("this computer’s Wendy Net service is not running or is still starting. Run 'wendy net connect' to start it.")
	}
	return empty, err
}

func connectOperatorProxy(ctx context.Context, dir string, spec Spec, certificate *config.CertificateInfo, targets ...meshid.Device) (*grpcclient.AgentConnection, error) {
	socket, statePath := spec.paths(dir)
	if err := validatePrivateFile(socket, true); err != nil {
		return nil, err
	}
	if err := validatePrivateFile(statePath, false); err != nil {
		return nil, err
	}
	file, err := os.Open(statePath)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(file, operatorStateBytes+1))
	file.Close()
	if readErr != nil {
		return nil, readErr
	}
	if len(data) > operatorStateBytes {
		return nil, errors.New("the local Wendy Net background router returned connection details larger than the supported limit")
	}
	var state stateFile
	if json.Unmarshal(data, &state) == nil && state.Spec.Operator != nil && state.Spec.Key == spec.Key && state.Spec.Operator.Principal == spec.Operator.Principal && state.IPCVersion != operatorIPCVersion {
		// Drain an older broker before replacing its saved first-hop policy.
		return nil, errOperatorProtocolChanged
	}
	if json.Unmarshal(data, &state) == nil && state.Spec.Operator != nil && sameOperatorRecipe(*state.Spec.Operator, *spec.Operator) && state.Spec.Key == spec.Key && state.Spec.CertFingerprint != spec.CertFingerprint {
		return nil, errOperatorCredentialsChanged
	}
	if json.Unmarshal(data, &state) != nil || state.Spec.Operator == nil || !sameOperatorRecipe(*state.Spec.Operator, *spec.Operator) || state.Spec.Expected != spec.Expected || state.Spec.CertFingerprint != spec.CertFingerprint || state.Spec.Key != spec.Key {
		return nil, errors.New("the local Wendy Net background router is using a different sign-in identity; check the selected profile and reconnect")
	}
	if state.IPCVersion != operatorIPCVersion {
		return nil, errOperatorProtocolChanged
	}
	if err := state.checkBuild(); err != nil {
		return nil, err
	}
	host, expected := spec.Host, spec.Expected
	var options []grpc.DialOption
	timeout := healthTimeout
	if len(targets) > 0 {
		host, expected = MeshSelector(targets[0]), operatorExpected(targets[0])
		options = operatorTargetOptions(host)
	}
	client, err := grpcclient.ConnectSessionProxy(ctx, socket, host, host, certificate, expected, options...)
	if err != nil {
		return nil, err
	}
	probe, cancel := context.WithTimeout(ctx, timeout)
	request, reply := rawMessage{}, rawMessage{}
	var header metadata.MD
	err = client.Conn.Invoke(probe, operatorContextMethod, &request, &reply, grpc.ForceCodec(rawCodec{}), grpc.MaxCallRecvMsgSize(operatorContextBytes), grpc.Header(&header))
	cancel()
	if err == nil {
		err = state.checkResponse(header)
	}
	var observation operatorContextStatus
	if err == nil && (json.Unmarshal(reply, &observation) != nil || observation.Version != operatorIPCVersion || observation.Principal != spec.Operator.Principal) {
		err = errors.New("the local Wendy Net background router returned connection details for a different account or version")
	}
	if err != nil {
		client.Close()
		return nil, err
	}
	// Secondary registry/image connections share this exact context. The broker
	// rechecks the selected device's live route; registry TLS stays end to end.
	client.RegistryDialer = func(ctx context.Context, port int) (net.Conn, error) {
		return openOperatorTCP(ctx, client.Conn, host, port, nil)
	}
	// A different CLI build may supply newer codes. Forward only recognized
	// reasons for unavailable local carriers, never raw backend text.
	for name, reason := range observation.CarrierReasons {
		if !slices.Contains(observation.UnavailableCarriers, name) || carriers.ReasonDetail(reason) == "" {
			delete(observation.CarrierReasons, name)
		}
	}
	client.OperatorCarrierStatus = observation.OperatorCarrierStatus
	client.OperatorMeshTarget, _, _ = ParseMeshSelector(host)
	client.AppDialer = func(ctx context.Context, port uint16) (net.Conn, error) {
		return meshappstream.Dial(ctx, client.Conn, port)
	}
	client.Reconnect = func(ctx context.Context) (*grpcclient.AgentConnection, error) { return ConnectOperator(ctx, host) }
	return client, nil
}

var openOperatorSession = operatormesh.Open

func runOperator(ctx context.Context, dir string, spec Spec, idleTTL time.Duration) error {
	selected, err := configuredOperatorCertificate(spec)
	if err != nil {
		return err
	}
	directory, err := configDir()
	if err != nil {
		return err
	}
	owner, cancel := context.WithCancel(ctx)
	defer cancel()
	joining, stopWatching := context.WithCancel(owner)
	intentDone := watchOperatorRecipe(joining, spec, cancel)
	defer func() { stopWatching(); <-intentDone }()
	attachment := &operatorAttachment{directory: directory, spec: spec, certificate: selected}
	initial, err := attachment.open(owner)
	stopWatching()
	<-intentDone
	if err != nil {
		return err
	}
	if err := operatorRecipeCurrent(spec); err != nil {
		initial.session.Close()
		return err
	}
	attachment.replace(initial)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runOperatorAttachment(owner, cancel, func() error { return attachment.run(owner) })
	}()
	defer func() { cancel(); <-finished }()
	remotes := newOperatorTargets(initial.session, nil, selected, directory, spec)
	remotes.currentAdjacent = attachment.adjacent
	remotes.carrierStatus = func() grpcclient.OperatorCarrierStatus {
		current, err := attachment.snapshot()
		if err != nil {
			return grpcclient.OperatorCarrierStatus{}
		}
		return current.session.CarrierStatus()
	}
	remotes.localSnapshot = func() localmesh.NodeSnapshot {
		current, err := attachment.snapshot()
		if err != nil {
			return localmesh.NodeSnapshot{}
		}
		return current.session.Snapshot()
	}
	remotes.packetDial = attachment.DialContext
	remotes.appDial = attachment.DialAppTLS
	remotes.internetOpen = attachment.OpenInternet
	defer remotes.Close()
	return serveResolvedLocal(owner, dir, spec, nil, idleTTL, func() bool {
		if host := embeddedHost.Load(); host != nil && host.active.Load() {
			return true // The foreground app owns the routing lease.
		}
		if latest, err := readOperatorRecipe(operatorRecipePath(directory, spec.Operator.Principal)); err == nil && sameOperatorRecipe(latest, *spec.Operator) && latest.Enabled {
			return true
		}
		current, err := attachment.snapshot()
		return err == nil && current.session.HasRecentTransit(DefaultIdleTTL)
	}, remotes.Resolve, remotes.localManagement, true)
}

// The initial TLS/agent join happens before IPC publication. Observe explicit
// stop intent during that phase. After joining, normal IPC unpublication owns
// shutdown; the extra polling driver is stopped and joined before publication.
func watchOperatorRecipe(ctx context.Context, spec Spec, cancel context.CancelFunc) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := operatorRecipeCurrent(spec); err != nil {
					noteOperatorExit(ctx, "intent_changed", err)
					cancel()
					return
				}
			}
		}
	}()
	return done
}

// Routing intent stays on private local IPC and is removed before forwarding.
func operatorTargetOptions(selector string) []grpc.DialOption {
	selected := func(ctx context.Context) context.Context {
		md, _ := metadata.FromOutgoingContext(ctx)
		md = md.Copy()
		md.Set(operatorTargetHeader, selector)
		return metadata.NewOutgoingContext(ctx, md)
	}
	return []grpc.DialOption{
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			return invoke(selected(ctx), method, req, reply, cc, opts...)
		}),
		grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, stream grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			return stream(selected(ctx), desc, cc, method, opts...)
		}),
	}
}

// Enabled is local routing intent, not carrier identity or an authorization.
func sameOperatorRecipe(a, b OperatorSpec) bool {
	a.Enabled, b.Enabled = false, false
	a.Attempt, b.Attempt = "", ""
	return a == b
}
