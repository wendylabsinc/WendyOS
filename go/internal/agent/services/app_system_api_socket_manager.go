package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"google.golang.org/grpc/peer"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/agent/localsocket"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/ltemodempb"
	systempb "github.com/wendylabsinc/wendy/go/proto/gen/systempb"
)

const (
	SystemAPICapabilityNotifications = "notifications"
	// SystemAPICapabilityLTEModem serves the device's LTE binding, passwords
	// included, to the LTE app (WDY-4690, LteModemHandoffService).
	SystemAPICapabilityLTEModem = "lte-modem"
	SystemAPISocketFilename     = "system.sock"
	appSystemAPIGroupGID        = 2000
)

// AppSystemAPISocketRootPath is disk-backed so a container's directory bind
// mount remains valid while the Agent recreates the socket after a restart.
var AppSystemAPISocketRootPath = "/var/lib/wendy/app-system"

type appSystemAPIIdentity struct {
	AppID string `json:"app_id"`
}

type appSystemAPISocket struct {
	conns  *systemAPIListener
	appID  string
	server *grpc.Server
	owners map[string]map[string]struct{}
	// streams are the live streams, each ended when the app loses its
	// capability.
	streams map[*systemAPIStream]struct{}
}

type systemAPIStream struct {
	capability string
	// owner is the service the stream was authorized as, for capabilities
	// granted per calling container (LTE); "" for those granted per app.
	owner string
	// launch is the init pid of the container the LTE stream was opened
	// from; the stream lasts only while that is the service's running task.
	launch int32
	cancel context.CancelFunc
}

// AppSystemAPISocketManager owns one private System API gRPC server per app.
// All System API capabilities for that app share this socket. owners tracks
// entitled containers so a multi-service app retains its listener until its
// final entitled service is deleted. SECURITY: the private mount is the caller
// credential; requests carry no app identity, and OCI grants GID 2000 only with
// the System API mount (covered by positive, negative, admin, and cross-app tests).
//
// The LTE capability is narrower: it belongs to one service, not to the app,
// and every LTE call is attributed to the calling container by the kernel
// (SO_PEERCRED at accept, that pid's cgroup at each call). A sibling service
// sharing the socket, or a caller that cannot be attributed, is refused.
type AppSystemAPISocketManager struct {
	ctx                context.Context
	logger             *zap.Logger
	notificationSender NotificationSender
	lte                *LTE // nil: no LTE handoff
	mu                 sync.RWMutex
	sockets            map[string]*appSystemAPISocket
	// peerCred and cgroupOfPID are the seams over SO_PEERCRED and /proc, as
	// in AppDataSocketManager.
	peerCred    func(net.Conn) (peerCredentials, error)
	cgroupOfPID func(pid int32) (string, error)
	parentOfPID func(pid int32) (int32, error)
	// launchPID is the init process of an app service's running container,
	// nil refuses every LTE caller.
	launchPID     func(appID, serviceName string) (int32, error)
	lteAssignment func(context.Context, string, string) (*cloudpbv2.DeviceAssignment, error)
}

func NewAppSystemAPISocketManager(
	ctx context.Context,
	logger *zap.Logger,
	notificationSender NotificationSender,
) *AppSystemAPISocketManager {
	manager := &AppSystemAPISocketManager{
		ctx:                ctx,
		logger:             logger,
		notificationSender: notificationSender,
		sockets:            make(map[string]*appSystemAPISocket),
		peerCred:           readPeerCredentials,
		cgroupOfPID:        readProcCgroup,
		parentOfPID:        readProcParent,
	}
	go func() {
		<-ctx.Done()
		manager.stopAll()
	}()
	return manager
}

