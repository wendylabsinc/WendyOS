package commands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshstatus"
	"github.com/wendylabsinc/wendy/go/internal/shared/nearby"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

// selectedMeshCertificate is deliberately non-interactive and never enrolls or
// signs in. Only the selected organization's existing operator session can join.
func selectedMeshCertificate(cfg *config.Config, endpoint string) (config.CertificateInfo, bool) {
	return meshstatus.SelectedCertificate(cfg, endpoint)
}

func meshFingerprint(c config.CertificateInfo) string {
	sum := sha256.Sum256([]byte(c.PrincipalURI + "\x00" + c.PemCertificate + "\x00" + c.PemCertificateChain))
	return hex.EncodeToString(sum[:])
}
func meshDirectory(c config.CertificateInfo) (string, error) {
	base, err := config.ConfigDir()
	if err != nil {
		return "", err
	}
	principal := sha256.Sum256([]byte(c.PrincipalURI))
	return filepath.Join(base, "mesh", hex.EncodeToString(principal[:12])), nil
}

func prepareMeshCertificate(ctx context.Context, endpoint string) (config.CertificateInfo, bool, error) {
	return nearby.PrepareMeshCertificate(ctx, endpoint, prepareDefaultCloudCertificate)
}

// Go builds replace the executable atomically. Retire the old worker so an
// already-open discovery view reconnects to the locally rebuilt CLI.
func meshWorkerBinaryCurrent(path string, initial os.FileInfo) bool {
	current, err := os.Stat(path)
	return err == nil && os.SameFile(initial, current) && initial.Size() == current.Size() && initial.ModTime().Equal(current.ModTime())
}

func connectMeshSelector(ctx context.Context, selector string) (*SelectedDevice, error) {
	if _, matched, err := sessionbroker.ParseMeshSelector(selector); matched && strings.HasPrefix(selector, "mesh://") {
		if err != nil {
			return nil, err
		}
		picked, _, err := connectNamedDeviceSelector(ctx, selector, true)
		return picked, err
	}
	name := strings.TrimPrefix(selector, "mesh:")
	picked, matched, err := connectMeshName(ctx, name, true)
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, fmt.Errorf("mesh device %q is not reachable", name)
	}
	return picked, nil
}

func connectDiscoveredMeshName(ctx context.Context, name string) (*SelectedDevice, bool, error) {
	return connectMeshName(ctx, name, true)
}

var desktopMeshLocalCandidates = meshconnect.CachedLocalCandidates

func meshConnector() meshconnect.Connector {
	return meshconnect.Connector{Describe: describeOperatorMeshTarget, Connect: connectOperatorMeshSelector,
		Candidates: desktopMeshLocalCandidates, Local: desktopLocalDial}
}
