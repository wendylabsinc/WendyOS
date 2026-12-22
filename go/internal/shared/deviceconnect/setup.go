package deviceconnect

import (
	"context"
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SetupPurpose limits plaintext setup probes to explicit enrollment and Wi-Fi.
type SetupPurpose int

const (
	SetupEnrollment SetupPurpose = iota + 1
	SetupWiFi
)

// UnboundSetup checks a first-boot endpoint before an ordinary management
// dial. It never overrides a saved identity, including a local device key or
// an incomplete pin. A successful probe returns an unverified connection
// owned by the caller. Ask for consent before sending secrets over it.
//
// A false handled result sends the caller back to its authenticated resolver.
// Wi-Fi preserves normal resolution on probe failures. Enrollment reports
// those failures directly except when a closed device needs a local key.
func UnboundSetup(ctx context.Context, driver *agentdial.Dialer, purpose SetupPurpose, pinKey, addr string, extraCandidates ...string) (*grpcclient.AgentConnection, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	if purpose != SetupEnrollment && purpose != SetupWiFi {
		return nil, true, errors.New("invalid device setup purpose")
	}
	wifi := purpose == SetupWiFi
	if driver == nil {
		driver = agentdial.New()
	}
	if allowed, err := setupAllowed(driver, pinKey, wifi); err != nil || !allowed {
		return nil, err != nil, err
	}
	conn, err := EnrollmentPlaintext(ctx, driver, append(driver.ResolveAddrCandidates(ctx, addr), extraCandidates...))
	if err != nil {
		// A Closed device refuses a caller without a key (PermissionDenied).
		if (wifi && ctx.Err() == nil) || (!wifi && status.Code(err) == codes.PermissionDenied) {
			return nil, false, nil
		}
		return nil, true, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, agentdial.AgentPlaintextProbeTimeout)
	defer cancel()
	state, err := agentdial.DeviceProvisioning(probeCtx, conn)
	if err != nil || state.GetNotProvisioned() == nil {
		conn.Close()
		if wifi && ctx.Err() == nil {
			return nil, false, nil
		}
		if err == nil {
			err = fmt.Errorf("explicit setup requires an unprovisioned device; enrolled-device management requires a trusted expected identity")
		}
		return nil, true, err
	}
	// A Closed device with keyless apps can answer the plaintext probe.
	// Management commands must use the ordinary authenticated resolver.
	access, err := agentpbv2.NewWendyAccessServiceClient(conn.Conn).GetAccess(probeCtx, &agentpbv2.GetAccessRequest{})
	if err != nil && status.Code(err) != codes.Unimplemented {
		conn.Close()
		if wifi && ctx.Err() == nil {
			return nil, false, nil
		}
		return nil, true, err
	}
	if err == nil && access.GetShape() != agentpbv2.AccessShape_ACCESS_SHAPE_OPEN {
		conn.Close()
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		conn.Close()
		return nil, true, err
	}
	// Another process can save a device binding during a probe. A successful
	// first-boot reply must not override that newly recorded identity.
	if allowed, err := setupAllowed(driver, pinKey, wifi); err != nil || !allowed {
		conn.Close()
		return nil, err != nil, err
	}
	conn.DevicePinKey = pinKey
	conn.NoSavedIdentity = true
	return conn, true, nil
}

func setupAllowed(driver *agentdial.Dialer, pinKey string, wifi bool) (bool, error) {
	cfg, err := driver.LoadPinConfig()
	if err != nil {
		return false, err
	}
	if _, _, pinned := agentdial.LookupPin(cfg, pinKey); pinned {
		return false, nil
	}
	// A device key pinned locally (Closed when last reached) is a saved
	// identity too; the ladder refuses to reach it in the clear.
	if pinKey != "" {
		store, err := driver.OpenLocalPinStore()
		if err != nil {
			return false, agentdial.RefuseIdentity("cannot check the device key for %q: %v", pinKey, err)
		}
		if store.Has(devicepin.LocalPinKey(pinKey)) {
			return false, nil
		}
	}
	if wifi && !hasCertificates(cfg) {
		// The ordinary ladder already dials plaintext without certificates.
		return false, nil
	}
	return true, nil
}

func hasCertificates(cfg *config.Config) bool {
	for _, auth := range cfg.Auth {
		if len(auth.Certificates) > 0 {
			return true
		}
	}
	return false
}

// EnrollmentPlaintext opens the first live agent from a captured list of
// addresses. It does not authenticate the device. Only use this for an explicit
// setup probe or for enrollment following a confirmed identity override.
func EnrollmentPlaintext(ctx context.Context, driver *agentdial.Dialer, candidates []string) (*grpcclient.AgentConnection, error) {
	if driver == nil {
		driver = agentdial.New()
	}
	if len(candidates) == 0 {
		return nil, errors.New("missing setup address")
	}
	var failures []error
	for _, addr := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, err := driver.ConnectPlaintext(ctx, addr)
		if err == nil {
			// Connect is lazy. Require a live agent before sending enrollment
			// material, and give each candidate a bounded probe.
			probeCtx, cancel := context.WithTimeout(ctx, agentdial.AgentPlaintextProbeTimeout)
			version, probeErr := conn.AgentService.GetAgentVersion(probeCtx, &agentpb.GetAgentVersionRequest{})
			cancel()
			if probeErr == nil {
				conn.CacheAgentVersion(version)
				return conn, nil
			}
			conn.Close()
			err = probeErr
		}
		failures = append(failures, fmt.Errorf("%s: %w", addr, err))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errors.Join(failures...)
}
