package registrycrypto

import (
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const testApp = "sh.wendy.camera"

// Vectors: service-protos conformance/postbox-entry secret_readback_vectors
// (testdata/SOURCE).
func TestSecretReadbackVectors(t *testing.T) {
	var v struct {
		Audience       string `json:"aud"`
		OrganizationID string `json:"organization_id"`
		Root           []byte `json:"platform_root_cert_der_b64"`
		Vectors        []struct {
			Name     string `json:"name"`
			Expect   string `json:"expect"`
			Scope    string `json:"scope"`
			Key      string `json:"opened_key_hex"`
			Version  []byte `json:"secret_version_b64"`
			Expected []byte `json:"expected_sealed_secret_b64"`
		} `json:"secret_readback_vectors"`
	}
	load(t, "secret-readback-vectors-v1.json", &v)
	root, err := x509.ParseCertificate(v.Root)
	if err != nil || len(v.Vectors) == 0 {
		t.Fatalf("no vectors: %v", err)
	}
	for _, c := range v.Vectors {
		var signed cloudpbv2.SignedSecretVersion
		if err := proto.Unmarshal(c.Version, &signed); err != nil {
			t.Fatal(err)
		}
		ref := SecretRef{AppID: strings.TrimSuffix(c.Scope, "/DB_PASSWORD/1"), Name: "DB_PASSWORD", Version: 1}
		s := SecretSession{OrganizationID: v.OrganizationID, Audience: v.Audience, Anchors: []*x509.Certificate{root}}
		_, sealed, err := s.verifySet(&signed, ref)
		if err == nil {
			err = s.openSealed(sealed, ref, unhex(t, c.Key))
		}
		if (err == nil) != (c.Expect == "valid") {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		if err == nil {
			if raw, _ := proto.Marshal(sealed); len(c.Expected) > 0 && !bytes.Equal(raw, c.Expected) {
				t.Errorf("%s: sealed value is not the signed one", c.Name)
			}
		}
	}
}

// signSecret signs payload as SetSecret from principal, with edit applied to
// the claims before signing.
func (p *testPKI) signSecret(t *testing.T, principal string, payload []byte, edit func(*registrationClaims)) *cloudpbv2.SignedSecretVersion {
	t.Helper()
	key, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	u, _ := url.Parse(principal)
	issuing, _ := x509.ParseCertificate(p.chain[0])
	leaf := mkTestCert(t, &x509.Certificate{Subject: pkix.Name{CommonName: "leaf"}, URIs: []*url.URL{u}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, issuing, key.PublicKey(), p.key)
	sum := sha256.Sum256(payload)
	c := registrationClaims{Aud: brokerAudience, Digest: base64.RawURLEncoding.EncodeToString(sum[:]), Correlation: "c", Nonce: "n", Operation: setSecretOperation, Iat: time.Now().Unix() - 5, Expiry: time.Now().Unix() + 25}
	c.Target.Tenant, c.Target.Resource = p.tenant, SecretResource(p.tenant, testApp)
	if edit != nil {
		edit(&c)
	}
	header, _ := json.Marshal(map[string]any{"alg": "ML-DSA-65", "x5c": []string{base64.StdEncoding.EncodeToString(leaf.Raw)}})
	body, _ := json.Marshal(c)
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(body)
	sig, err := key.Sign(rand.Reader, []byte(input), &mldsa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return &cloudpbv2.SignedSecretVersion{ChainDer: p.chain, SetRequest: &cloudpbv2.SignedRequest{PayloadType: setSecretPayloadType, Payload: payload, Signature: []byte(input + "." + base64.RawURLEncoding.EncodeToString(sig))}}
}

func TestSecretCreateVerify(t *testing.T) {
	p := newTestPKI(t)
	alice := "spiffe://wendy.sh/tenant/" + p.tenant + "/operator/alice"
	bob := "spiffe://wendy.sh/tenant/" + p.tenant + "/operator/bob"
	device := "spiffe://wendy.sh/tenant/" + p.tenant + "/device/7c1d3e5f-2a4b-4c6d-8e9f-0a1b2c3d4e5f"
	mine, mineKey := p.session(t, alice)
	reader, readerKey := p.session(t, bob)
	waiting, waitingKey := p.session(t, bob)
	approve(t, p.tenant, alice, mine, mineKey, mine.keyID)
	approve(t, p.tenant, bob, reader, readerKey, reader.keyID)
	devKEM, _ := KEM.GenerateKey()
	devKeyID := KeyID(devKEM.PublicKey().Bytes())
	devKey := &cloudpbv2.RecipientKey{Principal: device, Registration: p.sign(t, device, registerDeviceKey, Registration(p.tenant, devKEM.PublicKey())), ChainDer: p.chain}
	users := &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{mineKey, readerKey, waitingKey, devKey}}
	ref := SecretRef{AppID: testApp, Name: "DB_PASSWORD", Version: 1}
	value := []byte("line one\r\nline two ")
	session := SecretSession{OrganizationID: p.tenant, Principal: alice, Audience: brokerAudience, Anchors: p.anchors, Key: mine.kem}

	// Create: own wrap plus exactly the reviewed sessions.
	created, err := session.Create(users, ref, value, []string{mine.keyID, reader.keyID})
	if err != nil {
		t.Fatal(err)
	}
	set, err := proto.MarshalOptions{Deterministic: true}.Marshal(created.Set)
	if err != nil {
		t.Fatal(err)
	}
	add := created.Wraps
	if len(add.GetWraps()) != 2 || len(created.Readers) != 2 || created.Readers[1].Principal != bob {
		t.Fatalf("wraps: %v, readers: %v", add.GetWraps(), created.Readers)
	}
	for _, w := range add.GetWraps() {
		if w.GetRecipientKind() != cloudpbv2.RecipientKind_RECIPIENT_KIND_USER {
			t.Fatal("wrapped to something other than a user session")
		}
	}
	if only, err := session.Create(users, ref, value, nil); err != nil || len(only.Wraps.GetWraps()) != 1 {
		t.Fatalf("no readers: %v", err)
	}
	unregistered := &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{readerKey}}
	if _, err := session.Create(unregistered, ref, value, []string{reader.keyID}); !hasCode(err, CodeNotRegistered) {
		t.Errorf("own key not registered: %v", err)
	}
	for name, edit := range map[string]func(*SecretSession){
		"no audience":             func(s *SecretSession) { s.Audience = "" },
		"upper-case organization": func(s *SecretSession) { s.OrganizationID = strings.ToUpper(s.OrganizationID) },
	} {
		bad := session
		edit(&bad)
		if _, err := bad.Create(users, ref, value, nil); err == nil {
			t.Errorf("create, %s: accepted", name)
		}
	}
	for name, c := range map[string]struct {
		ref     SecretRef
		value   []byte
		readers []string
		code    string
	}{
		"waiting reader": {ref, value, []string{waiting.keyID}, CodeRecipientNotApproved},
		"device reader":  {ref, value, []string{devKeyID}, CodeRecipientNotApproved},
		"unknown reader": {ref, value, []string{"00"}, CodeRecipientNotApproved},
		"twice":          {ref, value, []string{reader.keyID, reader.keyID}, CodeRecipientNotApproved},
		"NUL":            {ref, []byte("a\x00b"), nil, CodeValueInvalid},
		"not UTF-8":      {ref, []byte{0xff}, nil, CodeValueInvalid},
		"over 16 KiB":    {ref, bytes.Repeat([]byte("a"), MaxSecretValue+1), nil, CodeValueInvalid},
		"reserved name":  {SecretRef{testApp, "WENDY_X", 1}, value, nil, CodeValueInvalid},
		"agent name":     {SecretRef{testApp, "ros_X", 1}, value, nil, CodeValueInvalid},
		"name with =":    {SecretRef{testApp, "A=B", 1}, value, nil, CodeValueInvalid},
		"version 0":      {SecretRef{testApp, "A", 0}, value, nil, CodeValueInvalid},
	} {
		if _, err := session.Create(users, c.ref, c.value, c.readers); !hasCode(err, c.code) {
			t.Errorf("create, %s: %v", name, err)
		}
	}
	approve(t, p.tenant, bob, waiting, waitingKey, waiting.keyID) // a second root
	if _, err := session.Create(users, ref, value, []string{reader.keyID}); !hasCode(err, CodeRecipientConflict) {
		t.Errorf("create, two roots: %v", err)
	}
	waitingKey.Approval = nil

	// Own key omitted from the readers: still never wrapped to while it waits
	// or its user has two roots.
	ownApproval := mineKey.Approval
	mineKey.Approval = nil
	for _, readers := range [][]string{nil, {reader.keyID}, {mine.keyID}} {
		if made, err := session.Create(users, ref, value, readers); made != nil || !hasCode(err, CodeRecipientNotApproved) {
			t.Errorf("create, own session waiting, readers %.12s: %v", readers, err)
		}
	}
	mineKey.Approval = ownApproval
	second, secondKey := p.session(t, alice)
	approve(t, p.tenant, alice, second, secondKey, second.keyID)
	twoRoots := &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{mineKey, secondKey, readerKey}}
	for _, readers := range [][]string{nil, {reader.keyID}, {mine.keyID}} {
		if made, err := session.Create(twoRoots, ref, value, readers); made != nil || !hasCode(err, CodeRecipientConflict) {
			t.Errorf("create, own user has two roots, readers %.12s: %v", readers, err)
		}
	}

	// Verify.
	signed := p.signSecret(t, bob, set, nil)
	response := func(v *cloudpbv2.SignedSecretVersion, wraps ...*cloudpbv2.KeyWrap) *cloudpbv2.GetMyWrapsResponse {
		return &cloudpbv2.GetMyWrapsResponse{Wraps: wraps, SecretVersions: []*cloudpbv2.SignedSecretVersion{v}}
	}
	verify := func(r *cloudpbv2.GetMyWrapsResponse, ref SecretRef) (*VerifiedSecret, error) {
		return session.Verify(r, ref)
	}
	own := add.GetWraps()[0]
	v, err := verify(response(signed, own), ref)
	if err != nil || v.SetBy != bob || time.Since(v.SignedAt) > time.Minute || v.KeyID != created.KeyID {
		t.Fatalf("verify: %+v %v", v, err)
	}
	asBob := session
	asBob.Principal, asBob.Key = bob, reader.kem
	if _, err := asBob.Verify(response(signed, add.GetWraps()[1]), ref); err != nil {
		t.Errorf("reader cannot open: %v", err)
	}
	// Another environment's audience holds on both sides.
	other := session
	other.Audience = "https://other.example/broker"
	if _, err := other.Verify(response(signed, own), ref); !hasCode(err, CodeSecretInvalid) {
		t.Errorf("verify, configured audience: %v", err)
	}
	if _, err := other.Verify(response(p.signSecret(t, bob, set, func(c *registrationClaims) { c.Aud = other.Audience }), own), ref); err != nil {
		t.Errorf("verify, matching configured audience: %v", err)
	}
	custodian := proto.Clone(own).(*cloudpbv2.KeyWrap)
	custodian.RecipientKind, custodian.RecipientKeyId = cloudpbv2.RecipientKind_RECIPIENT_KIND_CUSTODIAN, "c"
	plantedKey := NewKey()
	planted, _ := session.wrap(ref, plantedKey, alice, mine.kem.PublicKey().Bytes())
	relabelled := proto.Clone(planted).(*cloudpbv2.KeyWrap)
	relabelled.Scope.KeyId = own.GetScope().GetKeyId()
	tampered := proto.Clone(signed).(*cloudpbv2.SignedSecretVersion)
	tampered.SetRequest.Payload[len(tampered.SetRequest.Payload)-1] ^= 1
	foreign := newTestPKI(t).signSecret(t, bob, set, nil)
	var req cloudpbv2.SetSecretRequest
	_ = proto.Unmarshal(set, &req)
	resign := func(edit func(*cloudpbv2.SetSecretRequest)) *cloudpbv2.SignedSecretVersion {
		again := proto.Clone(&req).(*cloudpbv2.SetSecretRequest)
		edit(again)
		raw, _ := proto.Marshal(again)
		return p.signSecret(t, bob, raw, nil)
	}
	claims := func(edit func(*registrationClaims)) *cloudpbv2.SignedSecretVersion {
		return p.signSecret(t, bob, set, edit)
	}
	otherTenant := strings.Replace(bob, p.tenant, "11111111-1111-4111-8111-111111111111", 1)
	for name, c := range map[string]struct {
		resp *cloudpbv2.GetMyWrapsResponse
		code string
	}{
		"no wrap":                     {response(signed, add.GetWraps()[1]), CodeNoWrap},
		"custodian wrap":              {response(signed, own, custodian), CodeSecretInvalid},
		"no signed version":           {&cloudpbv2.GetMyWrapsResponse{Wraps: []*cloudpbv2.KeyWrap{own}}, CodeSecretInvalid},
		"unsigned":                    {response(&cloudpbv2.SignedSecretVersion{}, own), CodeSecretInvalid},
		"planted key":                 {response(signed, planted), CodeSecretInvalid},
		"planted key, renamed":        {response(signed, relabelled), CodeSecretInvalid},
		"tampered":                    {response(tampered, own), CodeSecretInvalid},
		"unpinned CA":                 {response(foreign, own), CodeSecretInvalid},
		"device signer":               {response(p.signSecret(t, device, set, nil), own), CodeSecretInvalid},
		"other tenant signer":         {response(p.signSecret(t, otherTenant, set, nil), own), CodeSecretInvalid},
		"audience":                    {response(claims(func(c *registrationClaims) { c.Aud = "https://other.example/broker" }), own), CodeSecretInvalid},
		"operation":                   {response(claims(func(c *registrationClaims) { c.Operation = registerUserKey }), own), CodeSecretInvalid},
		"target tenant":               {response(claims(func(c *registrationClaims) { c.Target.Tenant = "x" }), own), CodeSecretInvalid},
		"resource, no app":            {response(claims(func(c *registrationClaims) { c.Target.Resource = "org/" + p.tenant }), own), CodeSecretInvalid},
		"resource, other app":         {response(claims(func(c *registrationClaims) { c.Target.Resource += "2" }), own), CodeSecretInvalid},
		"resource, app in upper case": {response(claims(func(c *registrationClaims) { c.Target.Resource = SecretResource(p.tenant, strings.ToUpper(testApp)) }), own), CodeSecretInvalid},
		"resource, upper case":        {response(claims(func(c *registrationClaims) { c.Target.Resource = SecretResource(strings.ToUpper(p.tenant), testApp) }), own), CodeSecretInvalid},
		"future iat":                  {response(claims(func(c *registrationClaims) { c.Iat += 3600 }), own), CodeSecretInvalid},
		"other organization":          {response(resign(func(r *cloudpbv2.SetSecretRequest) { r.OrganizationId = "x" }), own), CodeSecretInvalid},
		"other app":                   {response(resign(func(r *cloudpbv2.SetSecretRequest) { r.Value.AppId = "x" }), own), CodeSecretInvalid},
		"other name":                  {response(resign(func(r *cloudpbv2.SetSecretRequest) { r.Value.Name = "X" }), own), CodeSecretInvalid},
		"other version":               {response(resign(func(r *cloudpbv2.SetSecretRequest) { r.Value.Version = 2 }), own), CodeSecretInvalid},
		"signed bad seal":             {response(resign(func(r *cloudpbv2.SetSecretRequest) { r.Value.Ciphertext[0] ^= 1 }), own), CodeSecretInvalid},
		"signed bad nonce":            {response(resign(func(r *cloudpbv2.SetSecretRequest) { r.Value.Nonce = nil }), own), CodeSecretInvalid},
		"repeated field":              {response(p.signSecret(t, bob, protowire.AppendString(protowire.AppendTag(bytes.Clone(set), 1, protowire.BytesType), p.tenant), nil), own), CodeSecretInvalid},
		"unknown field":               {response(p.signSecret(t, bob, protowire.AppendString(protowire.AppendTag(bytes.Clone(set), 9, protowire.BytesType), "x"), nil), own), CodeSecretInvalid},
	} {
		if _, err := verify(c.resp, ref); !hasCode(err, c.code) {
			t.Errorf("verify, %s: %v", name, err)
		} else if strings.Contains(err.Error(), "line one") {
			t.Errorf("verify, %s: the error names the value", name)
		}
	}
	// Grant: an existing version, passed on to another approved session.
	third, thirdKey := p.session(t, bob)
	approve(t, p.tenant, bob, reader, thirdKey, third.keyID)
	members := &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{mineKey, readerKey, thirdKey, waitingKey, devKey}}
	grant, err := session.Grant(response(signed, own), members, ref, []string{third.keyID})
	if err != nil || len(grant.Wraps.GetWraps()) != 1 || grant.Wraps.GetWraps()[0].GetRecipientKeyId() != third.keyID || grant.Secret.KeyID != created.KeyID || len(grant.Readers) != 1 {
		t.Fatalf("grant: %+v %v", grant, err)
	}
	asBob.Key = third.kem
	if v, err := asBob.Verify(response(signed, grant.Wraps.GetWraps()...), ref); err != nil || v.KeyID != created.KeyID {
		t.Errorf("granted session cannot open the version: %v", err)
	}
	conflictedMembers := &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{mineKey, secondKey, readerKey}}
	bobRoot, bobRootKey := p.session(t, bob)
	approve(t, p.tenant, bob, bobRoot, bobRootKey, bobRoot.keyID)
	bobConflicted := &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{mineKey, readerKey, bobRootKey}}
	selfWaiting := proto.Clone(members).(*cloudpbv2.GetRecipientKeysResponse)
	selfWaiting.Keys[0].Approval = nil
	good := response(signed, own)
	for name, c := range map[string]struct {
		held    *cloudpbv2.GetMyWrapsResponse
		keys    *cloudpbv2.GetRecipientKeysResponse
		version int32
		readers []string
		code    string
	}{
		"nobody listed":          {good, members, 1, nil, CodeRecipientNotApproved},
		"this session":           {good, members, 1, []string{mine.keyID}, CodeRecipientNotApproved},
		"this session, too":      {good, members, 1, []string{third.keyID, mine.keyID}, CodeRecipientNotApproved},
		"waiting reader":         {good, members, 1, []string{waiting.keyID}, CodeRecipientNotApproved},
		"one of two waiting":     {good, members, 1, []string{third.keyID, waiting.keyID}, CodeRecipientNotApproved},
		"device":                 {good, members, 1, []string{devKeyID}, CodeRecipientNotApproved},
		"unknown reader":         {good, members, 1, []string{"00"}, CodeRecipientNotApproved},
		"twice":                  {good, members, 1, []string{third.keyID, third.keyID}, CodeRecipientNotApproved},
		"reader has two roots":   {good, bobConflicted, 1, []string{reader.keyID}, CodeRecipientConflict},
		"own session waiting":    {good, selfWaiting, 1, []string{third.keyID}, CodeRecipientNotApproved},
		"own user has two roots": {good, conflictedMembers, 1, []string{reader.keyID}, CodeRecipientConflict},
		"own key not registered": {good, &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{readerKey}}, 1, []string{reader.keyID}, CodeNotRegistered},
		"no copy held":           {response(signed, add.GetWraps()[1]), members, 1, []string{third.keyID}, CodeNoWrap},
		"custodian wrap":         {response(signed, own, custodian), members, 1, []string{third.keyID}, CodeSecretInvalid},
		"planted key":            {response(signed, planted), members, 1, []string{third.keyID}, CodeSecretInvalid},
		"tampered":               {response(tampered, own), members, 1, []string{third.keyID}, CodeSecretInvalid},
		"unpinned CA":            {response(foreign, own), members, 1, []string{third.keyID}, CodeSecretInvalid},
		"another version":        {good, members, 2, []string{third.keyID}, CodeSecretInvalid},
	} {
		got, err := session.Grant(c.held, c.keys, SecretRef{testApp, "DB_PASSWORD", c.version}, c.readers)
		if got != nil || !hasCode(err, c.code) {
			t.Errorf("grant, %s: %v", name, err)
		}
	}
	if _, err := verify(response(signed, own), SecretRef{testApp, "DB_PASSWORD", 2}); !hasCode(err, CodeSecretInvalid) {
		t.Errorf("verify, requested version 2: %v", err)
	}
}
