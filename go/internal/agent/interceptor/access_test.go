package interceptor

import (
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	_ "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Every agent call has exactly one role, and the table names no call that
// does not exist. A new agent RPC fails this test until it gets a role.
func TestEveryAgentMethodHasARole(t *testing.T) {
	agentMethods := map[string]bool{}
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		if !strings.HasPrefix(string(fd.Package()), "wendy.agent.services.") {
			return true
		}
		for i := 0; i < fd.Services().Len(); i++ {
			s := fd.Services().Get(i)
			for j := 0; j < s.Methods().Len(); j++ {
				agentMethods[fmt.Sprintf("/%s/%s", s.FullName(), s.Methods().Get(j).Name())] = true
			}
		}
		return true
	})
	if len(agentMethods) == 0 {
		t.Fatal("no agent methods registered; the test would pass vacuously")
	}
	for m := range agentMethods {
		if !mapped(m) {
			t.Errorf("%s has no role in methodRoles (access_table.go): give it owner, operator, viewer or anyone", m)
		}
	}
	for m := range methodRoles {
		if !agentMethods[m] {
			t.Errorf("methodRoles names %s, which no agent proto defines", m)
		}
	}
}

// The keyless set is the fixed 20-call deploy-and-manage-apps set, never the
// host shell nor anything above operator.
func TestKeylessSetIsTheAppsSet(t *testing.T) {
	if len(keylessMethods) != 20 {
		t.Fatalf("keyless set has %d calls, want the 20 of the apps set", len(keylessMethods))
	}
	for m := range keylessMethods {
		role, ok := methodRoles[m]
		if !ok || role > operator {
			t.Errorf("keyless %s: role %v mapped %v", m, role, ok)
		}
	}
	if methodRoles["/wendy.agent.services.v1.WendyShellService/HostShell"] != owner {
		t.Error("host shell is not owner only")
	}
}

func spkiOf(t *testing.T) []byte {
	t.Helper()
	k, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(k.Public())
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func keyCtx(spki []byte) context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{{RawSubjectPublicKeyInfo: spki}},
	}}})
}

