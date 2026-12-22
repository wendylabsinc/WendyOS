package registrycrypto

import (
	"bytes"
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"
)

const (
	registrationPayloadType = "wendycloud.v2.RegisterEncryptionKeyRequest"
	registerDeviceKey       = "wendycloud.v2.KeyDirectoryService/RegisterDeviceEncryptionKey"
	registerUserKey         = "wendycloud.v2.KeyDirectoryService/RegisterUserEncryptionKey"
	maxRegistrationJWS      = 32768
	brokerAudience          = "https://cloud.wendy.sh/broker"
)

// Registration is the RegisterEncryptionKeyRequest that registers pub for
// organizationID, the one shape the CLI and wendy-web sign.
func Registration(organizationID string, pub hpke.PublicKey) *cloudpbv2.RegisterEncryptionKeyRequest {
	return &cloudpbv2.RegisterEncryptionKeyRequest{OrganizationId: organizationID, Suite: cloudpbv2.KemSuite_KEM_SUITE_MLKEM768_X25519, PublicKey: pub.Bytes()}
}

// ErrRegistration is every refusal of a served key registration. Cloud
// serves registrations and is untrusted, so the reason never matters to the
// caller: the recipient is not wrapped to.
var ErrRegistration = errors.New("recipient key registration does not verify")

// VerifyRegistration checks a RecipientKey's registration as the client that
// will wrap to it and returns the public key it registers, the only key the
// caller may wrap to for principal (its key id is KeyID of it). It checks the
// JWS against its x5c leaf, that leaf through chainDER (intermediates up to
// the tenant CA) to the pinned platform root at the JWS's signed iat (never
// in the future), the leaf identity against principal and the tenant in the
// leaf's SAN against organizationID, the operation against the principal
// kind, the body digest, and the signed payload's organization_id and suite.
// Only ML-DSA-65 is accepted from devices (the tier A/B device-signer
// profile; tier C has no wrap suite yet), ML-DSA-65 or -87 from operators.
//
// The issuing CA is not bound to organizationID: pki-core's tenant CAs carry
// no tenant marker or name constraint, so a leaf naming one organization
// under another organization's tenant CA (same pinned root) verifies. That
// binding waits on pki-core (WDY-4027).
//
// Revocation is cloud's: it verified the registration when it was made and
// stops serving revoked keys.
func VerifyRegistration(reg *cloudpbv2.SignedRequest, chainDER [][]byte, root *x509.Certificate, principal, organizationID string) ([]byte, error) {
	payload, err := verifyRegistration(reg, chainDER, root, principal, organizationID, time.Now())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRegistration, err)
	}
	publicKey, err := registeredKey(payload, organizationID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRegistration, err)
	}
	return publicKey, nil
}

// registeredKey decodes a RegisterEncryptionKeyRequest and checks it. The
// payload must be exactly the encoding of what it decodes to: a repeated
// field, which two parsers could resolve to different keys, or any other
// non-canonical encoding is refused. Every producer (CLI, wendy-web, agent)
// encodes it with Go's proto.Marshal.
func registeredKey(payload []byte, organizationID string) ([]byte, error) {
	var req cloudpbv2.RegisterEncryptionKeyRequest
	if err := proto.Unmarshal(payload, &req); err != nil {
		return nil, err
	}
	// A field of the wrong wire type lands in unknown fields and re-marshals
	// byte-identically, so the round trip alone does not catch it.
	if len(req.ProtoReflect().GetUnknown()) != 0 {
		return nil, errors.New("registration payload carries unknown fields")
	}
	if again, err := (proto.MarshalOptions{Deterministic: true}).Marshal(&req); err != nil || !bytes.Equal(again, payload) {
		return nil, errors.New("registration payload is not canonically encoded")
	}
	if req.GetOrganizationId() != organizationID {
		return nil, errors.New("registration is for another organization")
	}
	if req.GetSuite() != cloudpbv2.KemSuite_KEM_SUITE_MLKEM768_X25519 {
		return nil, errors.New("registration names an unknown suite")
	}
	if _, err := KEM.NewPublicKey(req.GetPublicKey()); err != nil {
		return nil, err
	}
	return req.GetPublicKey(), nil
}

