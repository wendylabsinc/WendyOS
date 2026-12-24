//go:build js && wasm

package main

import (
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/browserauth"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"
)

// The secret methods reach the registry handler and need a sign-in; the
// deployment methods are not part of it.
func TestSecretMethodsAreRouted(t *testing.T) {
	loadCredentialScript(t)
	b := &bridge{auth: &browserauth.Session{Store: browserCredentialStore{}}}
	for method, known := range map[string]bool{"secret-set": true, "secret-verify": true, "secret-grant": true, "secret-other": false} {
		_, err := b.handle(request{Method: method, Params: json.RawMessage(`{"tenant":"2558fd76-afc7-466e-9613-6b715296a526"}`)})
		if err == nil || strings.Contains(err.Error(), "Unknown operation") == known {
			t.Errorf("%s: %v", method, err)
		}
	}
}

// What secret-set returns, signed by the operator, is what secret-verify
// accepts, and neither returns the value.
func TestSecretSetThenVerify(t *testing.T) {
	const tenant, audience = "2558fd76-afc7-466e-9613-6b715296a526", "https://broker.example/configured"
	const principal = "spiffe://wendy.sh/tenant/" + tenant + "/operator/alice"
	caKey, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	key, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	from, to := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, NotBefore: from, NotAfter: to, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, caKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ = x509.ParseCertificate(caDER)
	uri, _ := url.Parse(principal)
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "alice"}, NotBefore: from, NotAfter: to, URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, ca, key.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	var saved savedRecord
	saved.Profile.Tenant = tenant
	saved.Certificate.PemCertificate, saved.Certificate.PemCertificateChain = string(pemCertificate(leafDER)), string(pemCertificate(caDER))
	sign := func(aud, operation, resource, payloadType string, payload []byte) *cloudpbv2.SignedRequest {
		enc := base64.RawURLEncoding.EncodeToString
		sum := sha256.Sum256(payload)
		header, _ := json.Marshal(map[string]any{"alg": "ML-DSA-65", "x5c": []string{base64.StdEncoding.EncodeToString(leafDER)}})
		claims, _ := json.Marshal(map[string]any{"aud": aud, "body_sha256": enc(sum[:]), "correlation_id": "c", "expiry": time.Now().Unix() + 25, "iat": time.Now().Unix() - 5, "nonce": "n", "operation": operation, "target": map[string]string{"resource": resource, "tenant": tenant}})
		input := enc(header) + "." + enc(claims)
		sig, err := key.Sign(rand.Reader, []byte(input), &mldsa.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return &cloudpbv2.SignedRequest{PayloadType: payloadType, Payload: payload, Signature: []byte(input + "." + enc(sig))}
	}

	priv, _ := registrycrypto.KEM.GenerateKey()
	approval, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	registerRequest := registrycrypto.Registration(tenant, priv.PublicKey())
	registerRequest.ApprovalPublicKey, registerRequest.MachineName = approval.PublicKey().Bytes(), "browser"
	registration, _ := proto.Marshal(registerRequest)
	own := &cloudpbv2.RecipientKey{
		Principal: principal, ChainDer: [][]byte{caDER},
		Registration: sign(registrycrypto.BrokerAudience, "wendycloud.v2.KeyDirectoryService/RegisterUserEncryptionKey", "", "wendycloud.v2.RegisterEncryptionKeyRequest", registration),
	}
	waiting, _ := proto.Marshal(&cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{own}})
	// The user's first session approves itself: the root.
	ownID := registrycrypto.KeyID(priv.PublicKey().Bytes())
	if own.Approval, err = registrycrypto.SignApproval(approval, &cloudpbv2.SessionApproval{OrganizationId: tenant, User: principal, KeyId: ownID, ApproverKeyId: ownID}); err != nil {
		t.Fatal(err)
	}
	recipients, _ := proto.Marshal(&cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{own}})
	in := secretParams{AppID: "com.Example.App", Name: "DB_PASSWORD", Version: 1, Value: []byte("synthetic-value")}
	code := func(err error) string {
		var r *registrycrypto.Refusal
		if !errors.As(err, &r) {
			t.Fatalf("not a coded refusal: %v", err)
		}
		return r.Code
	}
	if _, err := secretOp("secret-set", saved, priv, audience, nil, nil, nil, in); code(err) != registrycrypto.CodeNotRegistered {
		t.Fatalf("own key not registered: %v", err)
	}
	in.Value = []byte("synthetic-value") // a refusal clears it too
	if value, err := secretOp("secret-set", saved, priv, audience, nil, waiting, nil, in); value != nil || code(err) != registrycrypto.CodeRecipientNotApproved {
		t.Fatalf("own session waiting: %v", err)
	}
	in.Value = []byte("synthetic-value")
	value, err := secretOp("secret-set", saved, priv, audience, nil, recipients, nil, in)
	if err != nil {
		t.Fatal(err)
	}
	out := value.(map[string]any)
	if out["resource"] != "org/"+tenant+"/app/com.Example.App" || out["wrapsResource"] != "org/"+tenant+"/wraps" {
		t.Fatalf("resources: %v %v", out["resource"], out["wrapsResource"])
	}
	if bytes.Contains(out["payload"].([]byte), []byte("synthetic-value")) || !bytes.Equal(in.Value, make([]byte, len(in.Value))) {
		t.Fatal("the value left the worker or was not cleared")
	}
	var add cloudpbv2.AddWrapsRequest
	if err := proto.Unmarshal(out["wrapsPayload"].([]byte), &add); err != nil || len(add.GetWraps()) != 1 {
		t.Fatalf("own wrap: %v", err)
	}
	response, _ := proto.Marshal(&cloudpbv2.GetMyWrapsResponse{Wraps: add.GetWraps(), SecretVersions: []*cloudpbv2.SignedSecretVersion{{
		ChainDer:   [][]byte{caDER},
		SetRequest: sign(audience, "wendycloud.v2.ArtifactRegistryService/SetSecret", out["resource"].(string), "wendycloud.v2.SetSecretRequest", out["payload"].([]byte)),
	}}})
	value, err = secretOp("secret-verify", saved, priv, audience, response, nil, nil, in)
	if err != nil {
		t.Fatal(err)
	}
	if got := value.(map[string]any); len(got) != 3 || got["setBy"] != principal || got["secretKeyId"] != out["secretKeyId"] {
		t.Fatalf("verified: %v", got)
	}
	if _, err := secretOp("secret-verify", saved, priv, registrycrypto.BrokerAudience, response, nil, nil, in); code(err) != registrycrypto.CodeSecretInvalid {
		t.Errorf("another audience: %v", err)
	}
	// Pass the version on to the user's second session, approved by the first.
	other, _ := registrycrypto.KEM.GenerateKey()
	otherID := registrycrypto.KeyID(other.PublicKey().Bytes())
	registration, _ = proto.Marshal(registrycrypto.Registration(tenant, other.PublicKey()))
	secondKey := &cloudpbv2.RecipientKey{
		Principal: principal, ChainDer: [][]byte{caDER},
		Registration: sign(registrycrypto.BrokerAudience, "wendycloud.v2.KeyDirectoryService/RegisterUserEncryptionKey", "", "wendycloud.v2.RegisterEncryptionKeyRequest", registration),
	}
	both := &cloudpbv2.GetRecipientKeysResponse{Keys: []*cloudpbv2.RecipientKey{own, secondKey}}
	recipients, _ = proto.Marshal(both)
	if value, err := secretOp("secret-grant", saved, priv, audience, response, recipients, []string{otherID}, in); value != nil || code(err) != registrycrypto.CodeRecipientNotApproved {
		t.Errorf("grant to a waiting session: %v", err)
	}
	if secondKey.Approval, err = registrycrypto.SignApproval(approval, &cloudpbv2.SessionApproval{OrganizationId: tenant, User: principal, KeyId: otherID, ApproverKeyId: ownID}); err != nil {
		t.Fatal(err)
	}
	recipients, _ = proto.Marshal(both)
	value, err = secretOp("secret-grant", saved, priv, audience, response, recipients, []string{otherID}, in)
	if err != nil {
		t.Fatal(err)
	}
	granted := value.(map[string]any)
	if len(granted) != 6 || granted["secretKeyId"] != out["secretKeyId"] || granted["wrapsResource"] != out["wrapsResource"] {
		t.Fatalf("grant: %v", granted)
	}
	var passed cloudpbv2.AddWrapsRequest
	var held cloudpbv2.GetMyWrapsResponse
	if proto.Unmarshal(granted["wrapsPayload"].([]byte), &passed) != nil || proto.Unmarshal(response, &held) != nil || len(passed.GetWraps()) != 1 {
		t.Fatalf("granted wraps: %v", &passed)
	}
	held.Wraps = passed.GetWraps()
	theirs, _ := proto.Marshal(&held)
	if _, err := secretOp("secret-verify", saved, other, audience, theirs, nil, nil, in); err != nil {
		t.Errorf("the granted session cannot open the version: %v", err)
	}
	if _, err := secretOp("secret-verify", saved, other, audience, response, nil, nil, in); code(err) != registrycrypto.CodeNoWrap {
		t.Errorf("no wrap: %v", err)
	}
	in.AppID = "com.example.app"
	if _, err := secretOp("secret-verify", saved, priv, audience, response, nil, nil, in); code(err) != registrycrypto.CodeSecretInvalid {
		t.Errorf("case-folded app id: %v", err)
	}
}