func TestClosedAuthorizer(t *testing.T) {
	keys, err := trustedkeys.Open(filepath.Join(t.TempDir(), trustedkeys.FileName))
	if err != nil {
		t.Fatal(err)
	}
	ownerKey, opKey, viewKey, strangerKey := spkiOf(t), spkiOf(t), spkiOf(t), spkiOf(t)
	o, err := keys.Close(ownerKey, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keys.Add(opKey, trustedkeys.RoleOperator, "", o.Fingerprint(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := keys.Add(viewKey, trustedkeys.RoleViewer, "", o.Fingerprint(), time.Now()); err != nil {
		t.Fatal(err)
	}

	const (
		listApps  = "/wendy.agent.services.v1.WendyContainerService/ListContainers"
		startApp  = "/wendy.agent.services.v1.WendyContainerService/StartContainer"
		wifi      = "/wendy.agent.services.v2.WendyWiFiService/ConnectToWiFi"
		shell     = "/wendy.agent.services.v1.WendyShellService/HostShell"
		addKey    = agentpbv2.WendyAccessService_AddTrustedKey_FullMethodName
		getAccess = agentpbv2.WendyAccessService_GetAccess_FullMethodName
		enroll    = "/wendy.agent.services.v2.WendyProvisioningService/StartACMEProvisioning"
		unknown   = "/wendy.agent.services.v2.Nope/Nope"
	)
	hook := func(ctx context.Context) context.Context {
		return metadata.NewIncomingContext(ctx, metadata.Pairs(appconfig.PostStartAgentHookMetadataKey, "id"))
	}
	keyAuthz := &ClosedAuthorizer{Logger: zap.NewNop(), Listener: ClosedKeyListener, Keys: keys}
	keyless := &ClosedAuthorizer{Logger: zap.NewNop(), Listener: ClosedKeylessListener, Keys: keys}
	socket := &ClosedAuthorizer{Logger: zap.NewNop(), Listener: ClosedAdminSocket, Keys: keys}

	type tc struct {
		name   string
		a      *ClosedAuthorizer
		ctx    context.Context
		method string
		ok     bool
	}
	run := func(cases []tc) {
		t.Helper()
		for _, c := range cases {
			_, err := c.a.authorize(c.ctx, c.method)
			if (err == nil) != c.ok {
				t.Errorf("%s: err=%v, want allowed=%v", c.name, err, c.ok)
			}
			if err != nil && status.Code(err) != codes.PermissionDenied {
				t.Errorf("%s: code %v, want PermissionDenied", c.name, status.Code(err))
			}
		}
	}
	bg := context.Background()
	run([]tc{
		{"viewer reads", keyAuthz, keyCtx(viewKey), listApps, true},
		{"viewer cannot start apps", keyAuthz, keyCtx(viewKey), startApp, false},
		{"operator starts apps", keyAuthz, keyCtx(opKey), startApp, true},
		{"operator changes wifi", keyAuthz, keyCtx(opKey), wifi, true},
		{"operator has no shell", keyAuthz, keyCtx(opKey), shell, false},
		{"operator cannot manage keys", keyAuthz, keyCtx(opKey), addKey, false},
		{"operator cannot enroll", keyAuthz, keyCtx(opKey), enroll, false},
		{"operator cannot send the root hook", keyAuthz, hook(keyCtx(opKey)), startApp, false},
		{"owner shell", keyAuthz, keyCtx(ownerKey), shell, true},
		{"owner manages keys", keyAuthz, keyCtx(ownerKey), addKey, true},
		{"owner enrolls", keyAuthz, keyCtx(ownerKey), enroll, true},
		{"owner sends the root hook", keyAuthz, hook(keyCtx(ownerKey)), startApp, true},
		{"untrusted key", keyAuthz, keyCtx(strangerKey), listApps, false},
		{"no peer", keyAuthz, bg, listApps, false},
		{"unknown method, owner", keyAuthz, keyCtx(ownerKey), unknown, false},
		{"keyless off: apps refused", keyless, bg, listApps, false},
		{"keyless: anyone reads the shape", keyless, bg, getAccess, true},
		{"admin socket is operator", socket, bg, startApp, true},
		{"admin socket cannot manage keys", socket, bg, addKey, false},
		{"admin socket cannot enroll", socket, bg, enroll, false},
	})

	// Each of these reaches root (an unsigned agent or OS image, a kernel
	// module, MCU firmware, the privileged build host), so only the owner may
	// call it: not an operator key, and not an admin app's socket.
	for _, m := range []string{
		"/wendy.agent.services.v1.WendyAgentService/UpdateAgent",
		"/wendy.agent.services.v1.WendyAgentService/UpdateOS",
		"/wendy.agent.services.v2.WendyAgentUpdateService/StartOnlineUpdate",
		"/wendy.agent.services.v2.WendyAgentUpdateService/UpdateAgent",
		"/wendy.agent.services.v2.WendyArduinoMcuService/FlashSketch",
		"/wendy.agent.services.v2.WendyBuildService/SetBuildHostEnabled",
		"/wendy.agent.services.v2.WendyDriverService/InstallDriver",
		"/wendy.agent.services.v2.WendyOSUpdateService/UpdateOS",
	} {
		run([]tc{
			{"operator: " + m, keyAuthz, keyCtx(opKey), m, false},
			{"admin socket: " + m, socket, bg, m, false},
			{"owner: " + m, keyAuthz, keyCtx(ownerKey), m, true},
		})
	}

	if err := keys.SetKeylessApps(true, o.Fingerprint()); err != nil {
		t.Fatal(err)
	}
	run([]tc{
		{"keyless on: apps set", keyless, bg, startApp, true},
		{"keyless on: outside the set", keyless, bg, wifi, false},
		{"keyless on: no shell", keyless, bg, shell, false},
		{"keyless on: no root hook", keyless, hook(bg), startApp, false},
	})
	// The deploy path refuses entitlements by this role (build needs owner).
	for _, c := range []struct {
		name string
		a    *ClosedAuthorizer
		ctx  context.Context
		want trustedkeys.Role
	}{
		{"keyless", keyless, bg, trustedkeys.RoleNone},
		{"operator key", keyAuthz, keyCtx(opKey), trustedkeys.RoleOperator},
		{"admin socket", socket, bg, trustedkeys.RoleOperator},
		{"owner key", keyAuthz, keyCtx(ownerKey), trustedkeys.RoleOwner},
	} {
		ctx, err := c.a.authorize(c.ctx, startApp)
		if role, ok := trustedkeys.CallerRole(ctx); err != nil || !ok || role != c.want {
			t.Errorf("%s: caller role %v (marked %v, err %v), want %v", c.name, role, ok, err, c.want)
		}
	}
}

// A stream ends with a permission error once its key is removed, whether its
// handler watches its context or only sends; another key's stream goes on.
// Certificate expiry ends an enrolled caller's stream the same way.
func TestStreamsEndWithTheirAccess(t *testing.T) {
	keys, err := trustedkeys.Open(filepath.Join(t.TempDir(), trustedkeys.FileName))
	if err != nil {
		t.Fatal(err)
	}
	ownerKey, victimKey := spkiOf(t), spkiOf(t)
	o, err := keys.Close(ownerKey, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	victim, err := keys.Add(victimKey, trustedkeys.RoleOwner, "", o.Fingerprint(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	spkiByName := map[string][]byte{"owner": ownerKey, "victim": victimKey}
	expiry := map[string]time.Time{"owner": time.Now().Add(time.Hour), "victim": time.Now().Add(time.Hour), "unrelated expired": time.Now().Add(time.Hour), "expiring": time.Now().Add(300 * time.Millisecond)}
	// Stands in for the TLS handshake: the peer carries the key named in the
	// metadata.
	asKey := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		name := metadata.ValueFromIncomingContext(ss.Context(), "key")[0]
		offer := []*x509.Certificate{
			{RawSubjectPublicKeyInfo: spkiByName[name], NotAfter: expiry[name], ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
		}
		if name == "unrelated expired" {
			// The client also sent a certificate the verified path does not use.
			offer = append(offer, &x509.Certificate{NotAfter: time.Now().Add(-time.Hour)})
		}
		p := &peer.Peer{AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{PeerCertificates: offer}}}
		return h(srv, &callerStream{ServerStream: ss, ctx: peer.NewContext(ss.Context(), p)})
	}
	authz := &ClosedAuthorizer{Logger: zap.NewNop(), Listener: ClosedKeyListener, Keys: keys}
	certExpiry := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		if name := metadata.ValueFromIncomingContext(ss.Context(), "key")[0]; name == "owner" || name == "victim" {
			return authz.Stream()(srv, ss, info, h)
		}
		return StreamMTLSInterceptor(zap.NewNop(), certs.Scope{}, OrgModeOff)(srv, ss, info, h)
	}
	const method = "/wendy.agent.services.v1.WendyShellService/HostShell"
	srv := grpc.NewServer(grpc.ChainStreamInterceptor(asKey, certExpiry))
	srv.RegisterService(&grpc.ServiceDesc{
		ServiceName: "wendy.agent.services.v1.WendyShellService",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{StreamName: "HostShell", ServerStreams: true, ClientStreams: true,
			Handler: func(_ any, ss grpc.ServerStream) error {
				var mode wrapperspb.StringValue
				if err := ss.RecvMsg(&mode); err != nil {
					return err
				}
				for {
					if err := ss.SendMsg(&mode); err != nil {
						return err
					}
					if mode.GetValue() == "watches context" {
						<-ss.Context().Done()
						return nil
					}
					time.Sleep(10 * time.Millisecond)
				}
			}}},
	}, nil)
	lis := bufconn.Listen(1 << 20)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///device",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	open := func(key, mode string) grpc.ClientStream {
		t.Helper()
		st, err := conn.NewStream(metadata.AppendToOutgoingContext(ctx, "key", key), &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, method)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SendMsg(wrapperspb.String(mode)); err != nil {
			t.Fatal(err)
		}
		if err := st.RecvMsg(new(wrapperspb.StringValue)); err != nil {
			t.Fatalf("%s %s: stream did not open: %v", key, mode, err)
		}
		return st
	}
	ending := map[string]grpc.ClientStream{
		"removed key, handler watches context": open("victim", "watches context"),
		"removed key, handler only sends":      open("victim", "only sends"),
		"expired certificate":                  open("expiring", "only sends"),
	}
	survivors := map[string]grpc.ClientStream{
		"another key": open("owner", "only sends"),
		"an unrelated expired certificate offered": open("unrelated expired", "only sends"),
	}

	if _, err := keys.Remove(victim.Fingerprint(), o.Fingerprint()); err != nil {
		t.Fatal(err)
	}
	for name, st := range ending {
		var err error
		for err == nil {
			err = st.RecvMsg(new(wrapperspb.StringValue))
		}
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: stream ended with %v, want PermissionDenied", name, err)
		}
	}
	for name, st := range survivors {
		if err := st.RecvMsg(new(wrapperspb.StringValue)); err != nil {
			t.Errorf("stream with %s ended: %v", name, err)
		}
	}
}

// A clock stepped forward past NotAfter (NTP on a device that booted with a
// stale clock) ends the stream without waiting out the original timer.
func TestExpiryWatchFollowsClockSteps(t *testing.T) {
	var step atomic.Int64
	now := func() time.Time { return time.Now().Add(time.Duration(step.Load())) }
	ended := make(chan error, 1)
	go func() { ended <- expiryWatch(time.Now().Add(time.Hour), now, 10*time.Millisecond)(make(chan struct{})) }()
	step.Store(int64(2 * time.Hour))
	select {
	case err := <-ended:
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("ended with %v, want PermissionDenied", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream outlived its certificate after the clock stepped forward")
	}
}
