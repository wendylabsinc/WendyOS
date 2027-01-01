//go:build !windows

package sessionbroker

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/agent/interceptor"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/mtls"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/netmesh"
	"github.com/wendylabsinc/wendy/go/internal/cli/netmesh/carriers"
	"github.com/wendylabsinc/wendy/go/internal/cli/operatormesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/ble/scan"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshalpn"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperator"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperatorlink"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// The router's packet path is idle during this RPC/lease test, like an idle
// kernel TUN. The broker owns the one real portable userspace endpoint.
type operatorBrokerRouterPackets struct{}

func (operatorBrokerRouterPackets) ReadPacket(ctx context.Context) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (operatorBrokerRouterPackets) Inject([]byte) error { return nil }

type operatorBrokerAgent struct {
	agentpb.UnimplementedWendyAgentServiceServer
	principal string
	calls     atomic.Int32
	held      chan struct{}
	stopped   chan struct{}
}

func (s *operatorBrokerAgent) GetAgentVersion(ctx context.Context, _ *agentpb.GetAgentVersionRequest) (*agentpb.GetAgentVersionResponse, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("missing original TLS peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || info.State.NegotiatedProtocol != meshoperatorlink.RouterALPN || len(info.State.PeerCertificates) == 0 {
		return nil, fmt.Errorf("RPC did not reuse attachment TLS")
	}
	principal, ok := certs.TenantPrincipalFromCert(info.State.PeerCertificates[0])
	if !ok || principal != s.principal {
		return nil, fmt.Errorf("operator role was not preserved")
	}
	s.calls.Add(1)
	if s.held != nil && len(metadata.ValueFromIncomingContext(ctx, "regression-hold")) != 0 {
		close(s.held)
		<-ctx.Done()
		close(s.stopped)
		return nil, ctx.Err()
	}
	return &agentpb.GetAgentVersionResponse{Version: "retained-operator", Hostname: "router.fixture"}, nil
}
func TestOperatorBrokerNormalConcurrentInvocationsRenewAndIdle(t *testing.T) {
	for _, algorithm := range []string{"P256", "MLDSA65", "P256-process"} {
		t.Run(algorithm, func(t *testing.T) { operatorBrokerNormal(t, algorithm, false) })
	}
}
func TestOperatorBrokerNormalLongOpaquePrincipal(t *testing.T) {
	for _, mode := range []string{"P256-long", "P256-long-escaped"} {
		t.Run(mode, func(t *testing.T) { operatorBrokerNormal(t, mode, false) })
	}
}
func TestOperatorBrokerLegacyPinnedRecipeUsesDiscovery(t *testing.T) {
	operatorBrokerNormal(t, "P256-legacy", false)
}
func TestOperatorBrokerLegacyPinnedPassiveDiscoveryKeepsEnabled(t *testing.T) {
	operatorBrokerNormal(t, "P256-legacy-passive", false)
}
func TestOperatorBrokerEnableAutomaticKeepsExistingOwner(t *testing.T) {
	operatorBrokerNormal(t, "P256-enable", false)
}
func TestOperatorConnectReplacesObsoleteBrokerOnce(t *testing.T) {
	operatorBrokerNormal(t, "P256-upgrade", false)
}

func TestOperatorCarrierStartsBeforeDevicePowersOn(t *testing.T) {
	operatorBrokerNormal(t, "P256-late-peer", false)
}

func TestOperatorPeerAvailableDuringCarrierStartup(t *testing.T) {
	operatorBrokerNormal(t, "P256-early-peer", false)
}

func TestOperatorBluetoothDeniedWithWorkingLAN(t *testing.T) {
	operatorBrokerNormal(t, "P256-denied-ble", false)
}

func TestOperatorSlowBluetoothDoesNotBlockLAN(t *testing.T) {
	operatorBrokerNormal(t, "P256-slow-ble", false)
}

func TestOperatorTimeoutStopsPartialCarrierStartup(t *testing.T) {
	operatorBrokerNormal(t, "P256-start-timeout", false)
}

func TestOperatorStopsWhenEveryCarrierFails(t *testing.T) {
	operatorBrokerNormal(t, "P256-no-carriers", false)
}

func TestOperatorBrokerNormalAutomaticLANAttachment(t *testing.T) {
	operatorBrokerNormal(t, "P256-auto", false)
}
func TestOperatorBrokerTransitSurvivesLastCommandLease(t *testing.T) {
	operatorBrokerNormal(t, "P256-transit", false)
}

func TestOperatorBrokerNormalReconnectRetainsIPCAndEndpoint(t *testing.T) {
	operatorBrokerNormal(t, "P256-reconnect", false)
}
func TestOperatorBrokerNormalAutomaticAddressHandover(t *testing.T) {
	operatorBrokerNormal(t, "P256-roam", false)
}
func TestOperatorBrokerNormalColdNearbyPreparation(t *testing.T) {
	operatorBrokerNormal(t, "P256-nearby", false)
}
func TestOperatorBrokerNormalColdDiscoveryKeepsFirstRecipeAcrossPaths(t *testing.T) {
	operatorBrokerNormal(t, "P256-nearby-paths", false)
}
func TestOperatorBrokerNormalExplicitDisconnectJoins(t *testing.T) {
	operatorBrokerNormal(t, "P256", true)
}

