package commands

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func TestLTEStatusHistory(t *testing.T) {
	w := newSecretWorld(t)
	t.Setenv("WENDY_SECRET_STORE", "file")
	device := certs.DeviceSPIFFEURI(w.op.org, vectorDevice)
	path := filepath.Join(os.Getenv("WENDY_CONFIG_DIR"), "lte-reports.json")
	auth := config.AuthConfig{CloudGRPC: w.op.auth.CloudGRPC, OAuthIssuer: "https://issuer.test", Certificates: []config.CertificateInfo{{PrincipalURI: w.op.me}}}
	other := auth
	other.OAuthIssuer = "https://other.test"
	save := func() {
		t.Helper()
		if err := config.Save(&config.Config{Auth: []config.AuthConfig{auth, other}}); err != nil {
			t.Fatal(err)
		}
	}
	save()
	report := func(seq uint64, serial string) *cloudpb.GetLteModemResponse {
		r := &cloudpb.LteModemReport{Device: device, OrganizationId: w.op.org, IntentId: "0f8b6c1e-4d2a-4e7b-9c3f-1a2b3c4d5e6f", IntentRevision: 1, Sequence: seq, Inventory: &cloudpb.LteModemInventory{Serial: serial}}
		op := strings.TrimPrefix(cloudpb.DeviceLteService_ReportLteModem_FullMethodName, "/")
		return &cloudpb.GetLteModemResponse{Report: w.sign(device, op, device, r), ChainDer: w.fake.secrets.chain, Inventory: r.Inventory}
	}
	check := func(a *config.AuthConfig, resp *cloudpb.GetLteModemResponse, stale bool) {
		t.Helper()
		status, err := readLTEStatus(a, device, w.op.roots, resp)
		var refusal *registrycrypto.Refusal
		if stale {
			if !errors.As(err, &refusal) || refusal.Code != registrycrypto.CodeReportStale {
				t.Fatalf("expected stale report refusal, got %v", err)
			}
		} else if err != nil || !status.Verified {
			t.Fatalf("status %v: %v", status, err)
		}
	}
	current, older := report(7, "A"), report(6, "B")
	check(&auth, current, false)
	save() // Saving the sign-in again must preserve the sequence.
	check(&auth, current, false)
	check(&auth, older, true)
	check(&auth, report(7, "B"), true)
	check(&other, older, false)
	check(&auth, older, true)

	// Concurrent commands may finish in either order. The highest sequence
	// must survive, even when the earlier response arrives last.
	low, high := report(8, "A"), report(9, "A")
	done := make(chan error, 1)
	go func() {
		_, err := readLTEStatus(&auth, device, w.op.roots, low)
		done <- err
	}()
	check(&auth, high, false)
	var refusal *registrycrypto.Refusal
	if err := <-done; err != nil && (!errors.As(err, &refusal) || refusal.Code != registrycrypto.CodeReportStale) {
		t.Fatal(err)
	}
	check(&auth, low, true)

	if err := newAuthLogoutCmd().Execute(); err != nil {
		t.Fatal(err)
	}
	if _, err := readLTEStatus(&auth, device, w.op.roots, current); err == nil {
		t.Fatal("accepted a late response after logout")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("history after logout: %v", err)
	}
	save()
	check(&auth, older, false)
	if err := os.WriteFile(path, []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readLTEStatus(&auth, device, w.op.roots, current); err == nil {
		t.Fatal("ignored corrupt report history")
	}
}
