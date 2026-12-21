package registrycrypto

import (
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"
)

// Session approval vectors: service-protos conformance/registry
// session-vectors-v1.json (testdata/SOURCE). The signer's live, approved and
// root-history flags are Cloud's accept preconditions; the client's chain
// check is TestVerifyRecipients.
func TestSessionApprovalVectors(t *testing.T) {
	var v struct {
		Sessions map[string]struct {
			ApprovalPublicKey string `json:"approval_public_key_hex"`
			KeyID             string `json:"key_id"`
		} `json:"sessions"`
		Approvals []struct {
			Name     string `json:"name"`
			Expect   string `json:"expect"`
			Refusal  string `json:"refusal"`
			Signer   string `json:"signer"`
			Signed   string `json:"signed_session_b64"`
			Expected struct {
				OrganizationID string `json:"organization_id"`
				User           string `json:"user"`
				KeyID          string `json:"key_id"`
				SignerKeyID    string `json:"signer_key_id"`
			} `json:"expected_statement"`
		} `json:"approval_vectors"`
	}
	load(t, "session-vectors-v1.json", &v)
	if len(v.Approvals) == 0 {
		t.Fatal("no approval vectors")
	}
	for _, c := range v.Approvals {
		var signed cloudpbv2.SignedSessionApproval
		if err := proto.Unmarshal(unb64(t, c.Signed), &signed); err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		signer := v.Sessions[c.Signer]
		a, err := OpenApproval(&signed, unhex(t, signer.ApprovalPublicKey))
		switch {
		case c.Refusal == "signature" || c.Expect == "valid":
			if (err == nil) != (c.Expect == "valid") {
				t.Errorf("%s: %v", c.Name, err)
			}
		case c.Refusal == "binding":
			e := c.Expected
			if err != nil {
				t.Errorf("%s: %v", c.Name, err)
			} else if a.GetOrganizationId() == e.OrganizationID && a.GetUser() == e.User && a.GetKeyId() == e.KeyID && a.GetApproverKeyId() == signer.KeyID && e.SignerKeyID == signer.KeyID {
				t.Errorf("%s: binding matches", c.Name)
			}
		}
	}
}

