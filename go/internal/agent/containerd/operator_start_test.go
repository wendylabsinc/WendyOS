package containerd

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"net/url"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/operatorpermission"
)

// Starting an existing admin or build app is host access: an operator
// certificate needs device:shell for it, as deploying the app did.
func TestPrivilegedStartNeedsShell(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	p := &operatorpermission.Policy{Enforce: true, Scope: certs.Scope{TenantUUID: tenant}}
	operator := func(claims ...string) context.Context {
		u, _ := url.Parse("spiffe://wendy.sh/tenant/" + tenant + "/operator/alice")
		var values []asn1.RawValue
		for _, c := range claims {
			values = append(values, asn1.RawValue{Tag: 12, Bytes: []byte(c)})
		}
		der, _ := asn1.Marshal(values)
		leaf := &x509.Certificate{URIs: []*url.URL{u}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Minute), Extensions: []pkix.Extension{{Id: operatorpermission.OID, Value: der}}}
		return operatorpermission.WithCaller(context.Background(), p, leaf)
	}
	labels := func(entitlement string) map[string]string {
		return map[string]string{appconfig.EntitlementAnnotationKeyPrefix + entitlement: ""}
	}
	control := operator("entitlement:deployment:control-container:allow")
	for _, c := range []struct {
		name   string
		ctx    context.Context
		labels map[string]string
		ok     bool
	}{
		{"control admin", control, labels(appconfig.EntitlementAdmin), false},
		{"control build", control, labels(appconfig.EntitlementBuild), false},
		{"control gpu", control, labels(appconfig.EntitlementGPU), true},
		{"shell admin", operator("entitlement:deployment:control-container:allow", "entitlement:device:shell:allow"), labels(appconfig.EntitlementAdmin), true},
		{"no operator call", context.Background(), labels(appconfig.EntitlementAdmin), true},
	} {
		if err := privilegedStartError(c.ctx, c.labels); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok %v", c.name, err, c.ok)
		}
	}
}