func verifyRegistration(reg *cloudpbv2.SignedRequest, chainDER [][]byte, root *x509.Certificate, principal, organizationID string, now time.Time) ([]byte, error) {
	id, err := certs.ParsePrincipal(principal)
	if err != nil {
		return nil, errors.New("principal is not in the organization")
	}
	operation := map[string]string{certs.EntityAsset: registerDeviceKey, certs.EntityUser: registerUserKey}[id.EntityType]
	payload, _, err := verifySigned(reg, chainDER, root, principal, organizationID, registrationPayloadType, operation, now)
	return payload, err
}

// verifySigned checks a SignedRequest that principal (a device or user) signed
// for operation, as verifyRegistration describes, and returns its payload and
// signed iat.
func verifySigned(reg *cloudpbv2.SignedRequest, chainDER [][]byte, root *x509.Certificate, principal, organizationID, payloadType, operation string, now time.Time) ([]byte, time.Time, error) {
	return verifySignedFor(brokerAudience, reg, chainDER, root, principal, organizationID, payloadType, operation, now)
}

// verifySignedFor is verifySigned for a request signed for audience.
func verifySignedFor(audience string, reg *cloudpbv2.SignedRequest, chainDER [][]byte, root *x509.Certificate, principal, organizationID, payloadType, operation string, now time.Time) ([]byte, time.Time, error) {
	var zero time.Time
	if reg == nil || root == nil {
		return nil, zero, errors.New("no signed request or pinned root")
	}
	if reg.GetPayloadType() != payloadType {
		return nil, zero, errors.New("wrong payload type")
	}
	id, err := certs.ParsePrincipal(principal)
	if err != nil || id.TenantUUID != organizationID {
		return nil, zero, errors.New("principal is not in the organization")
	}
	if id.EntityType != certs.EntityAsset && id.EntityType != certs.EntityUser || operation == "" {
		return nil, zero, errors.New("principal is neither a device nor a user")
	}

	compact := string(reg.GetSignature())
	parts := strings.Split(compact, ".")
	if len(compact) > maxRegistrationJWS || len(parts) != 3 {
		return nil, zero, errors.New("malformed JWS")
	}
	rawHeader, err := base64.RawURLEncoding.Strict().DecodeString(parts[0])
	if err != nil {
		return nil, zero, err
	}
	var header struct {
		Alg string   `json:"alg"`
		X5C []string `json:"x5c"`
	}
	// kid and crit are refused here.
	if err := strictJSON(rawHeader, &header); err != nil || len(header.X5C) != 1 {
		return nil, zero, errors.New("header must carry alg and exactly one x5c leaf")
	}
	leafDER, err := base64.StdEncoding.Strict().DecodeString(header.X5C[0])
	if err != nil {
		return nil, zero, err
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return nil, zero, err
	}
	if san, ok := certs.TenantPrincipalFromCert(leaf); !ok || san != principal {
		return nil, zero, errors.New("leaf identity is not the principal")
	}

	// The algorithm is fixed by the signer, never by the header.
	pub, ok := leaf.PublicKey.(*mldsa.PublicKey)
	if !ok {
		return nil, zero, errors.New("leaf key is not ML-DSA")
	}
	switch {
	case header.Alg == "ML-DSA-65" && pub.Parameters() == mldsa.MLDSA65():
	case header.Alg == "ML-DSA-87" && pub.Parameters() == mldsa.MLDSA87() && id.EntityType == certs.EntityUser:
	default:
		return nil, zero, errors.New("signature algorithm not allowed for this signer")
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil {
		return nil, zero, err
	}
	if err := mldsa.Verify(pub, []byte(parts[0]+"."+parts[1]), sig, nil); err != nil {
		return nil, zero, errors.New("signature does not verify")
	}

	rawClaims, err := base64.RawURLEncoding.Strict().DecodeString(parts[1])
	if err != nil {
		return nil, zero, err
	}
	claims, err := parseClaims(rawClaims, audience)
	if err != nil {
		return nil, zero, err
	}
	sum := sha256.Sum256(reg.GetPayload())
	if claims.Operation != operation || claims.Target.Tenant != organizationID || claims.Digest != base64.RawURLEncoding.EncodeToString(sum[:]) {
		return nil, zero, errors.New("claims do not bind this registration")
	}
	if id.EntityType == certs.EntityAsset && claims.Target.Resource != principal {
		return nil, zero, errors.New("device registration names another device")
	}
	if err := clockskew.NotBefore("registration iat", time.Unix(claims.Iat, 0), now); err != nil {
		return nil, zero, fmt.Errorf("registration is signed in the future: %w", err)
	}

	// The issuing CA must be the ML-DSA Device Identity CA (or operator CA):
	// a P-256 leaf under it, or any leaf under the Lite CA, is refused above
	// or here.
	if len(chainDER) == 0 {
		return nil, zero, errors.New("no chain to the pinned root")
	}
	chain := make([]*x509.Certificate, 0, len(chainDER))
	for _, der := range chainDER {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, zero, err
		}
		chain = append(chain, c)
	}
	if _, ok := chain[0].PublicKey.(*mldsa.PublicKey); !ok || !bytes.Equal(chain[0].RawSubject, leaf.RawIssuer) {
		return nil, zero, errors.New("issuing CA is not an ML-DSA CA")
	}
	at := time.Unix(claims.Iat, 0)
	if err := certs.VerifyPeerCertificateChain(leaf, chain, []*x509.Certificate{root}, x509.ExtKeyUsageClientAuth, at, at); err != nil {
		return nil, zero, err
	}
	return reg.GetPayload(), at, nil
}

