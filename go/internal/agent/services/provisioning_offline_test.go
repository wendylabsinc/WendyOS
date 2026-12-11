package services

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/acmeenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollmentproxy"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func TestOfflineEnrollmentRejectsNonLinkLocalProxyPeer(t *testing.T) {
	svc := NewProvisioningServiceV2(NewProvisioningService(zap.NewNop(), t.TempDir()))
	ctx := peer.NewContext(t.Context(), &peer.Peer{
		Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.1")}, LocalAddr: &net.TCPAddr{IP: net.ParseIP("192.0.2.2")},
	})
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(
		enrollmentproxy.VersionHeader, enrollmentproxy.Version, enrollmentproxy.PortHeader, "8443",
	))
	if _, err := svc.StartACMEProvisioning(ctx, acmeProvisionRequest()); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-link-local proxy peer error = %v", err)
	}
}

// A client offering another proxy version gets the ordinary status, without
// the version header, so it can fall back instead of failing.
func TestOfflineEnrollmentPreflightIgnoresUnknownProxyVersion(t *testing.T) {
	svc := NewProvisioningServiceV2(NewProvisioningService(zap.NewNop(), t.TempDir()))
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(enrollmentproxy.VersionHeader, "2"))
	resp, err := svc.IsProvisioned(ctx, nil)
	if err != nil || resp.GetNotProvisioned() == nil {
		t.Fatalf("IsProvisioned with proxy version 2 = %v, %v", resp, err)
	}
}

func TestManualStagedEnrollmentReleasesFirstBootWait(t *testing.T) {
	path := bakedACMEFixture(t)
	waiting := make(chan struct{})
	waitForFirstBootACME = func(ctx context.Context, _ string, _ *zap.Logger) error {
		close(waiting)
		<-ctx.Done()
		return ctx.Err()
	}
	svc := NewProvisioningServiceV2(NewProvisioningService(zap.NewNop(), t.TempDir()))
	stubACMEEnroll(t, func(_ context.Context, cfg acmeenroll.Config, _ string, _ []byte) (string, string, error) {
		if cfg.DeviceID != acmeProvisionRequest().DeviceId || cfg.EABKeyID != acmeProvisionRequest().EabKeyId {
			t.Fatal("manual completion changed the staged device identity")
		}
		return "leaf", "chain", nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.ApplyACMEEnrollmentFile(ctx, path)
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("first-boot enrollment did not start waiting")
	}
	bake, err := svc.readStagedACME(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.applyStagedACME(ctx, path, bake); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("first-boot enrollment kept checking for a direct route")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged credential was not consumed: %v", err)
	}
	if _, err := svc.applyStagedACME(ctx, path, bake); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("credential could be used twice: %v", err)
	}
}
