package agentdial

import (
	"context"
	"crypto"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/closedtest"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/localkey"
)

func newOperator(t *testing.T) crypto.Signer {
	t.Helper()
	key, err := localkey.LoadOrCreate(filepath.Join(t.TempDir(), localkey.FileName))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func closedTarget(t *testing.T) (*Dialer, Target) {
	t.Helper()
	owner := newOperator(t)
	dir := t.TempDir()
	keys, err := trustedkeys.Open(filepath.Join(dir, trustedkeys.FileName))
	if err != nil {
		t.Fatal(err)
	}
	spki, err := localkey.PublicKeyDER(owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keys.Close(spki, "owner", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := keys.SetKeylessApps(true, keys.List()[0].Fingerprint()); err != nil {
		t.Fatal(err)
	}
	d := New()
	pins := t.TempDir()
	d.OpenLocalPinStore = func() (*devicepin.Store, error) { return devicepin.OpenForLocalKeys(pins) }
	d.LocalOperatorKey = func() (crypto.Signer, error) { return owner, nil }
	return d, Target{PinKey: "board", Addr: closedtest.Start(t, dir).Addr}
}

func TestExpectedCloudAssetRejectsTrustedLocalOperator(t *testing.T) {
	d, target := closedTarget(t)
	target.Expected = &certs.WendyIdentity{OrgID: 3, EntityType: "asset", EntityID: "9"}
	conn, _, err := d.WithCerts(t.Context(), target, nil)
	if conn != nil {
		conn.Close()
		t.Fatal("accepted a local connection for a Cloud asset")
	}
	if !errors.Is(err, ErrDeviceIdentityRefused) {
		t.Fatalf("expected identity refusal, got %v", err)
	}
	store, err := d.OpenLocalPinStore()
	if err != nil {
		t.Fatal(err)
	}
	if store.Has(devicepin.LocalPinKey(target.PinKey)) {
		t.Fatal("saved a local key under the Cloud asset's name")
	}
}

func TestKeylessRetryUsesVerifiedCandidateOnly(t *testing.T) {
	d, target := closedTarget(t)
	// Establish the pin with the owner before switching to an untrusted key.
	conn, _, err := d.WithCerts(t.Context(), target, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if !d.HasSavedLocalDeviceKey(target.PinKey) {
		t.Fatal("missing local pin")
	}
	other := newOperator(t)
	d.LocalOperatorKey = func() (crypto.Signer, error) { return other, nil }
	verified := target.Addr
	target.Addr = closedtest.Start(t, t.TempDir()).Addr
	target.Candidates = []string{target.Addr, verified}
	var attempts []string
	d.ConnectPlaintext = func(ctx context.Context, addr string) (*grpcclient.AgentConnection, error) {
		attempts = append(attempts, addr)
		return grpcclient.Connect(ctx, addr)
	}
	conn, _, err = d.WithCerts(t.Context(), target, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if len(attempts) != 1 || attempts[0] != verified || !conn.NoSavedIdentity {
		t.Fatalf("expected only a keyless retry at %s, got %v", verified, attempts)
	}

	attempts = nil
	target.RequiresMTLS = true
	conn, _, err = d.WithCerts(t.Context(), target, nil)
	if conn != nil {
		conn.Close()
	}
	if conn != nil || err == nil || len(attempts) != 0 {
		t.Fatalf("mandatory mTLS returned connection %v, error %v, plaintext attempts %v", conn, err, attempts)
	}
}