// Ensure creates (or reuses) the app's socket and records the entitled service
// as an owner. The caller must pass only capabilities derived from the trusted
// parsed app configuration or persisted container labels.
func (m *AppSystemAPISocketManager) Ensure(appID, serviceName string, capabilities []string) (string, error) {
	if err := appconfig.ValidateAppID(appID); err != nil {
		return "", fmt.Errorf("invalid app ID: %w", err)
	}
	if serviceName != "" {
		if err := appconfig.ValidateServiceName(serviceName); err != nil {
			return "", fmt.Errorf("invalid service name: %w", err)
		}
	}
	if len(capabilities) == 0 {
		return "", fmt.Errorf("at least one System API capability is required")
	}
	for _, capability := range capabilities {
		if capability != SystemAPICapabilityNotifications && capability != SystemAPICapabilityLTEModem {
			return "", fmt.Errorf("unsupported System API capability %q", capability)
		}
	}

	key := appSystemAPIKey(appID)
	directory := filepath.Join(AppSystemAPISocketRootPath, key)
	owner := systemAPIOwner(serviceName)

	m.mu.Lock()
	defer m.mu.Unlock()
	if socket := m.sockets[key]; socket != nil {
		if socket.appID != appID {
			return "", fmt.Errorf("System API identity collision")
		}
		socket.owners[owner] = capabilitySet(capabilities)
		socket.revoke()
		return directory, nil
	}

	if err := os.MkdirAll(directory, 0o750); err != nil {
		return "", fmt.Errorf("create app System API directory: %w", err)
	}
	if err := os.Chmod(directory, 0o750); err != nil {
		return "", fmt.Errorf("set app System API directory permissions: %w", err)
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(directory, 0, appSystemAPIGroupGID); err != nil {
			return "", fmt.Errorf("set app System API directory ownership: %w", err)
		}
	}
	identity, err := json.Marshal(appSystemAPIIdentity{AppID: appID})
	if err != nil {
		return "", fmt.Errorf("encode app System API identity: %w", err)
	}
	if err := syncWriteFile(filepath.Join(directory, "identity.json"), identity, 0o600); err != nil {
		return "", fmt.Errorf("persist app System API identity: %w", err)
	}

	socketPath := filepath.Join(directory, SystemAPISocketFilename)
	listener, err := localsocket.Listen(socketPath)
	if err != nil {
		return "", fmt.Errorf("listen for app System API: %w", err)
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(socketPath, 0, appSystemAPIGroupGID); err != nil {
			_ = listener.Close()
			return "", fmt.Errorf("set app System API socket ownership: %w", err)
		}
	}

	conns := &systemAPIListener{Listener: listener, conns: map[string]*systemAPIConn{}, peerCred: m.peerCred}
	listener = conns
	socket := &appSystemAPISocket{
		conns:   conns,
		appID:   appID,
		owners:  map[string]map[string]struct{}{owner: capabilitySet(capabilities)},
		streams: map[*systemAPIStream]struct{}{},
	}
	server := grpc.NewServer(
		grpc.MaxRecvMsgSize(16*1024),
		grpc.MaxConcurrentStreams(16),
		grpc.UnaryInterceptor(m.authorize(socket)),
		grpc.StreamInterceptor(m.authorizeStream(socket)),
		grpc.KeepaliveParams(keepalive.ServerParameters{MaxConnectionIdle: 2 * time.Minute}),
	)
	socket.server = server
	systempb.RegisterNotificationServiceServer(server, NewSystemNotificationService(appID, m.notificationSender))
	if m.lte != nil {
		ltemodempb.RegisterLteModemHandoffServiceServer(server, m.lte)
	}
	m.sockets[key] = socket

	go func() {
		m.logger.Info("app System API socket listening",
			zap.String("app_id", appID),
			zap.String("path", socketPath))
		if err := server.Serve(listener); err != nil && m.ctx.Err() == nil {
			m.logger.Error("app System API socket failed", zap.String("app_id", appID), zap.Error(err))
		}
	}()
	return directory, nil
}

