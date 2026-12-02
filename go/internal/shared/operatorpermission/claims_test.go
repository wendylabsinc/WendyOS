package operatorpermission

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"maps"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/rpcauth"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const tenant = "11111111-1111-4111-8111-111111111111"
const device = "22222222-2222-4222-8222-222222222222"

func testLeaf(t *testing.T, values ...string) *x509.Certificate {
	t.Helper()
	u, _ := url.Parse("spiffe://wendy.sh/tenant/" + tenant + "/operator/test")
	leaf := &x509.Certificate{URIs: []*url.URL{u}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(4 * time.Minute)}
	if values != nil {
		var data []asn1.RawValue
		for _, v := range values {
			data = append(data, asn1.RawValue{Tag: 12, Bytes: []byte(v)})
		}
		der, err := asn1.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		leaf.Extensions = []pkix.Extension{{Id: OID, Value: der}}
	}
	return leaf
}
func TestPolicy(t *testing.T) {
	cases := []struct {
		name   string
		claims []string
		perm   string
		ok     bool
	}{
		{"sign-in read", nil, "device:read", false},
		{"org-wide allow", []string{"entitlement:device:shell:allow"}, "device:shell", true},
		{"non-canonical deny", []string{"entitlement:device:*:allow", "entitlement:device:shell:device:" + strings.ReplaceAll(device, "-", "") + ":deny"}, "device:shell", false},
		{"identity shell", nil, "device:shell", false},
		{"identity logs", nil, "device:logs", false},
		{"empty extension", []string{}, "device:read", false},
		{"target allow", []string{"entitlement:device:shell:device:" + device + ":allow"}, "device:shell", true},
		{"wrong target", []string{"entitlement:device:shell:device:other:allow"}, "device:shell", false},
		{"category wildcard", []string{"entitlement:device:*:device:" + device + ":allow"}, "device:shell", true},
		{"deny wins", []string{"entitlement:device:*:allow", "entitlement:device:shell:device:" + device + ":deny"}, "device:shell", false},
		{"deny first", []string{"entitlement:device:shell:deny", "entitlement:device:*:allow"}, "device:shell", false},
		{"unresolved site allow", []string{"entitlement:device:shell:site:site1:allow"}, "device:shell", false},
		{"unresolved tag deny", []string{"entitlement:device:*:allow", "entitlement:device:shell:tag:lab:deny"}, "device:shell", false},
		{"wrong permission", []string{"entitlement:device:update:allow"}, "device:software", false},
		{"unknown operation", []string{"entitlement:device:*:allow"}, "", false},
		{"malformed deny", []string{"entitlement:device:*:allow", "entitlement:device:shell:future:foo:deny"}, "device:shell", false},
	}
	p := Policy{Enforce: true, Scope: certs.Scope{TenantUUID: tenant}, DeviceUUID: device}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := p.Decide(testLeaf(t, tc.claims...), tc.perm); (err == nil) != tc.ok {
				t.Fatalf("Decide()=%v want allowed %v", err, tc.ok)
			}
		})
	}
	for _, change := range []string{"tenant", "device", "expired", "lifetime"} {
		t.Run(change, func(t *testing.T) {
			leaf := testLeaf(t, "entitlement:device:shell:allow")
			switch change {
			case "tenant":
				leaf.URIs[0].Path = "/tenant/33333333-3333-4333-8333-333333333333/operator/test"
			case "device":
				leaf.URIs[0].Path = "/tenant/" + tenant + "/device/" + device
			case "expired":
				leaf.NotAfter = time.Now().Add(-time.Second)
			case "lifetime":
				leaf.NotBefore = time.Now().Add(-time.Hour)
			}
			if p.Decide(leaf, "device:shell") == nil {
				t.Fatal("accepted invalid identity or lifetime")
			}
		})
	}
}

// A device whose clock is behind admits a fresh certificate at the TLS
// handshake (clock floor); the policy must not refuse what TLS admitted.
func TestPolicyClockBehind(t *testing.T) {
	p := Policy{Enforce: true, Scope: certs.Scope{TenantUUID: tenant}, DeviceUUID: device, Now: func() time.Time { return time.Now().Add(-time.Hour) }}
	leaf := testLeaf(t, "entitlement:device:shell:allow")
	if err := p.Decide(leaf, DeviceShell); err != nil {
		t.Fatalf("refused a certificate TLS admitted: %v", err)
	}
}

// A sign-in certificate reaches the discovery set and nothing else.
func TestDiscoverySet(t *testing.T) {
	p := Policy{Enforce: true, Scope: certs.Scope{TenantUUID: tenant}, DeviceUUID: device}
	signIn := testLeaf(t)
	if err := p.CheckRPC(signIn, "/wendy.agent.services.v1.WendyAgentService/GetAgentVersion"); err != nil {
		t.Fatalf("discovery refused: %v", err)
	}
	if err := p.CheckRPC(signIn, "/wendy.agent.services.v2.WendyContainerService/ListContainers"); err == nil {
		t.Fatal("sign-in certificate read containers")
	}
}

