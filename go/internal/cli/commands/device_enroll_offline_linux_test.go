package commands

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/agent/usbgadget"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/linklocal"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollmentproxy"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Run with WENDY_TEST_OFFLINE_ENROLLMENT=1 on Linux with user namespaces and
// iproute2. PKI listens on the host loopback, which the board cannot reach.
func TestOfflineEnrollmentCommandOverUSB(t *testing.T) {
	const fixtureEnv = "WENDY_OFFLINE_ENROLLMENT_NAMESPACE"
	if state := os.Getenv("WENDY_OFFLINE_ENROLLMENT_AGENT"); state != "" {
		serveOfflineEnrollmentAgent(t, state)
		return
	}
	if ns := os.Getenv(fixtureEnv); ns != "" {
		for _, auto := range []bool{false, true} {
			mode := "explicit"
			if auto {
				mode = "interactive"
			}
			t.Run(mode+"/fresh IPv4", func(t *testing.T) {
				runOfflineEnrollmentCommand(t, ns, "169.254.240.2", "169.254.240.2", false, auto)
			})
			t.Run(mode+"/staged IPv6", func(t *testing.T) {
				runOfflineEnrollmentCommand(t, ns, "fe80::b%boardgadget7", "fe80::b%usbhost0", true, auto)
			})
		}
		return
	}
	if os.Getenv("WENDY_TEST_OFFLINE_ENROLLMENT") != "1" {
		t.Skip("set WENDY_TEST_OFFLINE_ENROLLMENT=1 to run the isolated USB test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "unshare", "-Urnm", "sh", "-eu", "-c", offlineEnrollmentUSBNetwork, "wendy-usb-test", os.Args[0], t.TempDir())
	output, err := cmd.CombinedOutput()
	t.Logf("%s", output)
	if err != nil {
		t.Fatal(err)
	}
}

const offlineEnrollmentUSBNetwork = `
mount --make-rprivate /
mount -t sysfs sysfs /sys
ip link set lo up
# Give the fixture PKI a public-class address only inside this host namespace.
ip addr add 203.0.113.10/32 dev lo
cp /etc/hosts "$2/hosts"
echo '203.0.113.10 pki.example.com' >> "$2/hosts"
mount --bind "$2/hosts" /etc/hosts
unshare -n sleep 90 &
board=$!
trap 'kill "$board" 2>/dev/null || true' EXIT
for attempt in $(seq 1 50); do
	if [ "$(readlink "/proc/$board/ns/net")" != "$(readlink /proc/self/ns/net)" ]; then
		break
	fi
	sleep 0.05
done
ip link add boardgadget7 type veth peer name usbhost0
ip link set boardgadget7 netns "$board"
ip link set usbhost0 up
ip address add 169.254.240.1/16 dev usbhost0 noprefixroute
ip link add otherhost type veth peer name otherpeer
ip link set otherhost up
ip link set otherpeer up
ip address add 169.254.241.1/16 dev otherhost noprefixroute
ip route add 169.254.0.0/16 dev otherhost src 169.254.241.1 metric 10
ip route add 169.254.0.0/16 dev usbhost0 src 169.254.240.1 metric 20
echo 0 > /proc/sys/net/ipv4/conf/all/rp_filter
echo 0 > /proc/sys/net/ipv4/conf/usbhost0/rp_filter
ip -6 address add fe80::a/64 dev usbhost0 nodad
nsenter -t "$board" -n ip link set lo up
nsenter -t "$board" -n ip link set boardgadget7 up
nsenter -t "$board" -n ip address add 169.254.240.2/24 dev boardgadget7
nsenter -t "$board" -n ip -6 address add fe80::b/64 dev boardgadget7 nodad
mkdir -p "$2/class" "$2/wendy/1:1.0/net/usbhost0"
printf '%s\n' 1d6b > "$2/wendy/idVendor"
printf '%s\n' 0104 > "$2/wendy/idProduct"
printf '%s\n' 'Wendy Labs Inc' > "$2/wendy/manufacturer"
ln -s "$2/wendy/1:1.0/net/usbhost0" "$2/class/usbhost0"
mount --bind "$2/class" /sys/class/net
gadget="$2/configfs/usb_gadget/wendyos_device"
mkdir -p "$gadget/functions/ncm.setup" "$gadget/configs/c.1"
echo fixture-udc > "$gadget/UDC"
echo boardgadget7 > "$gadget/functions/ncm.setup/ifname"
ln -s ../../functions/ncm.setup "$gadget/configs/c.1/ncm.setup"
mount --bind "$2/configfs" /sys/kernel/config
export WENDY_OFFLINE_ENROLLMENT_NAMESPACE="/proc/$board/ns/net"
"$1" -test.run '^TestOfflineEnrollmentCommandOverUSB$' -test.v
`

const offlineFixtureEAB = "usb-fixture"
const offlineStagedID = "fcf56094-5921-4833-9695-8a745de1fee7"

func runOfflineEnrollmentCommand(t *testing.T, ns, board, hostTarget string, staged, auto bool) {
	t.Helper()
	isolateEnrollmentTrustIntegration(t)
	isInteractiveTerminalFn = func() bool { return auto }
	choices := 0
	choice := "usb"
	oldAuthPicker := pickAuthSessionFn
	t.Cleanup(func() { pickAuthSessionFn = oldAuthPicker })
	pickAuthSessionFn = func(cfg *config.Config) (*config.AuthConfig, error) { return &cfg.Auth[0], nil }
	oldPick := pickEnrollmentNetwork
	t.Cleanup(func() { pickEnrollmentNetwork = oldPick })
	pickEnrollmentNetwork = func(string, []tui.PickerItem) (string, error) {
		choices++
		return choice, nil
	}
	t.Setenv("WENDY_NO_UPDATE_CHECK", "1")
	oldFresh := ensureFreshCertificateFn
	t.Cleanup(func() { ensureFreshCertificateFn = oldFresh })
	ensureFreshCertificateFn = func(context.Context, *config.AuthConfig) error { return nil }

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	cloudFixture := &oidcEnrollmentServer{response: &cloudpbv2.EnrollDeviceResponse{
		CredentialKind: "eab", EabKeyId: offlineFixtureEAB, EabHmacKey: strings.Repeat("ab", 32),
	}}
	if auto && !staged {
		// Cloud refuses the first name. Time at the rename prompt must not
		// count against the agent's enrollment through the proxy.
		cloudFixture.takenName = "usb-fixture"
		oldTimeout, oldPrompt := usbEnrollmentTimeout, promptDeviceNameDefault
		t.Cleanup(func() { usbEnrollmentTimeout, promptDeviceNameDefault = oldTimeout, oldPrompt })
		usbEnrollmentTimeout = 3 * time.Second
		promptDeviceNameDefault = func(string, string, string, tui.ValidateFunc) (string, error) {
			time.Sleep(usbEnrollmentTimeout + time.Second)
			return "usb-fixture-2", nil
		}
	}
	cloudListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cloud := grpc.NewServer()
	cloudpbv2.RegisterDeviceEnrollmentServiceServer(cloud, cloudFixture)
	cloudpbv2.RegisterOperatorSessionServiceServer(cloud, cloudFixture)
	go func() { _ = cloud.Serve(cloudListener) }()
	t.Cleanup(cloud.Stop)

	state := t.TempDir()
	pki := startOfflineEnrollmentPKI(t)
	auth := oidcEnrollmentAuth(t)
	auth.CloudGRPC = cloudListener.Addr().String()
	operatorKey, err := certs.ParseSigningPrivateKeyPEM([]byte(auth.Certificates[0].PemPrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	auth.Certificates[0].PemCertificate = pki.issue(t, auth.Certificates[0].PrincipalURI, operatorKey.Public(), x509.ExtKeyUsageClientAuth)
	auth.Certificates[0].PemCertificateChain = pki.caPEM
	setTempConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})
	writeOfflineFixtureFile(t, filepath.Join(state, "trust.pem"), string(pki.serverTrust))
	writeOfflineFixtureFile(t, filepath.Join(state, "ca.pem"), pki.caPEM)

	args := []string{"device", "enroll", "--acme-directory-url", pki.directory, "--device", net.JoinHostPort(hostTarget, "50051")}
	if !auto {
		args = append(args, "--offline")
	}
	var fixedPort string
	handoff := filepath.Join(state, "acme-enrollment.json")
	if staged {
		if !auto {
			fixedPort = "62040"
			args = append(args, "--offline-proxy-port", fixedPort)
		}
		bake, err := json.Marshal(map[string]string{
			"directoryURL": pki.directory, "deviceID": offlineStagedID,
			"eabKeyID": offlineFixtureEAB, "eabHMACKey": strings.Repeat("ab", 32), "cloudHost": auth.CloudGRPC,
		})
		if err != nil {
			t.Fatal(err)
		}
		writeOfflineFixtureFile(t, handoff, string(bake))
	}
	child := exec.CommandContext(ctx, "nsenter", "--net="+ns, os.Args[0], "-test.run=^TestOfflineEnrollmentCommandOverUSB$", "-test.v")
	child.Env = append(os.Environ(),
		"WENDY_OFFLINE_ENROLLMENT_AGENT="+state,
		"WENDY_OFFLINE_ENROLLMENT_ADDRESS="+board,
		"WENDY_OFFLINE_ENROLLMENT_PORT="+fixedPort,
		"WENDY_OFFLINE_ENROLLMENT_DIRECTORY="+pki.directory,
		"SSL_CERT_FILE="+filepath.Join(state, "trust.pem"),
	)
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	for {
		probe, stop := context.WithTimeout(ctx, 100*time.Millisecond)
		conn, err := linklocal.Dial(probe, net.JoinHostPort(hostTarget, "50051"))
		stop()
		if err == nil {
			conn.Close()
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for the board's USB link: %v", err)
		case <-time.After(25 * time.Millisecond):
		}
	}

	enroll := func() error {
		cmd := NewRootCmd()
		cmd.SetArgs(args)
		return cmd.ExecuteContext(ctx)
	}
	if auto {
		isInteractiveTerminalFn = func() bool { return false }
		if err := enroll(); !errors.Is(err, cloudenroll.ErrDeviceOffline) || !strings.Contains(err.Error(), "--offline") {
			t.Fatalf("script without --offline got %v", err)
		}
		isInteractiveTerminalFn = func() bool { return true }
		choice = "cancel"
		if err := enroll(); !errors.Is(err, ErrUserCancelled) {
			t.Fatalf("cancel before naming got %v", err)
		}
		if choices != 1 || cloudFixture.req != nil || cloudFixture.registered != 0 {
			t.Fatal("script or cancellation reached Cloud, or the script opened the picker")
		}
		choices = 0
		choice = "usb"
	}
	if !staged {
		args = append(args, "--name", "usb-fixture")
	}
	// A custom directory alias can be reachable while advertising operations
	// on a different host. Reject it before reserving a name or claiming EAB.
	if err := enroll(); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "canonical ACME directory URL") {
		t.Fatalf("directory alias preflight = %v", err)
	}
	if cloudFixture.req != nil || cloudFixture.registered != 0 {
		t.Fatal("directory alias created a Cloud reservation")
	}
	if _, err := os.Stat(filepath.Join(state, "acme-first-boot-attempt.json")); !os.IsNotExist(err) {
		t.Fatalf("directory alias consumed the staged attempt: %v", err)
	}
	pki.mu.Lock()
	pki.directoryAlias = false
	pki.mu.Unlock()
	var enrollErr error
	output := captureStdout(t, func() { enrollErr = enroll() })
	if enrollErr != nil {
		t.Fatal(enrollErr)
	}
	if (auto && choices != 2) || (!auto && choices != 0) {
		t.Fatalf("interactive=%v, USB choices across two enroll commands=%d", auto, choices)
	}
	cloud.GracefulStop()
	deviceID := offlineStagedID
	if staged {
		if cloudFixture.req != nil || cloudFixture.registered != 0 {
			t.Fatal("staged enrollment made a new Cloud reservation")
		}
		if _, err := os.Stat(handoff); !os.IsNotExist(err) {
			t.Fatalf("staged credential remained after enrollment: %v", err)
		}
	} else {
		deviceID = cloudFixture.req.GetDeviceId()
		if deviceID == "" || cloudFixture.registered != 1 {
			t.Fatal("fresh enrollment did not reserve a device under the operator's identity")
		}
		if want := map[bool]string{false: "usb-fixture", true: "usb-fixture-2"}[auto]; cloudFixture.req.GetName() != want {
			t.Fatalf("Cloud reserved %q, want %q", cloudFixture.req.GetName(), want)
		}
		// The fixture adopts the device ID as the asset ID.
		if !strings.Contains(output, "name: "+cloudFixture.req.GetName()+",") || !strings.Contains(output, "asset: "+deviceID+")") {
			t.Fatalf("USB enrollment did not report the reserved name and asset:\n%s", output)
		}
	}
	pki.mu.Lock()
	defer pki.mu.Unlock()
	if pki.accounts != 1 || pki.deviceID != deviceID {
		t.Fatalf("PKI registered %d accounts and issued for %q, want one account for %q", pki.accounts, pki.deviceID, deviceID)
	}
	saved, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, pin := range saved.DevicePins {
		if pin.Principal == "spiffe://wendy.sh/tenant/"+testOperatorTenant+"/device/"+deviceID {
			return
		}
	}
	t.Fatal("CLI did not save the device's verified identity")
}

func writeOfflineFixtureFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

type offlineUSBTestAgent struct{ offlineDeviceAgent }

func (offlineUSBTestAgent) GetWiFiStatus(context.Context, *agentpb.GetWiFiStatusRequest) (*agentpb.GetWiFiStatusResponse, error) {
	return &agentpb.GetWiFiStatusResponse{}, nil
}

func serveOfflineEnrollmentAgent(t *testing.T, state string) {
	t.Helper()
	directory, err := url.Parse(os.Getenv("WENDY_OFFLINE_ENROLLMENT_DIRECTORY"))
	if err != nil {
		t.Fatal(err)
	}
	if conn, err := net.DialTimeout("tcp", directory.Host, time.Second); err == nil {
		conn.Close()
		t.Fatal("board can reach PKI outside the CONNECT proxy")
	}
	address := os.Getenv("WENDY_OFFLINE_ENROLLMENT_ADDRESS")
	listener, err := net.Listen("tcp", ":50051")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	logger := zap.NewNop()
	v1 := services.NewProvisioningService(logger, state)
	handoff := filepath.Join(state, "acme-enrollment.json")
	agent := services.NewProvisioningServiceV2WithStagedACME(v1, handoff)
	caPEM, err := os.ReadFile(filepath.Join(state, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	clientRoots := x509.NewCertPool()
	if !clientRoots.AppendCertsFromPEM(caPEM) {
		t.Fatal("invalid test CA")
	}
	v1.OnProvisioned = func(leaf, chain string, key []byte) {
		pair, err := certs.TLSKeyPair(leaf, chain, string(key))
		if err != nil {
			t.Error(err)
			return
		}
		mtlsListener, err := net.Listen("tcp", net.JoinHostPort(address, "50052"))
		if err != nil {
			t.Error(err)
			return
		}
		secure := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
			MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair},
			ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientRoots,
		})))
		agentpbv2.RegisterWendyProvisioningServiceServer(secure, agent)
		go func() { _ = secure.Serve(mtlsListener) }()
	}

	// Verify that the public command advertises the requested fixed port.
	plain := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		expected := os.Getenv("WENDY_OFFLINE_ENROLLMENT_PORT")
		if ports := metadata.ValueFromIncomingContext(ctx, enrollmentproxy.PortHeader); expected != "" && len(ports) > 0 && ports[0] != expected {
			return nil, status.Errorf(codes.InvalidArgument, "proxy port is %q, want %s", ports[0], expected)
		}
		return next(ctx, req)
	}))
	agentpb.RegisterWendyAgentServiceServer(plain, offlineUSBTestAgent{})
	agentpbv2.RegisterWendyBuildServiceServer(plain, offlineDeviceAgent{})
	agentpbv2.RegisterWendyDeviceInfoServiceServer(plain, &acmeProvisioningServer{info: &agentpbv2.GetDeviceInfoResponse{}})
	agentpbv2.RegisterWendyProvisioningServiceServer(plain, agent)
	go agent.ApplyACMEEnrollmentFile(t.Context(), handoff)
	if err := plain.Serve(usbgadget.ObserveIngress(listener)); err != nil {
		t.Fatal(err)
	}
}