// Release drops one service's ownership. It removes the listener and stable
// directory only after the final entitled service has been deleted.
func (m *AppSystemAPISocketManager) Release(appID, serviceName string) {
	key := appSystemAPIKey(appID)
	owner := systemAPIOwner(serviceName)

	m.mu.Lock()
	socket := m.sockets[key]
	if socket == nil || socket.appID != appID {
		m.mu.Unlock()
		return
	}
	delete(socket.owners, owner)
	if len(socket.owners) != 0 {
		socket.revoke()
		m.mu.Unlock()
		return
	}
	delete(m.sockets, key)
	m.mu.Unlock()

	// Stop outside m.mu: an in-flight interceptor may briefly need its read lock.
	socket.server.Stop()
	m.mu.Lock()
	defer m.mu.Unlock()
	// A concurrent redeploy may already have recreated the same app entry.
	if m.sockets[key] != nil {
		return
	}
	if err := os.RemoveAll(filepath.Join(AppSystemAPISocketRootPath, key)); err != nil {
		m.logger.Warn("cannot remove unused app System API directory", zap.String("app_id", appID), zap.Error(err))
	}
}

// ReleaseApp removes all owners for an app. It is used to clean stale state
// after containerd confirms that the app has no remaining containers.
func (m *AppSystemAPISocketManager) ReleaseApp(appID string) {
	key := appSystemAPIKey(appID)
	m.mu.Lock()
	socket := m.sockets[key]
	if socket == nil || socket.appID != appID {
		m.mu.Unlock()
		return
	}
	delete(m.sockets, key)
	m.mu.Unlock()

	socket.server.Stop()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sockets[key] != nil {
		return
	}
	if err := os.RemoveAll(filepath.Join(AppSystemAPISocketRootPath, key)); err != nil {
		m.logger.Warn("cannot remove app System API directory", zap.String("app_id", appID), zap.Error(err))
	}
}

// SweepOrphanedRoots removes System API socket directories that belong to none
// of the given app identities. See AppDataSocketManager.SweepOrphanedRoots for
// why a directory can outlive every owner able to release it, and why restore
// is the one place the live set is known exactly.
func (m *AppSystemAPISocketManager) SweepOrphanedRoots(activeAppIDs []string) {
	live := make(map[string]struct{}, len(activeAppIDs))
	for _, appID := range activeAppIDs {
		live[appSystemAPIKey(appID)] = struct{}{}
	}
	entries, err := os.ReadDir(AppSystemAPISocketRootPath)
	if err != nil {
		if !os.IsNotExist(err) {
			m.logger.Warn("cannot sweep app System API directories", zap.Error(err))
		}
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		key := entry.Name()
		if _, ok := live[key]; ok {
			continue
		}
		if m.sockets[key] != nil {
			continue
		}
		if err := os.RemoveAll(filepath.Join(AppSystemAPISocketRootPath, key)); err != nil {
			m.logger.Warn("cannot remove orphaned app System API directory", zap.String("directory", key), zap.Error(err))
			continue
		}
		m.logger.Info("removed orphaned app System API directory", zap.String("directory", key))
	}
}

func (m *AppSystemAPISocketManager) authorize(socket *appSystemAPISocket) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		capability := systemAPICapabilityForMethod(info.FullMethod)
		if capability == "" {
			return nil, status.Error(codes.PermissionDenied, "System API method is not authorized")
		}
		owner, launch, err := m.callerOwner(ctx, socket, capability)
		if err != nil {
			return nil, err
		}
		m.mu.RLock()
		allowed := ownerHasCapability(socket, owner, capability)
		m.mu.RUnlock()
		if !allowed {
			return nil, status.Error(codes.PermissionDenied, "System API capability is not authorized for this app")
		}
		ctx, err = m.withLTEAssignment(ctx, socket.appID, owner, launch)
		if err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// authorizeStream checks a stream like a unary call when it opens, then
