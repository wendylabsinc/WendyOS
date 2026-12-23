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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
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

type lteTestRPCs struct {
	grpc.ClientConnInterface
	report *lteFakeCloud
	secret *lteWriteCloud
}

func (c lteTestRPCs) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	var response proto.Message
	var err error
	switch method {
	case cloudpbv2.DeviceLteService_ReportLteModem_FullMethodName:
		response, err = c.report.ReportLteModem(ctx, args.(*cloudpbv2.SignedRequest), opts...)
	case cloudpbv2.DeviceSecretService_GetWriteState_FullMethodName:
		response, err = c.secret.GetWriteState(ctx, args.(*cloudpbv2.DeviceSecretWriteTarget), opts...)
	case cloudpbv2.DeviceSecretService_SetSecret_FullMethodName:
		response, err = c.secret.SetSecret(ctx, args.(*cloudpbv2.SignedRequest), opts...)
	default:
		return errors.New("unexpected LTE RPC")
	}
	if err == nil {
		proto.Merge(reply.(proto.Message), response)
	}
	return err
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
	if _, err := s.ApplyIntent(lteIntent, 1, lteFactoryRef, lteGrant, []byte("readers"), false); err != nil {
		t.Fatal(err)
	}
	return s
}

func lteTestReporter(t *testing.T, dir string, cloud *lteFakeCloud) (*LTE, *LTEReporter) {
	lte := NewLTE(dir, zap.NewNop())
	r := NewLTEReporter(zap.NewNop(), lte, nil)
	r.dial = func(string, string, string, string) (grpc.ClientConnInterface, io.Closer, error) {
		return lteTestRPCs{report: cloud}, lteNopCloser{}, nil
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
	if err := r.step(context.Background(), a, &lteReportSession{}); err != nil {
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
	r.dial = func(a, b, c, d string) (grpc.ClientConnInterface, io.Closer, error) {
		if err := s.Remove(lteIntent); err != nil {
			t.Fatal(err)
		}
		return dial(a, b, c, d)
	}
	if err := r.step(context.Background(), s, &lteReportSession{}); err != nil {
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
	if err := r.step(context.Background(), s, &lteReportSession{}); err == nil || cloud.calls != 0 {
		t.Fatalf("signed A's report as B: %v, %d calls", err, cloud.calls)
	}
}

// Begin refuses a password no report could seal, before saving it.
func TestLTEStoreBeginRefusesUnsealablePasswords(t *testing.T) {
	s := lteBound(t, t.TempDir())
	if _, err := s.LearnModem(t.Context(), lteIntent, 0, []byte("A"), false, nil); err != nil {
		t.Fatal(err)
	}
	for name, pw := range map[string][]byte{
		"257 bytes": []byte(strings.Repeat("x", 257)), "258 bytes": []byte(strings.Repeat("x", 258)),
		"NUL": []byte("pass\x00word"), "not UTF-8": {0xff, 0xfe},
	} {
		if err := s.BeginRotation(t.Context(), lteIntent, 1, "r-"+name, pw, nil); !errors.Is(err, ErrLTEInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if s.State().Pending != nil {
		t.Fatal("an invalid password was saved")
	}
	if err := s.BeginRotation(t.Context(), lteIntent, 1, "r-ok", []byte(strings.Repeat("x", 256)), nil); err != nil {
		t.Fatal(err)
	}
}

type lteWriteCloud struct {
	version        int32
	writes         [][]byte
	beforeResponse func()
	loseResponse   bool
}

func (c *lteWriteCloud) GetWriteState(context.Context, *cloudpbv2.DeviceSecretWriteTarget, ...grpc.CallOption) (*cloudpbv2.GetWriteStateResponse, error) {
	return &cloudpbv2.GetWriteStateResponse{CurrentVersion: c.version}, nil
}

func (c *lteWriteCloud) SetSecret(_ context.Context, signed *cloudpbv2.SignedRequest, _ ...grpc.CallOption) (*cloudpbv2.SetSecretResponse, error) {
	var req cloudpbv2.SetDeviceSecretRequest
	if err := proto.Unmarshal(signed.GetPayload(), &req); err != nil {
		return nil, err
	}
	c.writes = append(c.writes, bytes.Clone(signed.GetPayload()))
	v := req.GetValue()
	c.version = max(c.version, v.GetVersion())
	if c.beforeResponse != nil {
		c.beforeResponse()
	}
	if c.loseResponse {
		c.loseResponse = false
		return nil, status.Error(codes.Unavailable, "synthetic response loss")
	}
	return &cloudpbv2.SetSecretResponse{Secret: &cloudpbv2.SecretInfo{
		AppId: v.GetAppId(), Name: v.GetName(), Version: v.GetVersion(), SecretKeyId: v.GetSecretKeyId(),
	}}, nil
}

func TestLTEWritebackRetriesAndRepublishesAfterReaderRevision(t *testing.T) {
	dir := t.TempDir()
	lte, reporter := lteTestReporter(t, dir, &lteFakeCloud{})
	s := lteEnroll(t, dir, lteDeviceA, lte, reporter)
	identity, err := certs.ParseDevicePrincipal(lteDeviceA)
	if err != nil {
		t.Fatal(err)
	}
	reader := func(name string) ([]byte, *cloudpbv2.LteReader) {
		t.Helper()
		key, err := registrycrypto.KEM.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		public := key.PublicKey().Bytes()
		r := &cloudpbv2.LteReader{Principal: "spiffe://wendy.sh/tenant/" + identity.TenantUUID + "/operator/" + name, PublicKey: public, RecipientKeyId: registrycrypto.KeyID(public)}
		raw, err := proto.Marshal(&cloudpbv2.LteModemIntent{Readers: []*cloudpbv2.LteReader{r}})
		if err != nil {
			t.Fatal(err)
		}
		return raw, r
	}
	first, _ := reader("first")
	newReaders, next := reader("second")
	thirdReaders, third := reader("third")
	apply := func(store *LTEStore, rev int32, readers []byte) {
		t.Helper()
		if _, err := store.ApplyIntent(lteIntent, rev, nil, lteGrant, readers, false); err != nil {
			t.Fatal(err)
		}
	}
	apply(s, 2, first)
	if _, err := s.LearnModem(t.Context(), lteIntent, 0, []byte("A"), false, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginRotation(t.Context(), lteIntent, 1, "r1", []byte(lteNext), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRotation(t.Context(), lteIntent, 1, "r1", true, []byte("A")); err != nil {
		t.Fatal(err)
	}
	cloud := &lteWriteCloud{loseResponse: true}
	reporter.dial = func(string, string, string, string) (grpc.ClientConnInterface, io.Closer, error) {
		return lteTestRPCs{secret: cloud}, lteNopCloser{}, nil
	}
	ctx := context.Background()
	if err := reporter.writeSecret(ctx, s, &lteReportSession{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("expected the first response to be lost: %v", err)
	}
	s, err = OpenLTEStore(dir, lteDeviceA)
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.writeSecret(ctx, s, &lteReportSession{}); err != nil {
		t.Fatal(err)
	}
	if len(cloud.writes) != 2 || !bytes.Equal(cloud.writes[0], cloud.writes[1]) {
		t.Fatal("restart did not retry the same sealed payload")
	}
	confirmed := s.State()
	defer confirmed.clear()
	apply(s, 3, newReaders)
	queued := s.State()
	defer queued.clear()
	if !queued.WriteNeeded || !bytes.Equal(confirmed.WrittenSecret, queued.WrittenSecret) {
		t.Fatal("reader update discarded the last recovery reference or skipped the write")
	}
	cloud.beforeResponse = func() { apply(s, 4, thirdReaders) }
	if err := reporter.writeSecret(ctx, s, &lteReportSession{}); !errors.Is(err, ErrLTEPrecondition) {
		t.Fatalf("stale acknowledgment was not fenced: %v", err)
	}
	cloud.beforeResponse = nil
	if err := reporter.writeSecret(ctx, s, &lteReportSession{}); err != nil {
		t.Fatal(err)
	}
	st := s.State()
	defer st.clear()
	if st.WriteNeeded || st.RotatedModemGen != confirmed.RotatedModemGen || st.LastFinished != confirmed.LastFinished ||
		!bytes.Equal(st.Rotated, confirmed.Rotated) || bytes.Equal(st.WrittenSecret, confirmed.WrittenSecret) {
		t.Fatal("reader publication altered the modem rotation or did not record its new reference")
	}
	checkWrite := func(payload []byte, rev int32, r *cloudpbv2.LteReader) {
		t.Helper()
		var write cloudpbv2.SetDeviceSecretRequest
		if err := proto.Unmarshal(payload, &write); err != nil {
			t.Fatal(err)
		}
		if write.GetTarget().GetGrantRevision() != rev || len(write.GetWraps()) != 1 ||
			write.GetWraps()[0].GetRecipientKeyId() != r.GetRecipientKeyId() {
			t.Fatal("write did not bind the new revision to exactly its approved recipient")
		}
	}
	checkWrite(cloud.writes[2], 3, next)
	checkWrite(cloud.writes[3], 4, third)
	if _, err := s.ApplyIntent(lteIntent, 5, nil, lteGrant, thirdReaders, true); err != nil {
		t.Fatal(err)
	}
	replaced := s.State()
	defer replaced.clear()
	if replaced.WriteNeeded || !bytes.Equal(st.WrittenSecret, replaced.WrittenSecret) {
		t.Fatal("replacement before confirmed rotation lost the prior recovery reference")
	}
}
