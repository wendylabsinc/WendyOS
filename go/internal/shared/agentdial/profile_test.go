package agentdial

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

func TestProfileReadFailureBlocksFirstContact(t *testing.T) {
	locked := errors.New("profile locked")
	d := New()
	d.LoadPinConfig = func() (*config.Config, error) { return &config.Config{}, locked }
	d.StoredCertificates = func() ([]config.CertificateInfo, error) {
		t.Fatal("read credentials after pin read failed")
		return nil, nil
	}
	d.DialLocal = func(context.Context, Target, []string) (*grpcclient.AgentConnection, LocalDialResult, error) {
		t.Fatal("dialed local operator after pin read failed")
		return nil, LocalDialResult{}, nil
	}
	d.ConnectPlaintext = func(context.Context, string) (*grpcclient.AgentConnection, error) {
		t.Fatal("dialed plaintext after pin read failed")
		return nil, nil
	}
	target := d.NewTargetCandidates("board", []string{"192.0.2.1:50051", "192.0.2.2:50051"})
	if !errors.Is(target.Err(), locked) {
		t.Fatalf("target error = %v", target.Err())
	}
	for _, certs := range [][]config.CertificateInfo{nil, {{OrganizationID: 3}}} {
		conn, _, err := d.WithCerts(t.Context(), target, certs)
		if !errors.Is(err, locked) || conn != nil {
			t.Fatalf("WithCerts() returned connection %v, error %v", conn, err)
		}
	}
	conn, _, err := d.Dial(t.Context(), target)
	if !errors.Is(err, locked) || conn != nil {
		t.Fatalf("Dial() returned connection %v, error %v", conn, err)
	}
}

func TestDialStopsWhenCredentialsBecomeUnavailable(t *testing.T) {
	locked := errors.New("profile locked")
	d := New()
	d.LoadPinConfig = func() (*config.Config, error) { return &config.Config{}, nil }
	d.StoredCertificates = func() ([]config.CertificateInfo, error) { return nil, locked }
	d.DialLocal = func(context.Context, Target, []string) (*grpcclient.AgentConnection, LocalDialResult, error) {
		t.Fatal("dialed local operator after credential read failed")
		return nil, LocalDialResult{}, nil
	}
	target := d.NewTarget("board", "192.0.2.1:50051")
	conn, _, err := d.Dial(t.Context(), target)
	if !errors.Is(err, locked) || conn != nil {
		t.Fatalf("Dial() returned connection %v, error %v", conn, err)
	}
}