// keeps it only while the app holds the capability (see revoke).
func (m *AppSystemAPISocketManager) authorizeStream(socket *appSystemAPISocket) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		capability := systemAPICapabilityForMethod(info.FullMethod)
		if capability == "" {
			return status.Error(codes.PermissionDenied, "System API method is not authorized")
		}
		owner, launch, err := m.callerOwner(ss.Context(), socket, capability)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithCancel(ss.Context())
		defer cancel()
		live := &systemAPIStream{capability: capability, owner: owner, launch: launch, cancel: cancel}
		m.mu.Lock()
		allowed := ownerHasCapability(socket, owner, capability)
		if allowed {
			socket.streams[live] = struct{}{}
		}
		m.mu.Unlock()
		if !allowed {
			return status.Error(codes.PermissionDenied, "System API capability is not authorized for this app")
		}
		defer func() {
			m.mu.Lock()
			delete(socket.streams, live)
			m.mu.Unlock()
		}()
		if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
			ctx = context.WithValue(ctx, systemAPIConnKey{}, socket.conns.closer(p.Addr.String()))
		}
		if owner != "" {
			ctx = context.WithValue(ctx, systemAPILaunchKey{}, func() bool {
				if m.stillLaunched(socket.appID, owner, launch) {
					return true
				}
				cancel()
				return false
			})
		}
		ctx, err = m.withLTEAssignment(ctx, socket.appID, owner, launch)
		if err != nil {
			return err
		}
		err = handler(srv, &systemAPIServerStream{ServerStream: ss, ctx: ctx})
		if ctx.Err() != nil && ss.Context().Err() == nil {
			return status.Error(codes.PermissionDenied, "System API capability was revoked for this app")
		}
		return err
	}
}

// systemAPIListener names each connection uniquely, so a stream's handler
// can close its own connection: the only way to end a Send blocked on a
// client that stopped reading.
type systemAPIListener struct {
	net.Listener
	mu       sync.Mutex
	next     uint64
	conns    map[string]*systemAPIConn
	peerCred func(net.Conn) (peerCredentials, error)
}

type systemAPIConn struct {
	net.Conn
	addr *net.UnixAddr
	l    *systemAPIListener
	// cred is the peer the kernel reported at connect, credErr why there is
	// none.
	cred    peerCredentials
	credErr error
}

func (c *systemAPIConn) RemoteAddr() net.Addr { return c.addr }

func (c *systemAPIConn) Close() error {
	c.l.mu.Lock()
	delete(c.l.conns, c.addr.Name)
	c.l.mu.Unlock()
	return c.Conn.Close()
}

func (l *systemAPIListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	c := &systemAPIConn{Conn: conn, l: l, credErr: errPeerCredUnavailable}
	if l.peerCred != nil {
		c.cred, c.credErr = l.peerCred(conn)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.next++
	c.addr = &net.UnixAddr{Name: fmt.Sprintf("system-api-conn-%d", l.next), Net: "unix"}
	l.conns[c.addr.Name] = c
	return c, nil
}

// credential is the kernel-reported peer of a live connection.
func (l *systemAPIListener) credential(addr string) (peerCredentials, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.conns[addr]
	if c == nil {
		return peerCredentials{}, errors.New("connection is gone")
	}
	return c.cred, c.credErr
}

func (l *systemAPIListener) closer(addr string) func() {
	return func() {
		l.mu.Lock()
		c := l.conns[addr]
		l.mu.Unlock()
		if c != nil {
			_ = c.Close()
		}
	}
}

type systemAPIConnKey struct{}

type systemAPILaunchKey struct{}

// systemAPIStillLaunched reports, before each send of a per-launch stream
// (LTE), whether the container it was opened from is still the service's
// running task, ending the stream if not; nil outside such a stream.
func systemAPIStillLaunched(ctx context.Context) func() bool {
	f, _ := ctx.Value(systemAPILaunchKey{}).(func() bool)
	return f
}

// stillLaunched: launch is still the running task of owner's service.
func (m *AppSystemAPISocketManager) stillLaunched(appID, owner string, launch int32) bool {
	if m.launchPID == nil {
		return false
	}
	serviceName := owner
	if owner == systemAPIOwner("") {
		serviceName = ""
	}
	pid, err := m.launchPID(appID, serviceName)
	return err == nil && pid == launch
}

// systemAPIConnCloser closes the connection of a System API stream, nil
// outside one.
func systemAPIConnCloser(ctx context.Context) func() {
	f, _ := ctx.Value(systemAPIConnKey{}).(func())
	return f
}

type systemAPIServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *systemAPIServerStream) Context() context.Context { return s.ctx }