type offlineEnrollmentPKI struct {
	ca          *x509.Certificate
	key         *ecdsa.PrivateKey
	caPEM       string
	serverTrust []byte
	directory   string

	directoryAlias bool
	mu             sync.Mutex
	accounts       int
	deviceID       string
}

func startOfflineEnrollmentPKI(t *testing.T) *offlineEnrollmentPKI {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Offline enrollment fixture"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	pki := &offlineEnrollmentPKI{directoryAlias: true, ca: ca, key: key, caPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
	tenant := "/" + testOperatorTenant + "/acme/"
	var chain string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pki.mu.Lock()
		defer pki.mu.Unlock()
		w.Header().Set("Replay-Nonce", "b2ZmbGluZS1maXh0dXJl")
		reply := func(code int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(v)
		}
		fail := func(message string) { t.Error(message); http.Error(w, message, http.StatusBadRequest) }
		base := "https://" + r.Host + tenant
		switch r.Method + " " + strings.TrimPrefix(r.URL.Path, tenant) {
		case "GET directory":
			if pki.directoryAlias {
				base = strings.Replace(base, "pki.example.com", "alias.example.com", 1)
			}
			reply(200, map[string]string{"newNonce": base + "nonce", "newAccount": base + "account", "newOrder": base + "order"})
		case "HEAD nonce":
			w.WriteHeader(http.StatusOK)
		case "POST account":
			var body struct {
				ExternalAccountBinding struct{ Protected string }
			}
			if err := decodeOfflineFixtureJWS(r, &body); err != nil {
				fail("invalid ACME account request")
				return
			}
			protected, err := base64.RawURLEncoding.DecodeString(body.ExternalAccountBinding.Protected)
			var header struct{ Kid string }
			if err != nil || json.Unmarshal(protected, &header) != nil || header.Kid != offlineFixtureEAB {
				fail("wrong ACME enrollment credential")
				return
			}
			pki.accounts++
			w.Header().Set("Location", base+"account/1")
			reply(201, map[string]string{"status": "valid"})
		case "POST order":
			var body struct {
				Identifiers []struct{ Type, Value string }
			}
			if err := decodeOfflineFixtureJWS(r, &body); err != nil || len(body.Identifiers) != 1 || body.Identifiers[0].Type != "permanent-identifier" {
				fail("invalid ACME device order")
				return
			}
			pki.deviceID = body.Identifiers[0].Value
			w.Header().Set("Location", base+"order/1")
			reply(201, map[string]any{"status": "ready", "identifiers": body.Identifiers, "finalize": base + "finalize"})
		case "POST finalize":
			var body struct{ CSR string }
			if err := decodeOfflineFixtureJWS(r, &body); err != nil {
				fail("invalid ACME finalize request")
				return
			}
			csrDER, err := base64.RawURLEncoding.DecodeString(body.CSR)
			csr, parseErr := x509.ParseCertificateRequest(csrDER)
			if err != nil || parseErr != nil || csr.CheckSignature() != nil {
				fail("invalid signed device CSR")
				return
			}
			principal := "spiffe://wendy.sh/tenant/" + testOperatorTenant + "/device/" + pki.deviceID
			chain = pki.issue(t, principal, csr.PublicKey, x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth) + pki.caPEM
			w.Header().Set("Location", base+"order/1")
			reply(200, map[string]string{"status": "valid", "certificate": base + "cert/1"})
		case "GET cert/1":
			w.Header().Set("Content-Type", "application/pem-certificate-chain")
			_, _ = w.Write([]byte(chain))
		case "POST cert/1":
			http.Error(w, "PKI only serves certificates with GET", http.StatusMethodNotAllowed)
		default:
			fail("unexpected ACME request " + r.Method + " " + r.URL.Path)
		}
	}))
	server.Listener.Close()
	server.Listener, err = net.Listen("tcp4", "203.0.113.10:0")
	if err != nil {
		t.Fatal(err)
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	pki.directory = strings.Replace(server.URL, "203.0.113.10", "pki.example.com", 1) + tenant + "directory"
	pki.serverTrust = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	return pki
}

func decodeOfflineFixtureJWS(r *http.Request, out any) error {
	var jws struct{ Payload string }
	if err := json.NewDecoder(r.Body).Decode(&jws); err != nil {
		return err
	}
	payload, err := base64.RawURLEncoding.DecodeString(jws.Payload)
	if err != nil {
		return err
	}
	return json.Unmarshal(payload, out)
}

func (p *offlineEnrollmentPKI) issue(t *testing.T, principal string, key any, usages ...x509.ExtKeyUsage) string {
	t.Helper()
	uri, err := url.Parse(principal)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(int64(2 + len(usages))), NotBefore: p.ca.NotBefore, NotAfter: p.ca.NotAfter,
		URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: usages,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, p.ca, key, p.key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
