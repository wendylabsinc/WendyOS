package commands

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"

	"github.com/wendylabsinc/wendy/go/appregistry"
)

// Deleting an app (spec 4.4, the canvas "Delete app", DeleteAppRequest):
// every device the app was sent gets one signed statement, a removal by
// default or a detach the operator chose; a device the operator cannot reach
// can only be detached. The delete is resumable: running it again sends what
// is still uncovered.

func newAppDeleteCmd() *cobra.Command {
	var detach []string
	var yes bool
	var cloudGRPC string
	cmd := &cobra.Command{
		Use:   "delete <app>",
		Short: "Delete an app, its releases and its deployments, and remove it from every device",
		Long: "Removes the app from every device that runs it and deletes all its releases. A device\n" +
			"can be detached instead: the app keeps running there as a direct run. A device you\n" +
			"can't reach can only be detached. Run it again to finish an interrupted delete.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			auth, err := pickAuthEntry(cloudGRPC)
			if err != nil {
				return err
			}
			return withCloud(cmd.Context(), auth, func(ctx context.Context, conn grpc.ClientConnInterface) error {
				op, err := newRegistryOp(ctx, conn, auth)
				if err != nil {
					return err
				}
				return runAppDelete(ctx, op, args[0], detach, yes, cmd.OutOrStdout(), isInteractiveTerminal())
			})
		},
	}
	cmd.Flags().StringArrayVar(&detach, "detach", nil, "Detach this device instead of removing the app from it: name or id (repeatable)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Delete without asking for confirmation")
	cmd.Flags().StringVar(&cloudGRPC, "cloud-grpc", "", "Cloud gRPC endpoint of the session to use")
	return cmd
}

func runAppDelete(ctx context.Context, op *registryOp, appID string, detachFlags []string, yes bool, out io.Writer, interactive bool) error {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	plan, err := appRegistryClient(op.conn, op.auth, op.org).PrepareDelete(ctx, appID)
	if err != nil {
		return err
	}
	rows := plan.Targets()
	detach, err := plan.DetachIDs(detachFlags)
	if err != nil {
		var unknown *appregistry.UnknownDevice
		if errors.As(err, &unknown) {
			return usageErrorf("%s does not run %s. Name only devices that run it with --detach.", unknown.Name, appID)
		}
		return err
	}
	if !interactive {
		if missing := plan.NeedsDetach(detach); len(missing) > 0 {
			return onlyDetach(len(missing))
		}
	}

	// A resumed delete shows and asks exactly like a first run: it signs only
	// for devices the operator saw and confirmed.
	if plan.Started() {
		say("%s is being deleted: %s a removal or a detach. Finishing.", appID, plural(len(rows), "device still needs", "devices still need"))
	}
	{
		if err := confirmOrYes(yes, interactive, fmt.Sprintf("Delete %s? This removes it from every device that runs it and deletes all its releases.", appID),
			usageErrorf("Not confirmed. Add --yes to delete it without a terminal."), errors.New("nothing was deleted")); err != nil {
			return err
		}
		if len(rows) > 0 {
			rels, err := op.releases(ctx, appID)
			if err != nil {
				return err
			}
			say("%s is still running on %s", appID, plural(len(rows), "device"))
			var order []string
			byDeployment := map[string][]string{}
			for _, r := range rows {
				if byDeployment[r.DeploymentID] == nil {
					order = append(order, r.DeploymentID)
				}
				byDeployment[r.DeploymentID] = append(byDeployment[r.DeploymentID], r.Name)
			}
			for _, id := range order {
				say("Deployment %q: %s: %s", op.deploymentName(ctx, id), plural(len(byDeployment[id]), "device"), strings.Join(byDeployment[id], ", "))
			}
			var relNames []string
			for _, r := range rels {
				relNames = append(relNames, cmp.Or(r.GetName(), r.GetId()))
			}
			if len(rels) > 0 {
				say("%s: %s", plural(len(rels), "release"), strings.Join(relNames, ", "))
			}
			say("Deleting the app removes it from these devices and deletes its %s. This cannot be undone.", plural(len(rels), "release"))
			say("A device that is offline removes the app when it next comes online.")
		}
	}

	for _, r := range rows {
		if detach[r.DeviceID] || !interactive {
			continue
		}
		if r.DetachOnly {
			if err := askUnreachable(r.Name, say); err != nil {
				return err
			}
			detach[r.DeviceID] = true
			continue
		}
		ok, err := askConfirm(fmt.Sprintf("Detach %s instead? The app keeps running there as a direct run.", r.Name))
		if err != nil {
			return err
		}
		detach[r.DeviceID] = ok
	}
	for _, r := range rows {
		if detach[r.DeviceID] {
			say("Detached devices keep the app, its image and its configuration, which may hold secrets. The app keeps running and restarts with the device. It stays until it is removed there or the device is reflashed.")
			break
		}
	}
	if len(rows) > 0 && !yes {
		typed, err := askText("Type the app name to confirm", "", "", nil)
		if err != nil {
			return err
		}
		if typed != appID {
			return errors.New("nothing was deleted")
		}
	}

	var approve func(context.Context, appregistry.Target) error
	if interactive {
		approve = func(_ context.Context, target appregistry.Target) error { return askUnreachable(target.Name, say) }
	}
	result, err := plan.Delete(ctx, detach, approve)
	if err != nil {
		var required *appregistry.DetachRequired
		switch {
		case errors.As(err, &required):
			err = onlyDetach(len(required.Targets))
		case errors.Is(err, appregistry.ErrDuplicateDevice):
			err = errors.New("cloud refused the delete: one call named a device twice. This is a wendy CLI bug: update the CLI, then run it again")
		}
		return fmt.Errorf("%w\nFinish it later with: wendy app delete %s", err, appID)
	}
	say("%s is deleted.", appID)
	for _, r := range rows {
		if result.Detach[r.DeviceID] {
			say("%s keeps running %s as a direct run.", r.Name, appID)
		}
	}
	return nil
}

// onlyDetach is the error for n devices the operator cannot reach, without a
// terminal to ask about them.
func onlyDetach(n int) error {
	return usageErrorf("%s only be detached. Add --detach <device> for each, or run in a terminal.", plural(n, "device can", "devices can"))
}

// askUnreachable asks to detach a device the operator cannot reach, the only
// statement they may sign for it.
func askUnreachable(device string, say func(string, ...any)) error {
	say("You can't reach %s. It can only be detached: the app keeps running there.", device)
	ok, err := askConfirm(fmt.Sprintf("Detach %s?", device))
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("Nothing was deleted. A device you can't reach can only be detached.")
	}
	return nil
}
