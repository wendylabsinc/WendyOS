package services

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/acmeenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollmentproxy"
	"golang.org/x/crypto/acme"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// offlineUSBPeer accepts only a direct link-local TCP connection to the USB
// gadget. The caller supplies a port only, so it cannot redirect the agent to
// a different proxy address.
func offlineUSBPeer(ctx context.Context) (local, remote *net.TCPAddr, err error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, nil, status.Error(codes.PermissionDenied, "offline enrollment requires a direct USB connection")
	}
	local, _ = p.LocalAddr.(*net.TCPAddr)
	remote, _ = p.Addr.(*net.TCPAddr)
	if local == nil || remote == nil || !local.IP.IsLinkLocalUnicast() || !remote.IP.IsLinkLocalUnicast() {
		return nil, nil, status.Error(codes.PermissionDenied, "offline enrollment requires a link-local USB connection")
	}
	iface, err := net.InterfaceByName("usb0")
	if err != nil {
		return nil, nil, status.Error(codes.PermissionDenied, "offline enrollment requires the device's USB Ethernet interface")
	}
	matches := func(zone string) bool {
		return zone == "" || zone == iface.Name || zone == strconv.Itoa(iface.Index)
	}
	if !matches(local.Zone) || !matches(remote.Zone) {
		return nil, nil, status.Error(codes.PermissionDenied, "offline enrollment must arrive over USB Ethernet")
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil, nil, status.Error(codes.Unavailable, "could not inspect the device's USB Ethernet interface")
	}
	for _, addr := range addrs {
		if ip, ok := addr.(*net.IPNet); ok && ip.IP.Equal(local.IP) {
			return local, remote, nil
		}
	}
	return nil, nil, status.Error(codes.PermissionDenied, "offline enrollment must arrive over USB Ethernet")
}

func offlineEnrollmentClient(ctx context.Context, md metadata.MD) (*http.Client, error) {
	versions := md.Get(enrollmentproxy.VersionHeader)
	ports := md.Get(enrollmentproxy.PortHeader)
	if len(versions) != 1 || versions[0] != enrollmentproxy.Version || len(ports) != 1 {
		return nil, status.Error(codes.InvalidArgument, "invalid offline enrollment transport")
	}
	port, err := strconv.ParseUint(ports[0], 10, 16)
	if err != nil || port == 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid offline enrollment proxy port")
	}
	local, remote, err := offlineUSBPeer(ctx)
	if err != nil {
		return nil, err
	}
	// USB gadget Ethernet is usb0 on the agent. IPv6 link-local socket
	// addresses need the local interface's scope for a new outgoing connection.
	source := net.TCPAddr{IP: local.IP}
	target := net.TCPAddr{IP: remote.IP, Port: int(port)}
	if remote.IP.To4() == nil {
		source.Zone = "usb0"
		target.Zone = "usb0"
	}
	dialer := &net.Dialer{LocalAddr: &source, Timeout: 10 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: target.String()})
	transport.DialContext = dialer.DialContext
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func (s *ProvisioningServiceV2) offlineEnrollmentPreflight(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)
	versions := md.Get(enrollmentproxy.VersionHeader)
	if len(versions) == 0 {
		return nil
	}
	if len(versions) != 1 || versions[0] != enrollmentproxy.Version {
		return status.Error(codes.InvalidArgument, "unsupported offline enrollment transport")
	}
	if _, _, err := offlineUSBPeer(ctx); err != nil {
		return err
	}
	headers := metadata.Pairs(enrollmentproxy.VersionHeader, enrollmentproxy.Version)
	bake, err := s.readStagedACME(StagedACMEEnrollmentPath)
	if err == nil {
		headers.Set(enrollmentproxy.StagedDeviceHeader, bake.DeviceID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(md.Get(enrollmentproxy.PortHeader)) != 0 {
		dirs := md.Get(enrollmentproxy.DirectoryHeader)
		if len(dirs) != 1 {
			return status.Error(codes.InvalidArgument, "offline enrollment requires one ACME directory")
		}
		if bake != nil && dirs[0] != bake.DirectoryURL {
			return status.Error(codes.FailedPrecondition, "staged enrollment belongs to a different ACME directory")
		}
		client, err := offlineEnrollmentClient(ctx, md)
		if err != nil {
			return err
		}
		defer client.CloseIdleConnections()
		if err := probeOfflineACME(ctx, client, dirs[0]); err != nil {
			return err
		}
	}
	return grpc.SetHeader(ctx, headers)
}

func probeOfflineACME(ctx context.Context, client *http.Client, directory string) error {
	cfg := acmeenroll.Config{DirectoryURL: directory, DeviceID: "connectivity-check"}
	if _, err := cfg.PrincipalURI(); err != nil {
		return status.Error(codes.InvalidArgument, "invalid offline enrollment ACME directory")
	}
	u, _ := url.Parse(directory)
	if u.Scheme != "https" {
		return status.Error(codes.InvalidArgument, "offline enrollment requires an HTTPS ACME directory")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ac := &acme.Client{DirectoryURL: directory, HTTPClient: client}
	if _, err := ac.Discover(ctx); err != nil {
		return status.Errorf(codes.Unavailable, "cannot reach the ACME directory through the USB proxy: %v", err)
	}
	return nil
}
