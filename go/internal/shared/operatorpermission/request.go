package operatorpermission

import (
	"context"
	"crypto/x509"
	"encoding/json"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RequestPermission identifies a container configuration that grants host-level
// administration. Deploy permission alone must not grant the agent admin socket
// or the privileged-equivalent build entitlement.
func RequestPermission(req any) (string, error) {
	configured, ok := req.(interface{ GetAppConfig() []byte })
	if !ok || len(configured.GetAppConfig()) == 0 {
		return "", nil
	}
	var cfg appconfig.AppConfig
	if err := json.Unmarshal(configured.GetAppConfig(), &cfg); err != nil {
		return "", status.Error(codes.InvalidArgument, "invalid app config")
	}
	if (cfg.Hooks != nil && cfg.Hooks.PostStart != nil && cfg.Hooks.PostStart.Agent != "") || Privileged(cfg.Entitlements) {
		return DeviceShell, nil
	}
	for _, service := range cfg.Services {
		if service != nil && Privileged(service.Entitlements) {
			return DeviceShell, nil
		}
	}
	return "", nil
}

// Privileged reports whether es holds the admin or the privileged-equivalent
// build entitlement: running such an app is host access, so it needs
// device:shell on top of the deployment permission.
func Privileged(es []appconfig.Entitlement) bool {
	for _, e := range es {
		if e.Type == appconfig.EntitlementAdmin || e.Type == appconfig.EntitlementBuild {
			return true
		}
	}
	return false
}

type callerKey struct{}

type caller struct {
	policy *Policy
	leaf   *x509.Certificate
}

// WithCaller carries an operator call's certificate and policy into its
// handler, for checks that depend on device state.
func WithCaller(ctx context.Context, p *Policy, leaf *x509.Certificate) context.Context {
	return context.WithValue(ctx, callerKey{}, caller{p, leaf})
}

// CheckCaller checks permission for the operator call ctx belongs to. A
// context without one (boot, restart, postbox, Closed or Open devices) is not
// an operator certificate call and passes.
func CheckCaller(ctx context.Context, permission, operation string) error {
	c, ok := ctx.Value(callerKey{}).(caller)
	if !ok {
		return nil
	}
	return c.policy.Check(c.leaf, permission, operation)
}