type testPKI struct {
	tenant   string
	tenantCA *x509.Certificate
	key      *mldsa.PrivateKey // every CA's key, for brevity
	chain    [][]byte
	anchors  []*x509.Certificate
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	p := &testPKI{tenant: "2558fd76-afc7-466e-9613-6b715296a526", key: key}
	ca := func(cn string, parent *x509.Certificate) *x509.Certificate {
		return mkTestCert(t, &x509.Certificate{Subject: pkix.Name{CommonName: cn}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, parent, key.PublicKey(), key)
	}
	root := ca("root", nil)
	p.tenantCA = ca("tenant", root)
	issuing := ca("issuing", p.tenantCA)
	p.chain = [][]byte{issuing.Raw, p.tenantCA.Raw}
	// The operator's own saved chain: its issuing CA and the tenant CA.
	var b strings.Builder
	for _, c := range []*x509.Certificate{issuing, p.tenantCA} {
		b.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
	}
	if p.anchors, err = SessionCAs(b.String()); err != nil {
		t.Fatal(err)
	}
	return p
}

func mkTestCert(t *testing.T, tmpl, parent *x509.Certificate, pub any, key any) *x509.Certificate {
	t.Helper()
	tmpl.SerialNumber = big.NewInt(time.Now().UnixNano())
	tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	if parent == nil {
		parent = tmpl
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// sign makes principal's SignedRequest over msg for operation.
func (p *testPKI) sign(t *testing.T, principal, operation string, msg proto.Message) *cloudpbv2.SignedRequest {
	t.Helper()
	key, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	u, _ := url.Parse(principal)
	issuing, _ := x509.ParseCertificate(p.chain[0])
	leaf := mkTestCert(t, &x509.Certificate{Subject: pkix.Name{CommonName: "leaf"}, URIs: []*url.URL{u}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, issuing, key.PublicKey(), p.key)
	payload, _ := proto.Marshal(msg)
	sum := sha256.Sum256(payload)
	var c registrationClaims
	c.Aud, c.Digest, c.Correlation, c.Nonce, c.Operation = brokerAudience, base64.RawURLEncoding.EncodeToString(sum[:]), "c", "n", operation
	c.Iat, c.Expiry = time.Now().Unix()-5, time.Now().Unix()+300
	c.Target.Tenant = p.tenant
	if strings.Contains(principal, "/device/") {
		c.Target.Resource = principal
	}
	header, _ := json.Marshal(map[string]any{"alg": "ML-DSA-65", "x5c": []string{base64.StdEncoding.EncodeToString(leaf.Raw)}})
	body, _ := json.Marshal(c)
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(body)
	sig, err := key.Sign(rand.Reader, []byte(input), &mldsa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return &cloudpbv2.SignedRequest{PayloadType: string(msg.ProtoReflect().Descriptor().FullName()), Payload: payload, Signature: []byte(input + "." + base64.RawURLEncoding.EncodeToString(sig))}
}

type testSession struct {
	kem      hpke.PrivateKey
	approval *mldsa.PrivateKey
	keyID    string
}

func (p *testPKI) session(t *testing.T, user string) (testSession, *cloudpbv2.RecipientKey) {
	kem, _ := KEM.GenerateKey()
	approval, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	req := Registration(p.tenant, kem.PublicKey())
	req.ApprovalPublicKey, req.MachineName = approval.PublicKey().Bytes(), "laptop"
	return testSession{kem, approval, KeyID(kem.PublicKey().Bytes())},
		&cloudpbv2.RecipientKey{Principal: user, Registration: p.sign(t, user, registerUserKey, req), ChainDer: p.chain}
}

func approve(t *testing.T, org, user string, by testSession, k *cloudpbv2.RecipientKey, keyID string) {
	t.Helper()
	s, err := SignApproval(by.approval, &cloudpbv2.SessionApproval{OrganizationId: org, User: user, KeyId: keyID, ApproverKeyId: by.keyID})
	if err != nil {
		t.Fatal(err)
	}
	k.Approval = s
}

func TestVerifyRecipients(t *testing.T) {
	p := newTestPKI(t)
	alice := "spiffe://wendy.sh/tenant/" + p.tenant + "/operator/alice"
	bob := "spiffe://wendy.sh/tenant/" + p.tenant + "/operator/bob"
	device := "spiffe://wendy.sh/tenant/" + p.tenant + "/device/7c1d3e5f-2a4b-4c6d-8e9f-0a1b2c3d4e5f"

	root, rootKey := p.session(t, alice)
	approve(t, p.tenant, alice, root, rootKey, root.keyID)
	child, childKey := p.session(t, alice)
	approve(t, p.tenant, alice, root, childKey, child.keyID)
	_, waitingKey := p.session(t, alice)
	// bob: two self-approved roots, so every key of bob is refused.
	b1, b1Key := p.session(t, bob)
	approve(t, p.tenant, bob, b1, b1Key, b1.keyID)
	b2, b2Key := p.session(t, bob)
	approve(t, p.tenant, bob, b2, b2Key, b2.keyID)
	devKEM, _ := KEM.GenerateKey()
	devKey := &cloudpbv2.RecipientKey{Principal: device, Registration: p.sign(t, device, registerDeviceKey, Registration(p.tenant, devKEM.PublicKey())), ChainDer: p.chain}
	// A key under another PKI is left out.
	_, foreign := newTestPKI(t).session(t, alice)

	// The root is no longer live: served as an approver only.
	resp := &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{childKey, waitingKey, b1Key, b2Key, devKey, foreign}, Approvers: []*cloudpbv2.RecipientKey{rootKey}}
	got, conflicted := VerifyRecipients(resp, p.anchors, p.tenant)
	status := map[string]string{}
	for _, r := range got {
		status[r.KeyID] = r.Status(conflicted)
	}
	want := map[string]string{
		child.keyID:                       StatusApproved,
		KeyID(mustPub(t, waitingKey, p)):  StatusWaiting,
		b1.keyID:                          StatusConflict,
		b2.keyID:                          StatusConflict,
		KeyID(devKEM.PublicKey().Bytes()): StatusDevice,
	}
	if len(got) != len(want) {
		t.Fatalf("got %d keys, want %d: %v", len(got), len(want), status)
	}
	for id, s := range want {
		if status[id] != s {
			t.Errorf("key %s: %s, want %s", id[:8], status[id], s)
		}
	}
	for _, r := range got {
		if r.KeyID == child.keyID && r.RootKeyID != root.keyID {
			t.Error("child root")
		}
	}

	// An approval for another organization does not count.
	approve(t, "other", alice, root, childKey, child.keyID)
	got, conflicted = VerifyRecipients(resp, p.anchors, p.tenant)
	for _, r := range got {
		if r.KeyID == child.keyID && r.Status(conflicted) != StatusWaiting {
			t.Error("approval for another organization verified")
		}
	}
}

func mustPub(t *testing.T, k *cloudpbv2.RecipientKey, p *testPKI) []byte {
	var req cloudpbv2.RegisterEncryptionKeyRequest
	if err := proto.Unmarshal(k.GetRegistration().GetPayload(), &req); err != nil {
		t.Fatal(err)
	}
	return req.GetPublicKey()
}

func TestLTEReportRoundTrip(t *testing.T) {
	p := newTestPKI(t)
	deviceUUID := "7c1d3e5f-2a4b-4c6d-8e9f-0a1b2c3d4e5f"
	device := "spiffe://wendy.sh/tenant/" + p.tenant + "/device/" + deviceUUID
	reader := "spiffe://wendy.sh/tenant/" + p.tenant + "/operator/alice"
	readerKEM, _ := KEM.GenerateKey()
	devKEM, _ := KEM.GenerateKey()
	intent := "0f8b6c1e-4d2a-4e7b-9c3f-1a2b3c4d5e6f"

	// Factory seal opens on the device.
	sealed, wrap, err := SealLTEFactory(p.tenant, device, deviceUUID, intent, 2, devKEM.PublicKey().Bytes(), []byte("factory"))
	if err != nil {
		t.Fatal(err)
	}
	fw := Wrap{p.tenant, ScopeLTEFactory, wrap.GetScope().GetLteFactory(), sealed.GetKeyId(), RecipientDevice, device, wrap.GetRecipientKeyId()}
	key, err := fw.Open(devKEM, wrap.GetEnc(), wrap.GetCiphertext())
	if err != nil {
		t.Fatal(err)
	}
	if pw, err := (LTESeal{p.tenant, device, intent, 2, sealed.GetKeyId()}).OpenFactory(key, sealed.GetNonce(), sealed.GetCiphertext()); err != nil || string(pw) != "factory" {
		t.Fatalf("factory: %q %v", pw, err)
	}

	report := func(seq uint64, password string) *cloudpbv2.GetLteModemResponse {
		key := NewKey()
		s := LTESeal{p.tenant, device, intent, seq, KeyID(key)}
		nonce, ct, err := s.SealCredential(key, []byte(password))
		if err != nil {
			t.Fatal(err)
		}
		w := Wrap{p.tenant, ScopeLTECredential, LTEScopeID(deviceUUID, intent, seq), s.KeyID, RecipientUser, reader, KeyID(readerKEM.PublicKey().Bytes())}
		enc, wct, err := w.Seal(readerKEM.PublicKey().Bytes(), key)
		if err != nil {
			t.Fatal(err)
		}
		r := &cloudpbv2.LteModemReport{OrganizationId: p.tenant, Device: device, IntentId: intent, IntentRevision: 2, Sequence: seq,
			State: cloudpbv2.LteModemState_LTE_MODEM_STATE_ROTATED, Credential: &cloudpbv2.LteSealedPassword{KeyId: s.KeyID, Nonce: nonce, Ciphertext: ct},
			CredentialWraps: []*cloudpbv2.KeyWrap{{RecipientKeyId: w.RecipientKeyID, Enc: enc, Ciphertext: wct}},
			Inventory:       &cloudpbv2.LteModemInventory{Serial: "123"}}
		return &cloudpbv2.GetLteModemResponse{Report: p.sign(t, device, lteReportOperation, r), ChainDer: p.chain, Inventory: &cloudpbv2.LteModemInventory{Serial: "123"}}
	}
	resp := report(7, "rotated")
	got, kept, err := VerifyLTEReport(resp.GetReport(), resp, p.anchors, device, p.tenant, nil)
	if err != nil {
		t.Fatal(err)
	}
	keep := map[string]LTEKept{kept.IntentID: kept}
	if pw, err := OpenLTECredential(got, readerKEM, reader); err != nil || string(pw) != "rotated" {
		t.Fatalf("credential: %q %v", pw, err)
	}
	if _, _, err := VerifyLTEReport(resp.GetReport(), resp, p.anchors, device, p.tenant, keep); err != nil {
		t.Errorf("same report again: %v", err)
	}
	if _, _, err := VerifyLTEReport(report(6, "older").GetReport(), report(6, "older"), p.anchors, device, p.tenant, keep); err == nil {
		t.Error("older report accepted")
	}
	if _, _, err := VerifyLTEReport(report(7, "other").GetReport(), report(7, "other"), p.anchors, device, p.tenant, keep); err == nil {
		t.Error("equivocating report accepted")
	}
	if _, _, err := VerifyLTEReport(resp.GetReport(), resp, newTestPKI(t).anchors, device, p.tenant, nil); err == nil {
		t.Error("report under another PKI accepted")
	}
	if _, _, err := VerifyLTEReport(resp.GetReport(), resp, p.anchors, strings.Replace(device, "7c1d", "7c1e", 1), p.tenant, nil); err == nil {
		t.Error("report for another device accepted")
	}
	resp.Inventory.Serial = "999"
	if _, _, err := VerifyLTEReport(resp.GetReport(), resp, p.anchors, device, p.tenant, nil); err == nil {
		t.Error("cloud inventory differing from the signed one accepted")
	}
	other, _ := KEM.GenerateKey()
	if _, err := OpenLTECredential(got, other, reader); err == nil {
		t.Error("credential opened without a wrap")
	}
}

func TestApproveSessionAndLTEIntent(t *testing.T) {
	p := newTestPKI(t)
	alice := "spiffe://wendy.sh/tenant/" + p.tenant + "/operator/alice"
	deviceUUID := "7c1d3e5f-2a4b-4c6d-8e9f-0a1b2c3d4e5f"
	device := "spiffe://wendy.sh/tenant/" + p.tenant + "/device/" + deviceUUID
	first, firstKey := p.session(t, alice)
	second, secondKey := p.session(t, alice)
	resp := &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{firstKey, secondKey}}

	// A waiting session cannot approve another; it can make the root.
	if _, err := ApproveSession(resp, p.anchors, p.tenant, alice, first.keyID, second.keyID, first.approval); err == nil {
		t.Fatal("waiting session approved another")
	}
	if _, err := ApproveSession(resp, p.anchors, p.tenant, alice, first.keyID, first.keyID, second.approval); err == nil {
		t.Fatal("approved with an approval key that is not the registered one")
	}
	approveRoot := func() {
		payload, err := ApproveSession(resp, p.anchors, p.tenant, alice, first.keyID, first.keyID, first.approval)
		if err != nil {
			t.Fatal(err)
		}
		var req cloudpbv2.ApproveSessionRequest
		if err := proto.Unmarshal(payload, &req); err != nil {
			t.Fatal(err)
		}
		firstKey.Approval = req.GetApproval()
	}
	approveRoot()
	// No second root; the root approves the other session.
	if _, err := ApproveSession(resp, p.anchors, p.tenant, alice, second.keyID, second.keyID, second.approval); err == nil {
		t.Fatal("second root made")
	}
	payload, err := ApproveSession(resp, p.anchors, p.tenant, alice, first.keyID, second.keyID, first.approval)
	if err != nil {
		t.Fatal(err)
	}
	var req cloudpbv2.ApproveSessionRequest
	_ = proto.Unmarshal(payload, &req)
	secondKey.Approval = req.GetApproval()

	devKEM, _ := KEM.GenerateKey()
	devKey := &cloudpbv2.RecipientKey{Principal: device, Registration: p.sign(t, device, registerDeviceKey, Registration(p.tenant, devKEM.PublicKey())), ChainDer: p.chain}
	_, waiting := p.session(t, alice)
	resp.Keys = append(resp.Keys, devKey, waiting)
	in := LTEIntent{Device: device, IntentID: "0f8b6c1e-4d2a-4e7b-9c3f-1a2b3c4d5e6f", Revision: 1, ReaderKeyIDs: []string{first.keyID, second.keyID}, FactoryPassword: "factory", ValidUntil: time.Now().Add(time.Hour)}
	payload, readers, err := BuildLTEIntent(resp, p.anchors, p.tenant, in)
	if err != nil || len(readers) != 2 {
		t.Fatalf("intent: %v", err)
	}
	var intent cloudpbv2.LteModemIntent
	if err := proto.Unmarshal(payload, &intent); err != nil {
		t.Fatal(err)
	}
	w := Wrap{p.tenant, ScopeLTEFactory, LTEScopeID(deviceUUID, in.IntentID, 1), intent.GetFactoryPassword().GetKeyId(), RecipientDevice, device, KeyID(devKEM.PublicKey().Bytes())}
	key, err := w.Open(devKEM, intent.GetFactoryWrap().GetEnc(), intent.GetFactoryWrap().GetCiphertext())
	if err != nil {
		t.Fatal(err)
	}
	if pw, err := (LTESeal{p.tenant, device, in.IntentID, 1, w.KeyID}).OpenFactory(key, intent.GetFactoryPassword().GetNonce(), intent.GetFactoryPassword().GetCiphertext()); err != nil || string(pw) != "factory" {
		t.Fatalf("factory: %q %v", pw, err)
	}

	for name, edit := range map[string]func(*LTEIntent){
		"waiting reader":   func(i *LTEIntent) { i.ReaderKeyIDs = []string{KeyID(mustPub(t, waiting, p))} },
		"device as reader": func(i *LTEIntent) { i.ReaderKeyIDs = []string{KeyID(devKEM.PublicKey().Bytes())} },
		"reader twice":     func(i *LTEIntent) { i.ReaderKeyIDs = []string{first.keyID, first.keyID} },
		"no reader":        func(i *LTEIntent) { i.ReaderKeyIDs = nil },
		"no factory":       func(i *LTEIntent) { i.FactoryPassword = "" },
		"replace at 1":     func(i *LTEIntent) { i.ReplaceModem = true },
		"upper-case id":    func(i *LTEIntent) { i.IntentID = strings.ToUpper(i.IntentID) },
		"expired":          func(i *LTEIntent) { i.ValidUntil = time.Now().Add(-time.Second) },
	} {
		bad := in
		edit(&bad)
		if _, _, err := BuildLTEIntent(resp, p.anchors, p.tenant, bad); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// A reader-only revision needs no device key.
	in.Revision, in.FactoryPassword = 2, ""
	resp.Keys = []*cloudpbv2.RecipientKey{firstKey, secondKey}
	if _, _, err := BuildLTEIntent(resp, p.anchors, p.tenant, in); err != nil {
		t.Errorf("reader-only revision: %v", err)
	}
}

// A kept browser key after re-login (WDY-4375: the key survives logout of the
// same account): approved while Cloud still serves it live; waiting if never
// approved; once revoked (no longer served), neither approved nor a reader.
func TestKeptSessionKeyAfterRelogin(t *testing.T) {
	p := newTestPKI(t)
	alice := "spiffe://wendy.sh/tenant/" + p.tenant + "/operator/alice"
	device := "spiffe://wendy.sh/tenant/" + p.tenant + "/device/7c1d3e5f-2a4b-4c6d-8e9f-0a1b2c3d4e5f"
	kept, keptKey := p.session(t, alice)
	approve(t, p.tenant, alice, kept, keptKey, kept.keyID)
	other, otherKey := p.session(t, alice)
	approve(t, p.tenant, alice, kept, otherKey, other.keyID)
	_, waitingKey := p.session(t, alice)
	waiting := KeyID(mustPub(t, waitingKey, p))
	in := LTEIntent{Device: device, IntentID: "0f8b6c1e-4d2a-4e7b-9c3f-1a2b3c4d5e6f", Revision: 2, ReaderKeyIDs: []string{kept.keyID}, ValidUntil: time.Now().Add(time.Hour)}

	status := func(resp *cloudpbv2.GetRecipientKeysResponse, keyID string) string {
		keys, conflicted := VerifyRecipients(resp, p.anchors, p.tenant)
		for _, k := range keys {
			if k.KeyID == keyID {
				return k.Status(conflicted)
			}
		}
		return "unregistered"
	}
	live := &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{keptKey, otherKey, waitingKey}}
	if s := status(live, kept.keyID); s != StatusApproved {
		t.Fatalf("kept key after re-login: %s", s)
	}
	if _, _, err := BuildLTEIntent(live, p.anchors, p.tenant, in); err != nil {
		t.Fatalf("kept approved key as reader: %v", err)
	}
	if s := status(live, waiting); s != StatusWaiting {
		t.Fatalf("waiting key: %s", s)
	}
	in.ReaderKeyIDs = []string{waiting}
	if _, _, err := BuildLTEIntent(live, p.anchors, p.tenant, in); !hasCode(err, CodeReaderNotApproved) {
		t.Fatalf("waiting key as reader: %v", err)
	}

	// Revoked: Cloud no longer serves it as live; it stays only as an approver.
	revoked := &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{otherKey, waitingKey}, Approvers: []*cloudpbv2.RecipientKey{keptKey}}
	if s := status(revoked, kept.keyID); s != "unregistered" {
		t.Fatalf("revoked key: %s", s)
	}
	if s := status(revoked, other.keyID); s != StatusApproved {
		t.Fatalf("approval by a later revoked key: %s", s)
	}
	in.ReaderKeyIDs = []string{kept.keyID}
	if _, _, err := BuildLTEIntent(revoked, p.anchors, p.tenant, in); !hasCode(err, CodeReaderNotApproved) {
		t.Fatalf("revoked key as reader: %v", err)
	}
	if _, err := ApproveSession(revoked, p.anchors, p.tenant, alice, kept.keyID, waiting, kept.approval); !hasCode(err, CodeNotRegistered) {
		t.Fatalf("revoked key approved a session: %v", err)
	}
}

func hasCode(err error, code string) bool {
	var r *Refusal
	return errors.As(err, &r) && r.Code == code
}