// revoke ends the live streams whose capability the app, or for LTE the
// service the stream was opened as, no longer holds. The caller holds m.mu.
func (socket *appSystemAPISocket) revoke() {
	for live := range socket.streams {
		if !ownerHasCapability(socket, live.owner, live.capability) {
			live.cancel()
		}
	}
}

// callerOwner is the owner a call is authorized as: "" (the whole app) for
// notifications, the calling container's service for LTE. For LTE it fails
// closed: no kernel credential, an unreadable cgroup, or a container of
// another app is a refusal.
func (m *AppSystemAPISocketManager) callerOwner(ctx context.Context, socket *appSystemAPISocket, capability string) (string, int32, error) {
	if capability != SystemAPICapabilityLTEModem {
		return "", 0, nil
	}
	owner, launch, err := m.peerOwner(ctx, socket)
	if err != nil {
		m.logger.Warn("app System API refused an LTE caller it cannot attribute", zap.String("app_id", socket.appID), zap.Error(err))
		return "", 0, status.Error(codes.PermissionDenied, "System API capability is not authorized for this caller")
	}
	return owner, launch, nil
}

// peerOwner reads the service of the container on the far end of the call.
// The pid is the one the kernel captured at connect; its cgroup is read now,
// so a caller that has since exited no longer resolves. The caller must also
// descend from the container's init process: a process exec'd into the
// container afterwards is in its cgroup but not of its launch.
func (m *AppSystemAPISocketManager) peerOwner(ctx context.Context, socket *appSystemAPISocket) (string, int32, error) {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return "", 0, errors.New("no peer address")
	}
	cred, err := socket.conns.credential(p.Addr.String())
	if err != nil {
		return "", 0, fmt.Errorf("peer credentials: %w", err)
	}
	if m.cgroupOfPID == nil {
		return "", 0, errors.New("no cgroup reader")
	}
	cgroup, err := m.cgroupOfPID(cred.PID)
	if err != nil || cgroup == "" {
		return "", 0, fmt.Errorf("peer pid %d cgroup is unreadable", cred.PID)
	}
	appID, serviceName, ok := appServiceFromCgroup(cgroup)
	if !ok || appID != socket.appID {
		return "", 0, fmt.Errorf("peer pid %d is not a container of this app", cred.PID)
	}
	if m.launchPID == nil || m.parentOfPID == nil {
		return "", 0, errors.New("container launches cannot be checked")
	}
	launch, err := m.launchPID(appID, serviceName)
	if err != nil {
		return "", 0, fmt.Errorf("container launch: %w", err)
	}
	for pid := cred.PID; pid != launch; {
		if pid <= 1 {
			return "", 0, fmt.Errorf("peer pid %d is not of the container's launch", cred.PID)
		}
		if pid, err = m.parentOfPID(pid); err != nil {
			return "", 0, fmt.Errorf("peer pid %d ancestry: %w", cred.PID, err)
		}
	}
	return systemAPIOwner(serviceName), launch, nil
}