// A separate process isolates the application's in-memory transport selection
// from the existing desktop socket tests, while exercising the same full router,
// TLS admission, management RPCs, directory and profile pinning.
func TestOperatorBrokerEmbeddedHost(t *testing.T) {
	if mode := os.Getenv("WENDY_EMBEDDED_BROKER_TEST"); mode != "" {
		if mode == "renew" {
			operatorBrokerNormal(t, "P256-embedded-renew", false)
			return
		}
		if mode == "transit" {
			operatorBrokerNormal(t, "P256-embedded-transit", false)
			return
		}
		operatorBrokerNormal(t, "P256-embedded", true)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"control", "transit", "renew"} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestOperatorBrokerEmbeddedHost$", "-test.timeout=50s")
		cmd.Env = append(os.Environ(), "WENDY_EMBEDDED_BROKER_TEST="+mode)
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			t.Fatalf("embedded broker %s: %v\n%s", mode, err, out)
		}
	}
}
func TestOperatorBrokerNormalCredentialRenewalRejoins(t *testing.T) {
	operatorBrokerNormal(t, "P256-renew", false)
}
func operatorBrokerNormal(t *testing.T, algorithm string, disconnect bool) {
	var extraSources []carriers.Source
	var fixtureSource carriers.Source
	var spare *operatorSpareFixture
	openedSessions := make(chan *operatormesh.Session, 8)
	previousOpen := openOperatorSession
	t.Cleanup(func() { openOperatorSession = previousOpen })
	openOperatorSession = func(ctx context.Context, options operatormesh.Options) (*operatormesh.Session, error) {
		options.CarrierSources = append([]carriers.Source{fixtureSource}, extraSources...)
		session, err := operatormesh.Open(ctx, options)
		if spare != nil && err == nil {
			spare.sessions <- session
		}
		if algorithm == "P256-reconnect" && err == nil {
			openedSessions <- session
		}
		return session, err
	}

	lifetime := 30 * time.Second
	if algorithm == "P256-native-restart" || algorithm == "P256-spare-recovery" {
		lifetime = 90 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), lifetime)
	defer cancel()
	now := time.Now()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "operator broker positive root"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour)}
	rootDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, rootKey.Public(), rootKey)
	if err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(rootDER)
	if err != nil {
		t.Fatal(err)
	}
	tenant, _ := meshid.ParseTenant("11111111-1111-4111-8111-111111111111")
	router, _ := meshid.ParseDevice(tenant, "22222222-2222-4222-8222-222222222222")
	principal := "spiffe://wendy.sh/tenant/" + tenant.String() + "/operator/alice%7Cbroker"
	if strings.HasPrefix(algorithm, "P256-long") {
		prefix := "spiffe://wendy.sh/tenant/" + tenant.String() + "/operator/"
		subjectByte := "s"
		if strings.HasSuffix(algorithm, "escaped") {
			subjectByte = "&"
		}
		principal = prefix + strings.Repeat(subjectByte, meshoperator.MaxPrincipalBytes-len(prefix))
	}
	issuer, issuerKey := root, rootKey
	issuerChain := [][]byte{rootDER}
	if algorithm == "P256-auto" {
		// Current native listeners can omit shared issuers during TLS. Router
		// admission still verifies the wire chain, so automatic attachments
		// must retain the intermediate rather than negotiate its omission.
		issuerKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		intermediate := *tmpl
		intermediate.SerialNumber = big.NewInt(20)
		intermediate.Subject = pkix.Name{CommonName: "operator broker intermediate"}
		der, e := x509.CreateCertificate(rand.Reader, &intermediate, root, issuerKey.Public(), rootKey)
		if e != nil {
			t.Fatal(e)
		}
		issuer, err = x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		issuerChain = [][]byte{der, rootDER}
	}
	issue := func(serial int64, principal string, key crypto.Signer, usage x509.ExtKeyUsage) (tls.Certificate, string, string) {
		uri, _ := url.Parse(principal)
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "operator broker normal leaf"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}
		if strings.Contains(principal, "/device/") {
			leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}
		}
		der, err := x509.CreateCertificate(rand.Reader, leaf, issuer, key.Public(), issuerKey)
		if err != nil {
			t.Fatal(err)
		}
		pk, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: append([][]byte{der}, issuerChain...), PrivateKey: key}, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}))
	}
	var operatorKey crypto.Signer
	if algorithm == "MLDSA65" {
		operatorKey, err = mldsa.GenerateKey(mldsa.MLDSA65())
	} else {
		operatorKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	}
	if err != nil {
		t.Fatal(err)
	}
	_, operatorPEM, operatorPrivate := issue(2, principal, operatorKey, x509.ExtKeyUsageClientAuth)
	routerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	presentation, routerPEM, routerPrivate := issue(3, router.Principal(), routerKey, x509.ExtKeyUsageServerAuth)
	rootPEM := ""
	for _, der := range issuerChain {
		rootPEM += string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	}
	certificate := config.CertificateInfo{PemCertificate: operatorPEM, PemCertificateChain: rootPEM, PemPrivateKey: operatorPrivate, PrincipalURI: principal}
	directory := shortTempDir(t)
	if strings.HasPrefix(algorithm, "P256-embedded") {
		directory = filepath.Join(t.TempDir(), strings.Repeat("ipad-container-", 10))
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if algorithm == "P256-process" || algorithm == "P256-native-restart" {
		t.Setenv("WENDY_CONFIG_DIR", directory)
	}
	oldDir, oldLoad, oldLaunch := configDir, loadConfig, launchOperatorBroker
	t.Cleanup(func() { configDir, loadConfig, launchOperatorBroker = oldDir, oldLoad, oldLaunch })
	configDir = func() (string, error) { return directory, nil }
	cfg := &config.Config{CurrentContext: "operator", Auth: []config.AuthConfig{{Name: "operator", CloudGRPC: "fixture.invalid:443", Certificates: []config.CertificateInfo{certificate}}}}
	if algorithm == "P256-process" || algorithm == "P256-native-restart" {
		if err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}
	}
	loadConfig = func() (*config.Config, error) {
		copy := *cfg
		copy.Auth = append([]config.AuthConfig(nil), cfg.Auth...)
		return &copy, nil
	}
	ingress := meshoperatorlink.NewAgentListener()
	defer ingress.Close()
	server, err := mtls.NewServer(routerPEM, rootPEM, routerPrivate, zap.NewNop(), time.Time{}, certs.Scope{TenantUUID: tenant.String()}, interceptor.OrgModeStrict)
	if err != nil {
		t.Fatal(err)
	}
	service := &operatorBrokerAgent{principal: principal}
	if algorithm == "P256-reconnect" {
		service.held, service.stopped = make(chan struct{}), make(chan struct{})
	}
	agentpb.RegisterWendyAgentServiceServer(server, service)
	serverDone := make(chan struct{})
	go func() { defer close(serverDone); _ = server.Serve(ingress) }()
	defer func() { server.Stop(); <-serverDone }()
	socket, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	listeners := []net.Listener{socket}
	var useAlternate atomic.Bool
	var browses atomic.Int32
	if algorithm == "P256-roam" || algorithm == "P256-nearby-paths" || algorithm == "P256-spare-recovery" {
		alternate, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer alternate.Close()
		listeners = append(listeners, alternate)
	}
	if algorithm == "P256-spare-recovery" {
		spare = newOperatorSpareFixture(t, router, listeners)
	}
	var transit *brokerTransitFixture
	if algorithm == "P256-transit" || algorithm == "P256-embedded-transit" {
		transit = newBrokerTransitFixture(t, ctx, tenant, rootPEM, issue)
		extraSources = []carriers.Source{transit.source}
	}
	// The first hop is a real routing participant. Joining now waits for its
	// signed route instead of probing its optional gRPC multiplexed service.
	peerCredentials, err := localmesh.NewCredentials(routerPEM, rootPEM, routerPrivate)
	if err != nil {
		t.Fatal(err)
	}
	peerNetwork, err := netmesh.NewNetwork(router)
	if err != nil {
		t.Fatal(err)
	}
	peerDirectory := t.TempDir()
	peerStore, peerState, err := localmesh.OpenDeviceStateStore(filepath.Join(peerDirectory, "routing-state.json"), router, babel.RouterIDFromRandom([6]byte{0x62, 0x72, 0x6f, 0x6b, 0x65, 0x70}))
	if err != nil {
		t.Fatal(err)
	}
	if err = peerStore.Save(peerState); err != nil {
		t.Fatal(err)
	}
	peerNode, err := localmesh.NewNodeWithNetwork(ctx, peerDirectory, peerCredentials, "first-hop fixture", 50052, peerNetwork)
	if err != nil {
		t.Fatal(err)
	}
	peerDone := make(chan struct{})
	go func() { defer close(peerDone); _ = peerNode.Run() }()
	t.Cleanup(func() { cancel(); <-peerDone; _ = peerNetwork.Close() })
	var handshakes, admitted, withdrawn atomic.Int32
	carrierSockets := make(chan net.Conn, 8)
	proofs := make(chan meshid.Device, 8)
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, Certificates: []tls.Certificate{presentation}, ClientAuth: tls.RequireAnyClientCert, NextProtos: []string{meshoperatorlink.RouterALPN}, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { handshakes.Add(1); return nil, nil }}
	if algorithm == "P256-auto" {
		meshalpn.NewCertificates(presentation, []*x509.Certificate{root}).ConfigureServer(tlsConfig)
	}
	var routes sync.WaitGroup
	acceptDone := make(chan struct{})
	serveListener := func(listener net.Listener) {
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			routes.Add(1)
			go func() {
				defer routes.Done()
				secure := tls.Server(raw, tlsConfig)
				if secure.HandshakeContext(ctx) != nil {
					raw.Close()
					return
				}
				if spare == nil {
					carrierSockets <- raw
				}
				link, err := meshoperatorlink.AcceptRouter(ctx, secure, tenant, []*x509.Certificate{root}, ingress.Deliver)
				if err != nil {
					raw.Close()
					return
				}
				admitted.Add(1)
				if spare == nil {
					proofs <- link.Peer()
				}
				defer func() { _ = link.Close(); link.Wait(); withdrawn.Add(1) }()
				cost := uint16(128)
				if spare != nil {
					cost = spare.accepted(listener, raw)
				}
				_ = peerNode.AttachOperatorRouterLink(ctx, link, cost)
			}()
		}
	}
	go func() {
		defer close(acceptDone)
		var accepting sync.WaitGroup
		for _, listener := range listeners {
			accepting.Add(1)
			go func() { defer accepting.Done(); serveListener(listener) }()
		}
		accepting.Wait()
	}()
	t.Cleanup(func() {
		cancel()
		for _, listener := range listeners {
			listener.Close()
		}
		<-acceptDone
		routes.Wait()
	})
	// Run the exact production entrypoint, also in a real detached subprocess.
	// Independent callers retain separate local IPC channels and parent EOF leases.
	var starts atomic.Int32
	var helpers sync.WaitGroup
	var leaseMu sync.Mutex
	var leases []*os.File
	launchOperatorBroker = func(spec Spec) error {
		starts.Add(1)
		if spare != nil {
			spare.specs <- spec
		}
		b, _ := json.Marshal(spec)
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		leaseMu.Lock()
		leases = append(leases, w)
		leaseMu.Unlock()
		if algorithm == "P256-process" {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestOperatorBrokerChildProcess$")
			cmd.Env = append(os.Environ(), "WENDY_OPERATOR_BROKER_CHILD="+base64.RawURLEncoding.EncodeToString(b), "WENDY_OPERATOR_BROKER_ADDRESS="+socket.Addr().String())
			cmd.ExtraFiles = []*os.File{r}
			cmd.SysProcAttr = detachedProcessAttributes()
			if err = cmd.Start(); err != nil {
				r.Close()
				w.Close()
				return err
			}
			r.Close()
			helpers.Add(1)
			go func() {
				defer helpers.Done()
				if err := cmd.Wait(); err != nil && ctx.Err() == nil {
					t.Errorf("operator helper process: %v", err)
				}
			}()
			return nil
		}
		helpers.Add(1)
		go func() {
			defer helpers.Done()
			_ = Run(ctx, base64.RawURLEncoding.EncodeToString(b), time.Second, r)
		}()
		return nil
	}
	t.Cleanup(func() {
		cancel()
		leaseMu.Lock()
		for _, w := range leases {
			w.Close()
		}
		leaseMu.Unlock()
		helpers.Wait()
	})
	if strings.HasPrefix(algorithm, "P256-embedded") {
		EnableEmbeddedHost()
		launchOperatorBroker = func(spec Spec) error { starts.Add(1); return startSpec(spec) }
		t.Cleanup(func() { _ = SetEmbeddedActive(context.Background(), false) })
	}
	fixtureSource = func(ctx context.Context, emit func([]carriers.Candidate)) error {
		for ctx.Err() == nil {
			count := browses.Add(1)
			selected := listeners[0]
			if algorithm == "P256-nearby-paths" && count%2 == 0 {
				selected = listeners[1]
			}
			if useAlternate.Load() {
				selected = listeners[1]
			}
			emit([]carriers.Candidate{{Device: router, Transport: carriers.TCP, Address: selected.Addr().String(), Cost: 128}})
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		return ctx.Err()
	}

	if algorithm == "P256-denied-ble" {
		fixtureSource = carriers.NamedSource(carriers.TCP, func(ctx context.Context, _ func([]carriers.Candidate)) error {
			carriers.ReportSourceReady(ctx, carriers.TCP, true)
			<-ctx.Done()
			return ctx.Err()
		})
		extraSources = []carriers.Source{carriers.NamedSource(carriers.BLE, func(context.Context, func([]carriers.Candidate)) error {
			return fmt.Errorf("sensitive backend detail: %w", scan.PermissionDenied)
		})}
		client, err := EnableOperatorAutomatic(ctx, certificate, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		view, err := ReadOperatorStatus(ctx)
		if err != nil || client.CarrierReasons["ble"] != "bluetooth_permission_denied" || view.CarrierReasons["ble"] != "bluetooth_permission_denied" || !slices.Equal(view.UnavailableCarriers, []string{"ble"}) {
			t.Fatalf("connect: %+v status: %+v %v", client.OperatorCarrierStatus, view, err)
		}
		return
	}
	if algorithm == "P256-slow-ble" || algorithm == "P256-start-timeout" || algorithm == "P256-no-carriers" {
		allFailed := algorithm == "P256-no-carriers"
		stopped := make(chan string, 3)
		bluetooth := make(chan struct{})
		source := func(name string) carriers.Source {
			return carriers.NamedSource(name, func(ctx context.Context, _ func([]carriers.Candidate)) error {
				defer func() { stopped <- name }()
				if name == carriers.BLE && !allFailed {
					select {
					case <-bluetooth:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				carriers.ReportSourceReady(ctx, name, algorithm == "P256-slow-ble" && name != "usb")
				<-ctx.Done()
				return ctx.Err()
			})
		}
		fixtureSource = source(carriers.TCP)
		extraSources = []carriers.Source{source(carriers.BLE), source("usb")}
		if algorithm == "P256-slow-ble" {
			startup, stop := context.WithTimeout(ctx, 6*time.Second)
			defer stop()
			client, err := EnableOperatorAutomatic(startup, certificate, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if !slices.Equal(client.OperatorCarriers, []string{"tcp"}) || !slices.Equal(client.PendingCarriers, []string{"ble"}) || !slices.Equal(client.UnavailableCarriers, []string{"usb"}) {
				t.Fatalf("unexpected carriers: %+v", client.OperatorCarrierStatus)
			}
			view, err := ReadOperatorStatus(ctx)
			if err != nil || !slices.Equal(view.PendingCarriers, []string{"ble"}) || view.AuthenticatedPeers != 0 {
				t.Fatalf("pending local status: %+v %v", view, err)
			}
			close(bluetooth)
			spareWait(t, ctx, "late Bluetooth visible in local status", func() bool {
				view, err := ReadOperatorStatus(ctx)
				return err == nil && slices.Equal(view.OperatorCarriers, []string{"ble", "tcp"}) && len(view.PendingCarriers) == 0 && slices.Equal(view.UnavailableCarriers, []string{"usb"})
			})
			if starts.Load() != 1 {
				t.Fatalf("status relaunched broker: %d", starts.Load())
			}
			return
		}
		var want error = ErrCarrierStartupTimeout
		budget := time.Second
		if allFailed {
			want = ErrNoReadyCarrier
			budget = 10 * time.Second
		}
		startup, stop := context.WithTimeout(ctx, budget)
		defer stop()
		notified := false
		_, err := EnableOperatorAutomatic(startup, certificate, func(reason error) {
			notified = errors.Is(reason, want)
			pending, unavailable, reasons := OperatorCarrierChecks(reason)
			if reasons["usb"] != "usb_network_unavailable" {
				t.Errorf("missing USB diagnostic: %v", reasons)
			}
			if allFailed {
				if len(pending) != 0 || !slices.Equal(unavailable, []string{"ble", "tcp", "usb"}) {
					t.Errorf("failed checks: %v %v", pending, unavailable)
				}
			} else if !slices.Equal(pending, []string{"ble"}) || !slices.Equal(unavailable, []string{"tcp", "usb"}) {
				t.Errorf("timeout checks: %v %v", pending, unavailable)
			}
			if len(stopped) != 0 {
				t.Error("failure notice followed cleanup")
			}
		})
		if !notified {
			t.Fatal("missing failure notice")
		}
		if !errors.Is(err, want) || !strings.Contains(err.Error(), "Wendy Net is stopped.") {
			t.Fatalf("startup failure: %v", err)
		}
		if len(stopped) != 3 {
			t.Fatalf("returned after only %d of 3 sources stopped", len(stopped))
		}
		if _, err := PrepareOperatorAutomatic(ctx, certificate); !errors.Is(err, errOperatorDisconnected) {
			t.Fatalf("passive discovery after failed startup: %v", err)
		}
		return
	}

	if algorithm == "P256-late-peer" || algorithm == "P256-early-peer" {
		poweredOn := make(chan struct{})
		// TCP starts immediately, Bluetooth finishes later, and USB fails.
		// Connect must report both successes and can finish with USB down.
		bluetooth := make(chan struct{})
		extraSources = []carriers.Source{
			func(ctx context.Context, _ func([]carriers.Candidate)) error {
				select {
				case <-bluetooth:
					carriers.ReportSourceReady(ctx, carriers.BLE, true)
				case <-ctx.Done():
					return ctx.Err()
				}
				<-ctx.Done()
				return ctx.Err()
			},
			func(context.Context, func([]carriers.Candidate)) error { return errors.New("USB unavailable") },
		}
		discoverDevice := fixtureSource
		fixtureSource = func(ctx context.Context, emit func([]carriers.Candidate)) error {
			carriers.ReportSourceReady(ctx, carriers.TCP, true)
			defer carriers.ReportSourceReady(ctx, carriers.TCP, false)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-poweredOn:
				return discoverDevice(ctx, emit)
			}
		}
		if _, err := PrepareOperatorAutomatic(ctx, certificate); !errors.Is(err, errOperatorDisconnected) || starts.Load() != 0 {
			t.Fatalf("discovery before connect: %v, launches %d", err, starts.Load())
		}
		if algorithm == "P256-early-peer" {
			close(poweredOn)
		}
		releaseBLE := time.AfterFunc(750*time.Millisecond, func() { close(bluetooth) })
		defer releaseBLE.Stop()
		client, err := EnableOperatorAutomatic(ctx, certificate, nil)
		if err != nil {
			t.Fatal(err)
		}
		client.Close()
		if !slices.Equal(client.OperatorCarriers, []string{carriers.BLE, carriers.TCP}) || (algorithm == "P256-late-peer" && admitted.Load() != 0) {
			t.Fatalf("carrier-only startup: %v, admissions %d", client.OperatorCarriers, admitted.Load())
		}
		if algorithm == "P256-late-peer" {
			close(poweredOn)
		}
		spareWait(t, ctx, "same broker attaches when the device powers on", func() bool {
			view, err := ReadOperatorTopology(ctx)
			if err != nil {
				return false
			}
			for _, link := range view.Peers {
				if link.DeviceId == router.UUID().String() {
					view, err := ReadOperatorStatus(ctx)
					return err == nil && view.AuthenticatedPeers == 1
				}
			}
			return false
		})
		if starts.Load() != 1 {
			t.Fatalf("started %d brokers", starts.Load())
		}
		if err := DisconnectOperator(ctx); err != nil {
			t.Fatal(err)
		}
		return
	}

	if spare != nil {
		fixtureSource = spare.source
		spare.run(t, ctx, certificate, peerNetwork, service, &admitted, &withdrawn)
		return
	}
	if algorithm == "P256-native-restart" {
		operatorNativeRestartJourney(t, ctx, directory, principal, router, socket.Addr().String(), service, &admitted, &withdrawn)
		return
	}

	if strings.HasPrefix(algorithm, "P256-legacy") {
		path := operatorRecipePath(directory, principal)
		if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
			t.Fatal(err)
		}
		raw := map[string]any{"version": 1, "principal": principal, "routerAddress": "127.0.0.1:1", "routerUuid": router.UUID().String(), "transport": "tcp"}
		data, _ := json.Marshal(raw)
		if err := writePrivateFile(path, data); err != nil {
			t.Fatal(err)
		}
	}
	if view, err := ReadOperatorTopology(ctx); view != nil || !errors.Is(err, ErrUnavailable) || starts.Load() != 0 {
		t.Fatal("read-only topology started an operator context", view, err, starts.Load())
	}
	switch algorithm {
	case "P256-nearby", "P256-nearby-paths", "P256-enable", "P256-auto", "P256-roam":
		ready, err := EnableOperatorAutomatic(ctx, certificate, nil)
		if err != nil {
			t.Fatal(err)
		}
		ready.Close()
	}
	clients := make(chan *grpcclient.AgentConnection, 3)
	failures := make(chan error, 3)
	for range 3 {
		go func() {
			var client *grpcclient.AgentConnection
			var err error
			if algorithm == "P256-nearby" || algorithm == "P256-nearby-paths" {
				client, err = prepareOperatorDirectory(ctx)
			} else if algorithm == "P256-enable" || algorithm == "P256-auto" || algorithm == "P256-roam" {
				client, err = ConnectOperator(ctx, MeshSelector(router))
			} else {
				var ready *grpcclient.AgentConnection
				var enableErr error
				if algorithm == "P256-legacy-passive" {
					ready, enableErr = PrepareOperatorAutomatic(ctx, certificate)
				} else {
					ready, enableErr = EnableOperatorAutomatic(ctx, certificate, nil)
				}
				if enableErr != nil {
					err = enableErr
				} else {
					ready.Close()
					client, err = ConnectOperator(ctx, MeshSelector(router))
				}
			}
			if err != nil {
				failures <- err
			} else {
				clients <- client
			}
		}()
	}
	var connected []*grpcclient.AgentConnection
	for range 3 {
		select {
		case err := <-failures:
			t.Fatal(err)
		case client := <-clients:
			connected = append(connected, client)
		case <-ctx.Done():
			t.Fatalf("initial proxy wait: %v TLS=%d admissions=%d RPCs=%d launches=%d", ctx.Err(), handshakes.Load(), admitted.Load(), service.calls.Load(), starts.Load())
		}
	}
	for _, c := range connected {
		expectedHost := MeshSelector(router)
		if algorithm == "P256-nearby" || algorithm == "P256-nearby-paths" {
			expectedHost = principal
		}
		if c.Host != expectedHost || !c.IsSessionProxy {
			t.Fatal("normal selector did not select typed proxy")
		}
		c.Close()
	}
	if algorithm == "P256-upgrade" {
		dir, err := brokerDir()
		if err != nil {
			t.Fatal(err)
		}
		spec, err := operatorSpec(OperatorSpec{Version: 2, Principal: principal}, certificate)
		if err != nil {
			t.Fatal(err)
		}
		_, path := spec.paths(dir)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var previous stateFile
		if err := json.Unmarshal(data, &previous); err != nil {
			t.Fatal(err)
		}
		if err := previous.checkBuild(); err != nil {
			t.Fatal(err)
		}
		previous.BuildID = "older-build-with-the-same-ipc"
		data, err = json.Marshal(previous)
		if err != nil {
			t.Fatal(err)
		}
		if err := writePrivateFile(path, data); err != nil {
			t.Fatal(err)
		}
		results := make(chan error, 4)
		for range cap(results) {
			go func() {
				client, err := EnableOperatorAutomatic(ctx, certificate, nil)
				if client != nil {
					client.Close()
				}
				results <- err
			}()
		}
		for range cap(results) {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		if starts.Load() != 2 {
			t.Fatalf("got %d launches including the initial owner, want 2", starts.Load())
		}
		return
	}
	if algorithm == "P256-legacy-passive" {
		data, err := os.ReadFile(operatorRecipePath(directory, principal))
		if err != nil {
			t.Fatal(err)
		}
		var saved map[string]any
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		if saved["version"] != float64(2) || saved["routerAddress"] != nil || saved["routerUuid"] != nil {
			t.Fatalf("legacy targeting remained on disk: %s", data)
		}
	}

	// The original launching process and even its fixture parent pipe stay
	// alive; only open user IPC connections may hold this operator context.
	warm, err := ConnectOperator(ctx, MeshSelector(router))
	if err != nil {
		t.Fatal(err)
	}
	view, err := ReadOperatorTopology(ctx)
	if err != nil || view.SelfPrincipal != principal || view.SelfDeviceId == router.UUID().String() || !strings.HasPrefix(view.SelfMeshAddress, "fd45:b891:5680:") {
		t.Fatalf("local full-router topology: %v %v", view, err)
	}
	// Quiet local work plus the full node's timers must keep a live user channel, and
	// must not itself reset idle time after the final user channel closes.
	time.Sleep(1200 * time.Millisecond)
	if _, err = warm.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{}); err != nil {
		t.Fatal(err)
	}
	if algorithm == "P256-enable" {
		enabled, e := EnableOperatorAutomatic(ctx, certificate, nil)
		if e != nil {
			t.Fatal(e)
		}
		enabled.Close()
	}
	if handshakes.Load() != 1 || admitted.Load() != 1 || starts.Load() != 1 {
		t.Fatalf("warm context was not retained: TLS=%d admit=%d launches=%d", handshakes.Load(), admitted.Load(), starts.Load())
	}
	if algorithm == "P256-nearby-paths" && browses.Load() < 1 {
		t.Fatal("cold callers did not discover their retained recipe", browses.Load())
	}
	pin, err := os.ReadFile(filepath.Join(directory, "known_devices.json"))
	if err != nil || len(pin) == 0 {
		t.Fatalf("profile SPKI pin not retained: %v", err)
	}
	expectedWithdrawals := int32(1)
	if algorithm == "P256-embedded" {
		if err := SetEmbeddedActive(ctx, false); err != nil {
			t.Fatal(err)
		}
		if _, err := ConnectOperator(ctx, MeshSelector(router)); !errors.Is(err, ErrEmbeddedSuspended) {
			t.Fatalf("background admitted a new connection: %v", err)
		}
		warm.Close()
		if err := SetEmbeddedActive(ctx, true); err != nil {
			t.Fatal(err)
		}
		warm, err = ConnectOperator(ctx, MeshSelector(router))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := warm.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{}); err != nil {
			t.Fatal(err)
		}
		if starts.Load() != 2 || admitted.Load() != 2 {
			t.Fatal("resume did not rejoin through the embedded broker")
		}
		expectedWithdrawals++
	}
	var recoveredManagement *grpcclient.AgentConnection
	if algorithm == "P256-reconnect" || algorithm == "P256-roam" {
		original := <-proofs
		firstSocket := <-carrierSockets
		var session *operatormesh.Session
		var retired *grpcclient.AgentConnection
		pending := make(chan error, 1)
		if algorithm == "P256-reconnect" {
			session = <-openedSessions
			retired, err = session.AgentConnectionForPeer(ctx, router)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				_, err := warm.AgentService.GetAgentVersion(metadata.NewOutgoingContext(ctx, metadata.Pairs("regression-hold", "1")), &agentpb.GetAgentVersionRequest{})
				pending <- err
			}()
			select {
			case <-service.held:
			case <-time.After(2 * time.Second):
				t.Fatal("live management request did not reach the authenticated router")
			}
		}
		if algorithm == "P256-roam" {
			useAlternate.Store(true)
			socket.Close() // The old address no longer accepts connections.
		}
		firstSocket.Close() // Ordinary peer restart / carrier loss.
		if retired != nil {
			select {
			case err := <-pending:
				if err == nil || status.Code(err) == codes.DeadlineExceeded {
					t.Fatalf("pending management request did not fail with carrier loss: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("pending management request survived carrier loss")
			}
			select {
			case <-service.stopped:
			case <-time.After(time.Second):
				t.Fatal("remote management handler survived carrier loss")
			}
			retireCtx, stop := context.WithTimeout(ctx, time.Second)
			defer stop()
			for state := retired.Conn.GetState(); state != connectivity.Shutdown; state = retired.Conn.GetState() {
				if !retired.Conn.WaitForStateChange(retireCtx, state) {
					t.Fatal("lost carrier retained its management client")
				}
			}
		}
		// The local context probe must not depend on the original peer still
		// answering an agent RPC; it remains usable during recovery itself.
		statusUntil := time.Now().Add(800 * time.Millisecond)
		for {
			request, reply := rawMessage{}, rawMessage{}
			if err := warm.Conn.Invoke(ctx, operatorContextMethod, &request, &reply, grpc.ForceCodec(rawCodec{})); err != nil {
				t.Fatal("local context probe died with its first hop", err)
			}
			var context operatorContextStatus
			if json.Unmarshal(reply, &context) == nil && context.State == "reconnecting" {
				break
			}
			if time.Now().After(statusUntil) {
				t.Fatal("context did not expose reconnecting state")
			}
			time.Sleep(time.Millisecond)
		}
		control, err := connectedOperatorControl(ctx)
		if err != nil {
			t.Fatal("could not reuse local broker during carrier outage", err)
		}
		control.Close()
		var replacement meshid.Device
		select {
		case replacement = <-proofs:
		case <-time.After(8 * time.Second):
			t.Fatal("retained context did not reconnect")
		}
		if replacement != original {
			t.Fatal("reconnect changed the operator installation identity", original, replacement)
		}
		// Reuse this same still-open local client, rather than resolving a new
		// broker. Its next call resolves the new attachment generation.
		until := time.Now().Add(5 * time.Second)
		for {
			probe, stop := context.WithTimeout(ctx, time.Second)
			_, err = warm.AgentService.GetAgentVersion(probe, &agentpb.GetAgentVersionRequest{})
			stop()
			if err == nil {
				break
			}
			if time.Now().After(until) {
				t.Fatal("same IPC client did not recover", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if starts.Load() != 1 || handshakes.Load() != 2 || admitted.Load() != 2 {
			t.Fatal("reconnect replaced broker instead of retaining IPC", starts.Load(), handshakes.Load(), admitted.Load())
		}
		if retired != nil {
			fresh, err := session.AgentConnectionForPeer(ctx, router)
			if err != nil || fresh == retired {
				t.Fatalf("reconnected carrier reused its retired management client: %v", err)
			}
			recoveredManagement = fresh
		}
		expectedWithdrawals = 2
	}
	if algorithm == "P256-renew" || algorithm == "P256-embedded-renew" {
		// Normal issuance renews the same canonical operator without changing the
		// installation's endpoint identity or silently retaining an old credential.
		_, renewedPEM, renewedPrivate := issue(4, principal, operatorKey, x509.ExtKeyUsageClientAuth)
		fresh := certificate
		fresh.PemCertificate = renewedPEM
		fresh.PemPrivateKey = renewedPrivate
		copyConfig := *cfg
		copyConfig.Auth = append([]config.AuthConfig(nil), cfg.Auth...)
		copyConfig.Auth[0].Certificates = []config.CertificateInfo{fresh}
		cfg = &copyConfig
		next, err := ConnectOperator(ctx, MeshSelector(router))
		if err != nil {
			t.Fatal(err)
		}
		// Renewal starts a fresh broker. Its IPC endpoint is ready before
		// background carrier discovery has authenticated the router again.
		ready, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		for {
			_, err = next.AgentService.GetAgentVersion(ready, &agentpb.GetAgentVersionRequest{})
			if err == nil {
				break
			}
			if status.Code(err) != codes.Unavailable || ready.Err() != nil {
				t.Fatalf("management after credential renewal: %v", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		warm.Close()
		warm = next
		expectedWithdrawals = 2
		if handshakes.Load() != 2 || admitted.Load() != 2 || starts.Load() != 2 || withdrawn.Load() != 1 {
			t.Fatal("credential renewal did not drain then rejoin exact context", handshakes.Load(), admitted.Load(), starts.Load(), withdrawn.Load())
		}
	}
	if disconnect {
		if err := DisconnectOperator(ctx); err != nil {
			t.Fatal(err)
		}
		before := starts.Load()
		if _, err := ConnectOperator(ctx, MeshSelector(router)); !errors.Is(err, errOperatorDisconnected) {
			t.Fatalf("ordinary mesh selection undid explicit disconnect: %v", err)
		}
		if starts.Load() != before {
			t.Fatal("ordinary mesh selection restarted the disconnected broker")
		}
	}
	if transit != nil {
		transit.roundTrip(t)
	}
	warm.Close()
	if !disconnect {
		time.Sleep(1200 * time.Millisecond)
		// Both remote routers still use this actual broker Node as their only
		// path, despite every command IPC channel having been closed.
		if transit != nil {
			transit.roundTrip(t)
		}
		retained, err := connectedOperatorControl(ctx)
		if err != nil {
			t.Fatal("enabled full router expired with no local command lease", err)
		}
		retained.Close()
		if err := DisconnectOperator(ctx); err != nil {
			t.Fatal("explicit full-router disconnect", err)
		}
	}
	if transit != nil {
		transit.detached(t)
	}
	complete := make(chan struct{})
	go func() { helpers.Wait(); close(complete) }()
	select {
	case <-complete:
	case <-time.After(5 * time.Second):
		t.Fatal("full-node work retained an idle broker")
	}
	if recoveredManagement != nil && recoveredManagement.Conn.GetState() != connectivity.Shutdown {
		t.Fatal("broker shutdown retained its replacement management client")
	}
	until := time.After(5 * time.Second)
	for withdrawn.Load() != expectedWithdrawals {
		select {
		case <-until:
			t.Fatalf("server route withdrawal count=%d want%d", withdrawn.Load(), expectedWithdrawals)
		case <-time.After(10 * time.Millisecond):
		}
	}

}

// Executed only by the ordinary positive subprocess fixture. Real recipe and
// synthetic credentials are read from its isolated private test profile.
func TestOperatorBrokerChildProcess(t *testing.T) {
	openOperatorSession = func(ctx context.Context, options operatormesh.Options) (*operatormesh.Session, error) {
		options.CarrierSources = []carriers.Source{func(ctx context.Context, emit func([]carriers.Candidate)) error {
			emit([]carriers.Candidate{{Transport: carriers.TCP, Address: os.Getenv("WENDY_OPERATOR_BROKER_ADDRESS"), Cost: 128}})
			<-ctx.Done()
			return ctx.Err()
		}}
		return operatormesh.Open(ctx, options)
	}

	encoded := os.Getenv("WENDY_OPERATOR_BROKER_CHILD")
	if encoded == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := Run(ctx, encoded, time.Second, os.NewFile(3, "parent-lease")); err != nil {
		t.Fatal(err)
	}
}
