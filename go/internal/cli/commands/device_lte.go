package commands

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

func newCloudDeviceLTECmd() *cobra.Command {
	lte := &cobra.Command{Use: "lte", Short: "Inspect the device's LTE modem"}
	run := func(recover bool) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			id, err := uuid.Parse(args[0])
			if err != nil {
				return usageErrorf("Specify the cloud device's UUID")
			}
			auth, err := pickAuthEntry(resolveCloudGRPCFlag(cmd, ""))
			if err != nil {
				return err
			}
			if len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() == "" {
				return usageErrorf("Sign in with an operator certificate using wendy auth login")
			}
			return withCloud(cmd.Context(), auth, func(ctx context.Context, conn grpc.ClientConnInterface) error {
				return showLTE(ctx, conn, cmd, auth, id.String(), recover)
			})
		}
	}
	lte.AddCommand(
		&cobra.Command{Use: "status <device-uuid>", Short: "Show LTE setup status and modem inventory", Args: cobra.ExactArgs(1), RunE: run(false)},
		&cobra.Command{Use: "recover <device-uuid>", Short: "Read the last saved LTE modem password with your approved session", Args: cobra.ExactArgs(1), RunE: run(true)},
	)
	return lte
}

func showLTE(ctx context.Context, conn grpc.ClientConnInterface, cmd *cobra.Command, auth *config.AuthConfig, deviceID string, recover bool) error {
	cert := auth.Certificates[0]
	org := cert.TenantUUID()
	device := certs.DeviceSPIFFEURI(org, deviceID)
	anchors, err := registrycrypto.SessionCAs(cert.PemCertificateChain)
	if err != nil {
		return err
	}
	s := registrycrypto.SecretSession{OrganizationID: org, Principal: cert.PrincipalURI, Audience: registrycrypto.BrokerAudience, Anchors: anchors}
	req := &cloudpb.GetLteModemRequest{OrganizationId: org, Device: device}
	if recover {
		stored, err := auth.RegistryKey()
		if err != nil {
			return err
		}
		if stored == "" {
			return usageErrorf("Recovery requires an approved registry session on this computer")
		}
		s.Key, err = sessionRegistryKey(auth)
		if err != nil {
			return err
		}
		req.RecipientKeyId = registrycrypto.KeyID(s.Key.PublicKey().Bytes())
	}
	resp, err := cloudpb.NewLteModemServiceClient(conn).GetLteModem(ctx, req)
	if err != nil {
		return err
	}
	if recover {
		lookup, err := s.LTERecoveryLookup(resp, device)
		if err != nil {
			return err
		}
		wraps, err := cloudpb.NewArtifactRegistryServiceClient(conn).GetMyWraps(ctx, lookup)
		if err != nil {
			return err
		}
		var recovered *registrycrypto.LTERecovery
		if err := withLTEKept(auth, cert.PrincipalURI, device, func(kept map[string]registrycrypto.LTEKept) error {
			recovered, err = s.RecoverLTE(resp, wraps, device, kept)
			return err
		}); err != nil {
			if recovered != nil {
				clear(recovered.Password)
			}
			return err
		}
		defer clear(recovered.Password)
		_, err = cmd.OutOrStdout().Write(recovered.Password)
		return err
	}
	var status *registrycrypto.LTEStatus
	if err := withLTEKept(auth, cert.PrincipalURI, device, func(kept map[string]registrycrypto.LTEKept) error {
		status, err = registrycrypto.ReadLTEStatus(resp, anchors, device, org, kept)
		return err
	}); err != nil {
		return err
	}
	out := json.NewEncoder(cmd.OutOrStdout())
	out.SetIndent("", "  ")
	return out.Encode(status)
}

// withLTEKept serializes concurrent CLI reads so an older response cannot
// replace a newer verified sequence. Only public report identifiers are stored.
func withLTEKept(auth *config.AuthConfig, principal, device string, read func(map[string]registrycrypto.LTEKept) error) error {
	dir, err := config.ConfigDir()
	if err != nil {
		return err
	}
	account := fmt.Sprintf("%q%q%q%q", auth.CloudGRPC, auth.OAuthIssuer, principal, device)
	path := filepath.Join(dir, fmt.Sprintf("lte-report-%x.json", sha256.Sum256([]byte(account))))
	release, err := flock.Acquire(path+".lock", 10*time.Second)
	if err != nil {
		return err
	}
	defer release()
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	kept := map[string]registrycrypto.LTEKept{}
	if err == nil {
		if err := json.Unmarshal(raw, &kept); err != nil || kept == nil {
			return errors.New("saved LTE report state is invalid")
		}
	}
	if err := read(kept); err != nil {
		return err
	}
	if len(kept) == 0 {
		return nil
	}
	next, err := json.Marshal(kept)
	if err != nil || bytes.Equal(next, raw) {
		return err
	}
	return atomicfile.WritePreservingOwner(path, next, 0o600)
}