func TestRefusalReasons(t *testing.T) {
	p := Policy{Enforce: true, Scope: certs.Scope{TenantUUID: tenant}, DeviceUUID: device}
	expired := testLeaf(t, "entitlement:device:shell:allow")
	expired.NotAfter = time.Now().Add(-time.Second)
	for _, tc := range []struct {
		leaf            *x509.Certificate
		reason, message string
	}{
		{testLeaf(t), rpcauth.EntitlementRequired, "This device needs an entitled certificate for device:shell. Update the Wendy CLI and run the command again."},
		{testLeaf(t, "entitlement:device:logs:allow"), rpcauth.EntitlementDenied, "Your certificate does not grant device:shell on this device. Ask an organization Owner or Admin to give you a device role that includes it (Console → Access → Grant access)."},
		{expired, rpcauth.EntitlementExpired, "Your access ended when the certificate expired. Run the command again."},
	} {
		st := status.Convert(p.Decide(tc.leaf, DeviceShell))
		var info *errdetails.ErrorInfo
		for _, d := range st.Details() {
			info, _ = d.(*errdetails.ErrorInfo)
		}
		if st.Code() != codes.PermissionDenied || st.Message() != tc.message || info == nil || info.Reason != tc.reason || info.Metadata[rpcauth.PermissionMetadata] != DeviceShell {
			t.Errorf("refusal = %v %q %v, want %s %q", st.Code(), st.Message(), info, tc.reason, tc.message)
		}
	}
}

func TestStrictDER(t *testing.T) {
	good := testLeaf(t, "entitlement:device:read:allow").Extensions[0].Value
	for name, data := range map[string][]byte{"trailing": append(append([]byte{}, good...), 0), "not sequence": {0x0c, 0}, "printable string": {0x30, 3, 0x13, 1, 'x'}, "invalid utf8": {0x30, 3, 0x0c, 1, 0xff}, "oversized": make([]byte, MaxEncodedBytes+1)} {
		t.Run(name, func(t *testing.T) {
			leaf := testLeaf(t)
			leaf.Extensions = []pkix.Extension{{Id: OID, Value: data}}
			if _, _, err := Parse(leaf); err == nil {
				t.Fatal("accepted invalid DER")
			}
		})
	}
	leaf := testLeaf(t, "entitlement:device:read:allow")
	leaf.Extensions = append(leaf.Extensions, leaf.Extensions[0])
	if _, _, err := Parse(leaf); err == nil {
		t.Fatal("duplicate accepted")
	}
}

// The enrolled table is the design's (B3) classification; a changed count is a
// reclassification that needs the design changed first. Coverage against the
// generated RPCs is TestEveryAgentMethodHasARole (interceptor).
func TestEnrolledTable(t *testing.T) {
	counts := map[string]int{}
	for _, permission := range rpcPermissions {
		counts[permission]++
	}
	want := map[string]int{DeviceRead: 75, DeviceNetwork: 22, DeviceMedia: 18, DeviceData: 18, DeviceRobotics: 15, DeploymentCreate: 13, DeviceSoftware: 10, DeviceShell: 10, Denied: 10, DeviceLogs: 7, DeploymentControlContainer: 4, TunnelConnect: 3, DeviceDelete: 2}
	if !maps.Equal(counts, want) {
		t.Errorf("permission counts = %v, want %v", counts, want)
	}
	for method := range discovery {
		if RPCPermission(method) != DeviceRead {
			t.Errorf("discovery method %s is not a read", method)
		}
	}
	if RPCPermission("/new.Service/Mutate") != Denied {
		t.Fatal("unknown method allowed")
	}
}

func FuzzEntitlementDER(f *testing.F) {
	f.Add([]byte{0x30, 0})
	f.Add([]byte("not DER"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, _ = Parse(&x509.Certificate{Extensions: []pkix.Extension{{Id: OID, Value: data}}})
	})
}

func TestPrivilegedAppConfiguration(t *testing.T) {
	for _, tc := range []struct {
		json string
		want string
		bad  bool
	}{
		{`{"entitlements":[{"type":"network"}]}`, "", false},
		{`{"entitlements":[{"type":"admin"}]}`, "device:shell", false},
		{`{"services":{"worker":{"entitlements":[{"type":"build"}]}}}`, "device:shell", false},
		{`invalid`, "", true},
	} {
		permission, err := RequestPermission(&appConfigRequest{data: []byte(tc.json)})
		if permission != tc.want || (err != nil) != tc.bad {
			t.Fatalf("permission=%q err=%v", permission, err)
		}
	}
}

type appConfigRequest struct{ data []byte }

func (r *appConfigRequest) GetAppConfig() []byte { return r.data }

func TestModes(t *testing.T) {
	u, _ := url.Parse("spiffe://wendy.sh/tenant/" + tenant + "/device/" + device)
	cfg := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{selfSigned(t, u)}}}}
	for _, tc := range []struct {
		env     string
		enforce bool
		ok      bool
	}{{"", false, true}, {"audit", false, true}, {"enforce", true, true}, {"Enforce", false, false}, {"off", false, false}} {
		t.Setenv("WENDY_OPERATOR_PERMISSIONS", tc.env)
		p, err := FromTLS(cfg, nil)
		if (err == nil) != tc.ok || (err == nil && p.Enforce != tc.enforce) {
			t.Errorf("mode %q: policy %+v err %v", tc.env, p, err)
		}
	}
	if DefaultMode != "audit" {
		t.Error("enforcement is on by default; the switch-on is a release decision")
	}
}

func selfSigned(t *testing.T, u *url.URL) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), URIs: []*url.URL{u}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}
