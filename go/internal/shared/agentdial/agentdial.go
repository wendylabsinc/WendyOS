// Package agentdial resolves Wendy agent addresses and connects under the
// caller's selected identity, preserving saved pins across retries and routes.
package agentdial

import (
	"context"
	"crypto"
	"net"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/linklocal"
	"github.com/wendylabsinc/wendy/go/internal/shared/localkey"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// Dialer holds the transport and discovery hooks for a single client.
// Construct it with New and finish configuring it before concurrent use.
type Dialer struct {
	WarnLocalKey         func(context.Context, error)
	VMPort               func(name string) (int, bool)
	LoopbackVM           func(port int) (string, bool)
	PinMismatch          func(*grpcclient.AgentConnection) (*devicepin.PinMismatchError, bool)
	IdentityMismatch     func(*grpcclient.AgentConnection) (*certs.IdentityMismatchError, bool)
	ConnectPlaintext     func(ctx context.Context, address string) (*grpcclient.AgentConnection, error)
	LoadPinConfig        func() (*config.Config, error)
	DialTarget           func(ctx context.Context, target Target) (*grpcclient.AgentConnection, error, error)
	DialWithCerts        func(ctx context.Context, target Target, allCerts []config.CertificateInfo) (*grpcclient.AgentConnection, error, error)
	DialLocal            func(ctx context.Context, target Target, candidates []string) (*grpcclient.AgentConnection, LocalDialResult, error)
	CachedReachable      func(ctx context.Context, conn *grpcclient.AgentConnection, err error) bool
	DialCached           func(ctx context.Context, e discoverycache.Entry, pinKey string) (*grpcclient.AgentConnection, error, LKGOutcome)
	StoredCertificates   func() ([]config.CertificateInfo, error)
	TCPDial              func(_ string, addr string, timeout time.Duration) (net.Conn, error)
	DeviceLinkDial       func(ctx context.Context, addr string) (net.Conn, error)
	LoadCache            func() (*discoverycache.Cache, error)
	BrowseLAN            func(ctx context.Context, timeout time.Duration) ([]models.LANDevice, error)
	LookupHost           func(ctx context.Context, host string) ([]string, error)
	ResolveOrganizations func(ctx context.Context, userCerts []config.CertificateInfo) map[int32]string
	DialCandidate        func(ctx context.Context, walk *Walk, candidate string, isPrimary bool) (*grpcclient.AgentConnection, error)
	OpenLocalPinStore    func() (*devicepin.Store, error)
	LocalOperatorKey     func() (crypto.Signer, error)
	AddrOnLink           func(addr string) bool
	CableAnswers         func(ctx context.Context, addr string, host string) bool
	RouteInterface       func(rawIP string) string
	InterfacePreference  func(name string) RoutePreference
	CandidatePreference  func(rawIP string) RoutePreference
	VMStatuses           func() ([]vm.Status, error)
}

// New returns an independent dialer with the system discovery and transport defaults.
func New() *Dialer {
	driver := &Dialer{}
	driver.VMPort = driver.runningVMAgentPort
	driver.LoopbackVM = driver.RunningVMOnLoopbackPort
	driver.PinMismatch = (*grpcclient.AgentConnection).PinMismatch
	driver.IdentityMismatch = (*grpcclient.AgentConnection).IdentityMismatch
	driver.ConnectPlaintext = grpcclient.Connect
	driver.LoadPinConfig = config.Load
	driver.DialTarget = driver.Dial
	driver.DialWithCerts = driver.WithCerts
	driver.DialLocal = driver.dialLocalOperator
	driver.CachedReachable = CacheFastPathReachable
	driver.DialCached = driver.dialCached
	driver.StoredCertificates = storedCerts
	driver.TCPDial = func(_, addr string, timeout time.Duration) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		return driver.DeviceLinkDial(ctx, addr)
	}
	driver.DeviceLinkDial = linklocal.Dial
	driver.LoadCache = discoverycache.Load
	driver.BrowseLAN = func(ctx context.Context, timeout time.Duration) ([]models.LANDevice, error) {
		services, err := discovery.BrowseMDNSServices(ctx, "_wendyos._udp", timeout)
		if err != nil {
			return nil, err
		}
		devices := make([]models.LANDevice, 0, len(services))
		for _, svc := range services {
			devices = append(devices, models.LANDevice{
				Hostname:         svc.Hostname,
				IPAddress:        svc.IPAddress,
				WiredAddresses:   discovery.ParseWiredTXT(svc.TXTRecords["wired"]),
				Port:             svc.Port,
				NetworkInterface: svc.InterfaceName,
			})
		}
		return devices, nil
	}
	driver.LookupHost = func(ctx context.Context, host string) ([]string, error) {
		return net.DefaultResolver.LookupHost(ctx, host)
	}
	driver.ResolveOrganizations = resolveUserOrgNames
	driver.DialCandidate = func(ctx context.Context, walk *Walk, candidate string, isPrimary bool) (*grpcclient.AgentConnection, error) {
		return walk.DialAddr(ctx, candidate, isPrimary)
	}
	driver.OpenLocalPinStore = pintarget.OpenLocalPinStore
	driver.LocalOperatorKey = func() (crypto.Signer, error) {
		path, err := localkey.Path()
		if err != nil {
			return nil, err
		}
		return localkey.LoadOrCreate(path)
	}
	driver.AddrOnLink = discovery.OnLink
	driver.CableAnswers = discovery.CableAnswers
	driver.RouteInterface = routeInterfaceForIP
	driver.InterfacePreference = networkInterfaceRoutePreference
	driver.CandidatePreference = driver.dialCandidateRoutePreference
	driver.VMStatuses = pintarget.Statuses
	return driver
}

var standard = New()

// ConnectKeyed dials an agent under pinKey. An empty key derives the identity
// from the original address before resolution. The second result is the mTLS
// diagnostic, which may accompany a successful connection on another transport.
// Callers must check the third result for failure and close a returned connection.
func ConnectKeyed(ctx context.Context, plaintextAddr, pinKey string, extraCandidates ...string) (*grpcclient.AgentConnection, error, error) {
	return standard.ConnectKeyed(ctx, plaintextAddr, pinKey, extraCandidates...)
}

// WithCerts tries the supplied credentials against the selected target.
// Like ConnectKeyed it returns a connection, a TLS diagnostic and a final error.
func WithCerts(ctx context.Context, target Target, allCerts []config.CertificateInfo) (*grpcclient.AgentConnection, error, error) {
	return standard.WithCerts(ctx, target, allCerts)
}

// HasSavedLocalDeviceKey reports whether a local operator key governs name.
func HasSavedLocalDeviceKey(name string) bool { return standard.HasSavedLocalDeviceKey(name) }

// NewTarget looks up the pin for the requested name before dialing addr.
func NewTarget(pinKey, addr string) Target { return standard.NewTarget(pinKey, addr) }

// NewTargetCandidates binds all routes to one saved device identity.
func NewTargetCandidates(pinKey string, addrs []string) Target {
	return standard.NewTargetCandidates(pinKey, addrs)
}

// PinKeyForAddr derives the requested identity key before resolving an address.
func PinKeyForAddr(addr string) string { return standard.PinKeyForAddr(addr) }

// ResolveAddrCandidates returns routes in dial order, with addr as a fallback.
func ResolveAddrCandidates(ctx context.Context, addr string) []string {
	return standard.ResolveAddrCandidates(ctx, addr)
}