// RecheckLaunches ends the app's live LTE streams whose container is no longer
// the service's running task: call it once a container stops. The owners
// stay, so notifications and a restart are unaffected; a restarted
// container's processes are checked afresh when they call.
func (m *AppSystemAPISocketManager) RecheckLaunches(appID string) {
	m.mu.RLock()
	socket := m.sockets[appSystemAPIKey(appID)]
	var live []*systemAPIStream
	if socket != nil && socket.appID == appID {
		for stream := range socket.streams {
			if stream.owner != "" {
				live = append(live, stream)
			}
		}
	}
	m.mu.RUnlock()
	// Outside m.mu: launchPID asks containerd.
	for _, stream := range live {
		if !m.stillLaunched(appID, stream.owner, stream.launch) {
			stream.cancel()
		}
	}
}

// SetLaunchPID gives the init process of an app service's running container.
func (m *AppSystemAPISocketManager) SetLaunchPID(f func(appID, serviceName string) (int32, error)) {
	m.launchPID = f
}

type lteAssignmentKey struct{}

func (m *AppSystemAPISocketManager) SetLTEAssignment(f func(context.Context, string, string) (*cloudpbv2.DeviceAssignment, error)) {
	m.lteAssignment = f
}

func (m *AppSystemAPISocketManager) withLTEAssignment(ctx context.Context, appID, owner string, launch int32) (context.Context, error) {
	if owner == "" {
		return ctx, nil
	}
	if m.lteAssignment == nil {
		return nil, status.Error(codes.PermissionDenied, "LTE caller's secret assignment is unavailable")
	}
	service := owner
	if owner == systemAPIOwner("") {
		service = ""
	}
	a, err := m.lteAssignment(ctx, appID, service)
	if err != nil || !m.stillLaunched(appID, owner, launch) {
		return nil, status.Error(codes.PermissionDenied, "LTE caller's secret assignment is unavailable")
	}
	return context.WithValue(ctx, lteAssignmentKey{}, a), nil
}

func systemAPICapabilityForMethod(method string) string {
	switch method {
	case systempb.NotificationService_Send_FullMethodName:
		return SystemAPICapabilityNotifications
	case ltemodempb.LteModemHandoffService_WatchBinding_FullMethodName,
		ltemodempb.LteModemHandoffService_BeginRotation_FullMethodName,
		ltemodempb.LteModemHandoffService_FinishRotation_FullMethodName,
		ltemodempb.LteModemHandoffService_LearnModem_FullMethodName,
		ltemodempb.LteModemHandoffService_ReportState_FullMethodName:
		return SystemAPICapabilityLTEModem
	}
	return ""
}

// SetLTE serves the LTE handoff on sockets created from now on. Call it
// before any socket is ensured.
func (m *AppSystemAPISocketManager) SetLTE(l *LTE) { m.lte = l }

// ownerHasCapability: owner "" asks whether any owner of the app holds it.
func ownerHasCapability(socket *appSystemAPISocket, owner, capability string) bool {
	for name, capabilities := range socket.owners {
		if owner != "" && name != owner {
			continue
		}
		if _, ok := capabilities[capability]; ok {
			return true
		}
	}
	return false
}

func capabilitySet(capabilities []string) map[string]struct{} {
	result := make(map[string]struct{}, len(capabilities))
	for _, capability := range capabilities {
		result[capability] = struct{}{}
	}
	return result
}

func systemAPIOwner(serviceName string) string {
	if serviceName == "" {
		return "<app>"
	}
	return serviceName
}

func appSystemAPIKey(appID string) string {
	identityDigest := sha256.Sum256([]byte(appID))
	return hex.EncodeToString(identityDigest[:16])
}

func (m *AppSystemAPISocketManager) stopAll() {
	m.mu.Lock()
	sockets := make([]*appSystemAPISocket, 0, len(m.sockets))
	for key, socket := range m.sockets {
		sockets = append(sockets, socket)
		delete(m.sockets, key)
	}
	m.mu.Unlock()
	for _, socket := range sockets {
		socket.server.Stop()
	}
}
