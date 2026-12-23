package commands

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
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
		scope := resp.GetRecoverySecret()
		if scope == nil {
			return usageErrorf("No LTE recovery secret is available to this session")
		}
		wraps, err := cloudpb.NewArtifactRegistryServiceClient(conn).GetMyWraps(ctx, &cloudpb.GetMyWrapsRequest{
			OrganizationId: org, Scope: scope, RecipientKeyId: req.GetRecipientKeyId(), LteRecoveryDevice: device,
		})
		if err != nil {
			return err
		}
		password, err := s.OpenDeviceSecret(wraps, scope, device)
		if err != nil {
			return err
		}
		defer clear(password)
		_, err = cmd.OutOrStdout().Write(password)
		return err
	}
	status, err := registrycrypto.ReadLTEStatus(resp, anchors, device, org, nil)
	if err != nil {
		return err
	}
	out := json.NewEncoder(cmd.OutOrStdout())
	out.SetIndent("", "  ")
	return out.Encode(status)
}
