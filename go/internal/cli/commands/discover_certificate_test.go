package commands

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrykey"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

func TestDeviceListRefreshesBeforeDiscovery(t *testing.T) {
	now := time.Now()
	auth, tokens, issues := reissueTestSession(t, http.StatusOK, testOperatorTenant, now, now.Add(time.Hour))
	// A bound registry key keeps the entire refresh on the loopback fixtures.
	key, err := registrykey.SessionKey(auth)
	if err != nil {
		t.Fatal(err)
	}
	auth.RegistryKeyID = registrycrypto.KeyID(key.PublicKey().Bytes())
	if err := persistRegistryKey(auth); err != nil {
		t.Fatal(err)
	}
	oldJSON, oldRead := jsonOutput, meshDirectoryRead
	t.Cleanup(func() { jsonOutput, meshDirectoryRead = oldJSON, oldRead })
	jsonOutput = true
	reads := 0
	meshDirectoryRead = func(context.Context) (sessionbroker.OperatorDirectory, error) {
		reads++
		cfg, err := config.Load()
		if err != nil || len(cfg.Auth) != 1 || authCertExpired(&cfg.Auth[0]) || cfg.Auth[0].RefreshToken != "refresh-3" {
			t.Errorf("discovery started without a renewed certificate and rotated session (load error %v)", err)
		}
		return sessionbroker.OperatorDirectory{State: "not-connected"}, nil
	}
	cmd := newDeviceListCmd()
	cmd.SetArgs([]string{"--type", "mesh"})
	out := captureStdout(t, func() {
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Error(err)
		}
	})
	if !json.Valid([]byte(out)) || reads != 1 || tokens.Load() != 2 || issues.Load() != 1 {
		t.Fatalf("valid JSON=%v, reads=%d, token/issue requests=%d/%d", json.Valid([]byte(out)), reads, tokens.Load(), issues.Load())
	}
}

func TestDiscoverRefreshesOnlySelectedLogin(t *testing.T) {
	cfg, _ := meshReportConfig(t, "wendy")
	const principal = "spiffe://wendy.sh/tenant/" + devTenant + "/device/606f284d-a8ea-46ba-9e4e-a6403c839c8b"
	cfg.SetDevicePin("robot", 0, cfg.Auth[1].CloudGRPC, "", principal)
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	setPinCache(t)
	forbidPlaintext(t)
	// The agent requires an operator certificate issued by this test CA.
	// Only the replacement for the selected context will pass the handshake.
	issue, roots := desktopEnrollmentTestCA(t, &cfg.Auth[1])
	pair, err := issue(principal)
	if err != nil {
		t.Fatal(err)
	}
	addr := serveTLSAgent(t, &tls.Config{Certificates: []tls.Certificate{pair}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert})
	host, portText, _ := net.SplitHostPort(addr)
	port, _ := net.LookupPort("tcp", portText)

	resetAutomaticCertReissue(t)
	old := refreshDefaultCloudCertificateFn
	t.Cleanup(func() { refreshDefaultCloudCertificateFn = old })
	calls := 0
	refreshDefaultCloudCertificateFn = func(ctx context.Context, auth *config.AuthConfig) error {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("unbounded discovery refresh")
		}
		if auth.Name != "wendy" {
			t.Fatalf("refreshed %q", auth.Name)
		}
		auth.Certificates[0] = cfg.Auth[1].Certificates[0]
		return nil
	}
	if err := prepareDiscoveryCertificate(t.Context(), discovery.DiscoveryOptions{}); err != nil {
		t.Fatal(err)
	}
	updated, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || updated.CurrentContext != cfg.CurrentContext || updated.Auth[0].Certificates[0].PemCertificate != cfg.Auth[0].Certificates[0].PemCertificate {
		t.Fatal("expected one refresh without switching or renewing the other expired context")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	row, err := lanProber(ctx, models.LANDevice{Hostname: "robot.local", IPAddress: host, Port: port, IsMTLS: true})
	if err != nil || row.ProbeFailure != nil || row.AgentVersion != "setup-test" || row.PrincipalURI != principal {
		t.Fatalf("first probe: version %q, failure %+v, error %v", row.AgentVersion, row.ProbeFailure, err)
	}
}

func TestDiscoverSkipsUnrelatedRefresh(t *testing.T) {
	resetAutomaticCertReissue(t)
	old := refreshDefaultCloudCertificateFn
	t.Cleanup(func() { refreshDefaultCloudCertificateFn = old })
	refreshDefaultCloudCertificateFn = func(context.Context, *config.AuthConfig) error {
		t.Fatal("unexpected refresh")
		return nil
	}
	for _, kind := range []models.InterfaceType{models.InterfaceUSB, models.InterfaceExternal, models.InterfaceBluetooth} {
		meshReportConfig(t, "wendy")
		if err := prepareDiscoveryCertificate(t.Context(), discovery.DiscoveryOptions{Types: []models.InterfaceType{kind}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, current := range []string{"", "gmail"} {
		meshReportConfig(t, current)
		if err := prepareDiscoveryCertificate(t.Context(), discovery.DiscoveryOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDiscoverLANRefreshFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		wantIssues int32
		wantToken  string
	}{
		{"issuance unavailable", http.StatusServiceUnavailable, 1, "refresh-2"},
		{"sign-in refused", -1, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			_, tokens, issues := reissueTestSession(t, tc.status, testOperatorTenant, now, now.Add(time.Hour))
			opts := discovery.DiscoveryOptions{Types: []models.InterfaceType{models.InterfaceLAN}}
			if err := prepareDiscoveryCertificate(t.Context(), opts); err != nil {
				t.Fatalf("refresh failure stopped LAN discovery: %v", err)
			}
			if tokens.Load() != 1 || issues.Load() != tc.wantIssues {
				t.Fatalf("token/issue requests=%d/%d", tokens.Load(), issues.Load())
			}
			cfg, err := config.Load()
			if err != nil || len(cfg.Auth) != 1 || cfg.Auth[0].RefreshToken != tc.wantToken || !authCertExpired(&cfg.Auth[0]) {
				t.Fatalf("lost the latest token or replaced the certificate on failure (load error %v)", err)
			}
		})
	}
}

func TestDiscoverRefreshPropagatesPersistenceFailure(t *testing.T) {
	meshReportConfig(t, "default")
	resetAutomaticCertReissue(t)
	old := refreshDefaultCloudCertificateFn
	t.Cleanup(func() { refreshDefaultCloudCertificateFn = old })
	want := errors.New("failed saving rotated token")
	refreshDefaultCloudCertificateFn = func(context.Context, *config.AuthConfig) error {
		return certificatePersistenceError{Cause: want}
	}
	if err := prepareDiscoveryCertificate(t.Context(), discovery.DiscoveryOptions{}); !errors.Is(err, want) {
		t.Fatalf("expected persistence failure, got %v", err)
	}
}
