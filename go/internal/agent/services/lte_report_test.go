package services

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

const (
	lteDeviceA = "spiffe://wendy.sh/tenant/11111111-1111-4111-8111-111111111111/device/7c1d3e5f-2a4b-4c6d-8e9f-0a1b2c3d4e5f"
	lteDeviceB = "spiffe://wendy.sh/tenant/22222222-2222-4222-8222-222222222222/device/9d8c7b6a-5f4e-4d3c-8b2a-1f0e9d8c7b6a"
)

type lteFakeCloud struct {
	onReport func(*cloudpbv2.SignedRequest) error
	calls    int
}

func (c *lteFakeCloud) ReportLteModem(_ context.Context, in *cloudpbv2.SignedRequest, _ ...grpc.CallOption) (*cloudpbv2.ReportLteModemResponse, error) {
	c.calls++
	return &cloudpbv2.ReportLteModemResponse{}, c.onReport(in)
}

func (c *lteFakeCloud) GetLteModem(context.Context, *cloudpbv2.GetLteModemRequest, ...grpc.CallOption) (*cloudpbv2.GetLteModemResponse, error) {
	return nil, errors.New("unused")
}

type lteNopCloser struct{}

func (lteNopCloser) Close() error { return nil }

// lteEnroll makes principal's encryption key and a bound store in dir, and
// switches lte (and r) to it.
func lteEnroll(t *testing.T, dir, principal string, lte *LTE, r *LTEReporter) *LTEStore {
	t.Helper()
	if _, err := loadOrCreateDeviceEncryptionKey(zap.NewNop(), dir, principal); err != nil {
		t.Fatal(err)
	}
	keyPEM, err := certs.GenerateMLDSAKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	r.UpdateIdentity("https://cloud.test", leafFor(t, keyPEM, principal), keyPEM, "")
	s := lte.Store()
	if s == nil || s.Principal() != principal {
		t.Fatalf("no store for %s", principal)
	}
	if _, err := s.ApplyIntent(lteIntent, 1, []byte(lteFactory), []byte("readers"), false); err != nil {
		t.Fatal(err)
	}
	return s
}

func lteTestReporter(t *testing.T, dir string, cloud *lteFakeCloud) (*LTE, *LTEReporter) {
	lte := NewLTE(dir)
	r := NewLTEReporter(zap.NewNop(), lte, nil)
	r.dial = func(string, string, string, string) (cloudpbv2.DeviceLteServiceClient, io.Closer, error) {
		return cloud, lteNopCloser{}, nil
	}
	return lte, r
}

// Enrollment A's report answer arriving after the device was reset and
// enrolled as B writes nothing: B's sealed store stays B's.
func TestLTEReportLateAnswerAfterReenrollment(t *testing.T) {
	dir := t.TempDir()
	cloud := &lteFakeCloud{}
	lte, r := lteTestReporter(t, dir, cloud)
	a := lteEnroll(t, dir, lteDeviceA, lte, r)
	var bFile []byte
	cloud.onReport = func(*cloudpbv2.SignedRequest) error {
		lte.SetPrincipal("") // the reset retires A's store, then removes its files
		if err := os.Remove(filepath.Join(dir, lteCredentialsFile)); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(dir, deviceEncryptionKeyFile))
		lteEnroll(t, dir, lteDeviceB, lte, r)
		bFile, _ = os.ReadFile(filepath.Join(dir, lteCredentialsFile))
		return nil // A's OK, late
	}
	if err := r.step(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if cloud.calls != 1 {
		t.Fatalf("%d reports sent", cloud.calls)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, lteCredentialsFile)); !bytes.Equal(got, bFile) {
		t.Fatal("A's late answer rewrote B's store")
	}
	b, err := OpenLTEStore(dir, lteDeviceB)
	if err != nil || b.State().IntentID != lteIntent {
		t.Fatalf("B's store: %v", err)
	}
	if !errors.Is(a.ReportDone(lteIntent, 1), ErrLTERetired) {
		t.Fatal("a retired store still writes")
	}
}

// A removal applied while the report is being dialed stops the send.
func TestLTEReportRemovedWhileDialing(t *testing.T) {
	dir := t.TempDir()
	cloud := &lteFakeCloud{onReport: func(*cloudpbv2.SignedRequest) error { return nil }}
	lte, r := lteTestReporter(t, dir, cloud)
	s := lteEnroll(t, dir, lteDeviceA, lte, r)
	dial := r.dial
	r.dial = func(a, b, c, d string) (cloudpbv2.DeviceLteServiceClient, io.Closer, error) {
		if err := s.Remove(lteIntent); err != nil {
			t.Fatal(err)
		}
		return dial(a, b, c, d)
	}
	if err := r.step(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if cloud.calls != 0 {
		t.Fatal("a removed binding's report was sent")
	}
}

// A report is signed only under the identity of the store's enrollment.
func TestLTEReportNeedsTheStoresIdentity(t *testing.T) {
	dir := t.TempDir()
	cloud := &lteFakeCloud{onReport: func(*cloudpbv2.SignedRequest) error { return nil }}
	lte, r := lteTestReporter(t, dir, cloud)
	s := lteEnroll(t, dir, lteDeviceA, lte, r)
	keyPEM, _ := certs.GenerateMLDSAKeyPair()
	r.mu.Lock()
	r.certPEM, r.keyPEM = leafFor(t, keyPEM, lteDeviceB), keyPEM
	r.mu.Unlock()
	if err := r.step(context.Background(), s); err == nil || cloud.calls != 0 {
		t.Fatalf("signed A's report as B: %v, %d calls", err, cloud.calls)
	}
}

// Begin refuses a password no report could seal, before saving it.
func TestLTEStoreBeginRefusesUnsealablePasswords(t *testing.T) {
	s := lteBound(t, t.TempDir())
	if _, err := s.LearnModem(lteIntent, 0, []byte("A"), false, nil); err != nil {
		t.Fatal(err)
	}
	for name, pw := range map[string][]byte{
		"257 bytes": []byte(strings.Repeat("x", 257)), "258 bytes": []byte(strings.Repeat("x", 258)),
		"NUL": []byte("pass\x00word"), "not UTF-8": {0xff, 0xfe},
	} {
		if err := s.BeginRotation(lteIntent, 1, "r-"+name, pw); !errors.Is(err, ErrLTEInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if s.State().Pending != nil {
		t.Fatal("an invalid password was saved")
	}
	if err := s.BeginRotation(lteIntent, 1, "r-ok", []byte(strings.Repeat("x", 256))); err != nil {
		t.Fatal(err)
	}
}