// registrationClaims is exactly the request descriptor cloudrequest and
// devicesign sign.
type registrationClaims struct {
	Aud         string `json:"aud"`
	Digest      string `json:"body_sha256"`
	Correlation string `json:"correlation_id"`
	Expiry      int64  `json:"expiry"`
	Iat         int64  `json:"iat"`
	Nonce       string `json:"nonce"`
	Operation   string `json:"operation"`
	Target      struct {
		Resource string `json:"resource"`
		Tenant   string `json:"tenant"`
	} `json:"target"`
}

func parseClaims(raw []byte, audience string) (registrationClaims, error) {
	var claims registrationClaims
	if err := strictJSON(raw, &claims); err != nil {
		return claims, err
	}
	if audience == "" || claims.Aud != audience {
		return claims, errors.New("registration is for another audience")
	}
	return claims, nil
}

// strictJSON decodes raw into v and refuses it unless raw is exactly v's
// canonical encoding: sorted keys, no whitespace, every field present, keys
// matched case-sensitively, no duplicate or unknown keys (encoding/json alone
// matches keys case-insensitively and keeps the last duplicate).
func strictJSON(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	again, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var object map[string]any
	dec = json.NewDecoder(bytes.NewReader(again))
	dec.UseNumber()
	if err := dec.Decode(&object); err != nil {
		return err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(object); err != nil {
		return err
	}
	if !bytes.Equal(bytes.TrimSuffix(b.Bytes(), []byte{'\n'}), raw) {
		return errors.New("JSON is not in canonical form")
	}
	return nil
}

// RecipientCustodian is RecipientKind RECIPIENT_KIND_CUSTODIAN: the Wendy
// break-glass key every release and deployment is wrapped to (Recipient empty,
// RecipientKeyID = CustodianKey's key id).
const RecipientCustodian byte = 3

// ErrNoCustodian refuses a custodian wrap for a cloud with no pinned
// custodian key; there is no fallback key.
var ErrNoCustodian = errors.New("no registry custodian key is pinned for this environment")

// devCustodianPublicKey is the dev custodian key (Cloud KMS KEM_XWING,
// registry-custodian-dev version 1), xwing raw bytes in hex (WDY-4007).
const devCustodianPublicKey = "a912b0fd069befc54d265c83b555554de42d8b9714820155fce063a2454a47235a3223c19c954ee4e9b1d5861ffe5306ff20839311b0d1d780960512ad865622971d3591c5347b826d954918a04587004830d1890835c73b108848f77090a309b6e551a91b6ebd0aa1b6b4c68c3b3285721feb91311ca263c4cc5e559a4af4238bd56c84fcb809bef5071e849d14568fa57ba72a630d2826486aa88217a8b99f6680a2473a3881bf69650cbcd953dd525265d3001630470de8014746cd3c49a7e4736d61a399cf3b749cc59ccd792bb317769523271b9a2796498dd409b672f02f2f0bc4ae09855afcb642796219a7bf05826eb6715bc29530c10061be4ba12d016d7b053d7643aa3687733e31b9e8a643de040e1fc77140f808b47b61885a6df9201525245e5247899ddb81605496f7c26b4ee04adcfc3fb49146cf874639a77d7b2caeb072019c79150ebb30701908161480d10a85245955a5c461bef52926fa52a2e513a9838481e26e0ab2341e6373a0f03af42b2dc6029a2e694ddcda175c5794a07371a2123caeab6a68327216a87b868345daeacd9cb1306b72afe5aa3747183ea1946a2b7ca55a9c55bb9acf11824c7bf3321384333c01bef1d04f62bc10bf89a5b7f736d9768b8ac455ae8249aeb91f614932c01a0bca63779c122549a4c39ff900a83a5b4d491cccd84aab0b3b6f9144f2824e14682c821b50c0c1bf3fd82935801b3e171985e63d8409179045ab99246fd5f8aa437038f800cf1550702f26b57cd530a8fb7007dbc2b5a17d69d75f3b3a370050a29c39a531b80fd7681103964f9178017df7841818c68efab343471721115a9de99c895233e4740befa6300d93545dd75b4828cd12b6bc761108d3ea5fd5da779a176bd0d94a26b89019425693773a71abad8e61496a2a8c48e7641e098eb7088157837db327a33930b8cb144a5b2870aab46c01458811122081b0156cfb278113631257c2e78a30518572544491d1935704037907450b2700198b2c173d59177940b49f6619fe306ecfe79b06ea80b542981a05b3c5191ff0f4c0501cacbdb53fa806be7c4680b8146f0cd660bb593182c9b2c55b83e1365cf381688a0ba14de0145f444a73239985660323f8c514592b0487c18f1951652c72d6e6b1ceca7f618603902949421543fce5c0cb628a4e731370e07e10f56ab4f374b2cc54ea48356fc9c15134046da703ed29cc8f30647aa455f1768a5cf068d4084e8e2cccf68652aa547829921ba8960329e3b87ec28c7eb335c62823853274dda29f2977525ec91f6802ae68079edc7a6f2d9936eaa77f1c4cb4475400d196c73f27089bfb49b4611c0229254fd73696a557ca89b908b36265973cc2d1222640a5e51886577a79c5344b92ca96d8295bb371895b78493a4cc93290913d7bcf4b361608783e86372a43b55ff9821f90cc0a2b2b132ee639a7f170f1744055531fa73158140795a38968db5894bff7cbea7062cdc0aa4af4860be49705bc10e67a5c4e567f02455728fb4ad75c3f8b8142a502496f76902ce1a57c332454bc1ca1fa5c7d757ea2720c9016717cf5b696626fd7a6c4e9b4a5cb3aaedfb34691431df80c316ce96a8fc4846544a633e904debcd8cfc1af8e5bbb57c4f6a08188d3a79295a2adbe301e89647f11b292e0be36933308c3db4f0eee32fe43ef976568b4175fdeb9397ba76a0be8a16c"

// prodCustodianPublicKey is the prod custodian key (Cloud KMS KEM_XWING,
// registry-custodian-prod version 1), xwing raw bytes in hex.
const prodCustodianPublicKey = "441a7f1db784ce0025ffe63f210a2ef46b43b4bc5935e6827b2847422114f63b901f113a1624cdafe198d918b174f016a218408a40a50d1c80ff0b06bacb6ab5059cde5743ef439c59a843a1b45ee45871b8110e433a40130b41c0b354c4f8a895073d33a2c00a2199ecb5b3cfa9c0afa59ca24132077530b43356e9ba52bdf7451830900f7b31d2559f826bb53067bf2be6b0a1d838352c8029b8a7ffbbc546d9c120ba492a47a1f4748dc5023031b18a4ca39602ca3cdbc3b3e2c328850c6e6816ba62f4a472a6113892c36a9751b7222a0f6769bf823bc6da7dc463bcb0b383b7192bf5d40b18b91ed49a3113eb3f8ab13d80e3a04b2a4b4637554f65808e436b9e477364f97d9edcb66e309636382823f03997730be8d09d9dea2bfbe5c54395bdd2151f95c251b8445dddb20ae3038bc1623ab26bb72ce5842d869138434631b71f77a7819962b6a3838d32a0c318221be0bb6daa091804008c872406c6d79b061840e1aa85deacab303bc773701855334adb668ab9f447ca9133fe40a30fc8cede8a416bf86dbe8c9bc6cbcddb2269483bba69360d1ef853cfb772b4fb1979e319ae59ce530b2287b2c2f5e3876646ba86845a4252b6389a9290b9698e55830d45b522594e61744e27871f6a469b9b784d4db9b86ef613090641c3d719f2e00b055c8e8e35c8dccb0a4ca133d6d3483f825f9e5979f8c93fa3d5202c43206c7038911a1b7af837abe30660952bc2b04a5b9756f9188a80786ad8ab72f8402b891a9e6b000f35280300c30b07104641b1046f3cb60d770e28316a87679e4f69bd7b74c0bd6480c0c63c79a4c14ca1ce81c904e2dc2ca927688e2817e606628ef99cf4c3527b03bd09e70b6041b09a845de6a30aa20136e66a4f7e825eb713c6fd1a644084231f8127e46cc4762c51c3da5c0da759e4757896db9102d44309a88ec1898400d5b9e7f27b78c801e2144582d2723139ad461195130c28bdd861135c7d99e96cc1e194e67056cb141a8f2220c141750af2c8474c418781b1e45a3b134a7e2136034eda450b5277b11549fd5c1dfe8912bfd8ae49bab038432f031a1ad6bc63d68b319737127d193312b6af9945c1287c53f5656b4d3c36caf758ab15addbc2cbdef8c001445aea74bcbd63c26a28558633801b33c4f5b74775c7075aa79d06018a6da54cbe0b9b63baad5f3259b67289cda20b2eb507836a103657152ef5066047adcd119e6ec81791d64e5ad4c566685cc1db259188935cac503fc758df021af9b40fddec1814f69853690794c550b296b8fed9bf7375b145a98bd989c931f3700fc07ede2c2cb44a246af40636a983374a26d782481746740b9acd4407a3255085c20130c3f317d8921fb801c0abd60330d48cef79bda08202c5e576d209acdb7c299f8a01d5317ec51bcff012c33d000d14d42187da7dd8dca6065c54d3714122d25d9a1c2b6ca1b408e017738307ac5a8fbd8120208c2620b6866f3c9ebea6103411806310831d4c0a1e7b94c290afdeab2dffea6f1817866ebc26d2b6cb975ab62617ac3540159919c389084dd9227d24f939adc82dfc4c343f8239a1a37e063ca468d3cc2b184a5025b6a3512f72174bee21bd5f51ac119179b8f332d98f281f3ae107b9c0c1fd11ffcf5f8da66ce849c8027f10bd971e00ced559712e3e8fb973deab363c4adfef6360e9660fb59213672efc424d00"

// custodianKeys maps a Cloud API endpoint (as the CLI session stores it) to
// its custodian key. api.dev.wendy.dev is dev Cloud's API mirror.
var custodianKeys = map[string]string{
	"api.dev.wendy.sh:443":  devCustodianPublicKey,
	"api.dev.wendy.dev:443": devCustodianPublicKey,
	"api.wendy.dev:443":     prodCustodianPublicKey,
}

// CustodianKey returns the pinned custodian public key and its key id for the
// Cloud API endpoint cloud, or ErrNoCustodian when none is pinned for it.
func CustodianKey(cloud string) (publicKey []byte, keyID string, err error) {
	h := custodianKeys[cloud]
	if h == "" {
		return nil, "", ErrNoCustodian
	}
	pub, err := hex.DecodeString(h)
	if err != nil {
		return nil, "", err
	}
	return pub, KeyID(pub), nil
}
