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
	"github.com/wendylabsinc/wendy/go/internal/agent/usbgadget"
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
func offlineUSBPeer(ctx context.Context) (*net.Dialer, *net.TCPAddr, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, nil, status.Error(codes.PermissionDenied, "offline enrollment requires a direct USB connection")
	}
	remote, ok := p.Addr.(*net.TCPAddr)
	if !ok {
		return nil, nil, status.Error(codes.PermissionDenied, "offline enrollment requires a USB Ethernet peer")
	}
	dialer, err := usbgadget.EnrollmentDialer(p.LocalAddr, remote)
	if err != nil {
		return nil, nil, status.Error(codes.PermissionDenied, err.Error())
	}
	return dialer, remote, nil
}

func offlineEnrollmentClient(dialer *net.Dialer, remote *net.TCPAddr, md metadata.MD) (*http.Client, error) {
	versions := md.Get(enrollmentproxy.VersionHeader)
	ports := md.Get(enrollmentproxy.PortHeader)
	if len(versions) != 1 || versions[0] != enrollmentproxy.Version || len(ports) != 1 {
		return nil, status.Error(codes.InvalidArgument, "invalid offline enrollment transport")
	}
	port, err := strconv.ParseUint(ports[0], 10, 16)
	if err != nil || port == 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid offline enrollment proxy port")
	}
	target := net.TCPAddr{IP: remote.IP, Port: int(port), Zone: dialer.LocalAddr.(*net.TCPAddr).Zone}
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
	// Without the version header in the reply, a client that offered a
	// different version sees USB enrollment as unsupported and can fall back.
	if len(versions) != 1 || versions[0] != enrollmentproxy.Version {
		return nil
	}
	dialer, remote, err := offlineUSBPeer(ctx)
	if err != nil {
		return err
	}
	headers := metadata.Pairs(enrollmentproxy.VersionHeader, enrollmentproxy.Version)
	bake, err := s.readStagedACME(s.stagedACMEPath)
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
		client, err := offlineEnrollmentClient(dialer, remote, md)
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
	endpoints, err := ac.Discover(ctx)
	if err != nil {
		return status.Errorf(codes.Unavailable, "cannot reach the ACME directory through the USB proxy: %v", err)
	}
	if err := enrollmentproxy.CheckDirectory(directory, endpoints); err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return nil
}
