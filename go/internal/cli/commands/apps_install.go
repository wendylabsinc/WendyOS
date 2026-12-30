package commands

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/wendylabsinc/wendy/go/internal/shared/appstore"
)

// defaultAppStoreAPIBase is the Wendy Cloud API that resolves AppStore app ids
// to OCI image references. This is the deployed wendy-cloud-services Cloud Run
// service (the same host as defaultCloudGRPC in auth.go); cloud.wendy.dev is the
// web dashboard, not the API. The api.wendy.dev domain mapping will alias this
// service once its DNS is live. Override with --api or the WENDY_APPSTORE_API
// env var.
const defaultAppStoreAPIBase = "https://wendy-cloud-services-114319063177.us-central1.run.app"

// resolveAppStoreAPIBase picks the AppStore API base, preferring the flag, then
// the WENDY_APPSTORE_API env var, then the built-in default. The returned value
// has no trailing slash.
func resolveAppStoreAPIBase(flagVal string) string {
	base := flagVal
	if base == "" {
		base = os.Getenv("WENDY_APPSTORE_API")
	}
	if base == "" {
		base = defaultAppStoreAPIBase
	}
	return strings.TrimRight(base, "/")
}

func newAppsInstallCmd() *cobra.Command {
	var apiBase string
	var noStart bool

	cmd := &cobra.Command{
		Use:   "install <app-id>",
		Short: "Install an app from the Wendy AppStore",
		Long: "Resolves an AppStore app id to a container image (Docker Hub or the Wendy " +
			"registry) and deploys it to the target device. See https://appstore.wendy.dev.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			appID := args[0]

			base := resolveAppStoreAPIBase(apiBase)
			res, err := appstore.Resolve(ctx, base, appID)
			if err != nil {
				return err
			}
			cliLogln("Resolved %s to %s", appID, res.Reference)

			target, err := resolveTarget(ctx)
			if err != nil {
				return err
			}
			defer target.Close()

			if target.Agent == nil {
				return fmt.Errorf("selected device does not support installing apps")
			}

			if err := appstore.Install(ctx, target.Agent.ContainerService, appID, res, appstore.InstallOptions{
				NoStart: noStart,
				Create:  createContainerWithProgress,
			}); err != nil {
				return err
			}
			if noStart {
				cliSuccess("Installed %s (not started).", appID)
				return nil
			}
			cliSuccess("Installed and started %s.", appID)
			return nil
		},
	}

	cmd.Flags().StringVar(&apiBase, "api", "", "Wendy AppStore API base URL (default: $WENDY_APPSTORE_API or "+defaultAppStoreAPIBase+")")
	cmd.Flags().BoolVar(&noStart, "no-start", false, "Create the app container but do not start it")
	return cmd
}
