package commands

import (
	"fmt"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/simulator"
)

func newVMRobotProjectCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "project", Short: "Link and watch local Go2/G1 environment files"}
	for _, action := range []string{"init", "link", "sync", "watch"} {
		sub := &cobra.Command{Use: action + " <folder>", Args: cobra.ExactArgs(1), Short: map[string]string{
			"init": "Create a scene project and link it to an explicit running VM", "link": "Link an existing scene project to an explicit running VM", "sync": "Validate and apply the linked project's current snapshot", "watch": "Watch and sync stable edits; Ctrl+C disconnects without stopping the VM",
		}[action]}
		if action == "init" || action == "link" {
			sub.Flags().String("vm", "", "Explicit Go2/G1 VM name (required)")
			_ = sub.MarkFlagRequired("vm")
		}
		sub.RunE = func(c *cobra.Command, args []string) error { return runVMRobotProject(c, action, args[0]) }
		cmd.AddCommand(sub)
	}
	return cmd
}

func runVMRobotProject(cmd *cobra.Command, action, folder string) error {
	projects := simulator.Projects{ValidateSource: func(name string, profile simulator.RobotProfile) error {
		runtime, err := robotRuntimeForKind(profile.Kind)
		if err != nil {
			return err
		}
		return runtime.validateSource(name, profile)
	}}
	ctx := cmd.Context()
	if action == "init" || action == "link" {
		name, _ := cmd.Flags().GetString("vm")
		if err := projects.Link(ctx, name, folder, action == "init"); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Linked %s to vm:%s. Run 'wendy vm robot project watch %s'.\n", folder, name, folder)
		return nil
	}
	link, err := simulator.ReadLink(folder)
	if err != nil {
		return err
	}
	if action == "sync" {
		result, err := projects.Sync(ctx, folder, link)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Synced %s to vm:%s (revision %.8s). Changed scenes reset and pause physics; resume and rearm in %s.\n", folder, link.VM, result.Revision, result.URL)
		return nil
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Watching %s for vm:%s; successful edits reset and pause physics.\n", folder, link.VM)
	return projects.Watch(ctx, folder, link, func(result simulator.SyncResult, err error) {
		if err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), err)
			return
		}
		state := "unchanged"
		if result.Changed {
			state = "reset and paused"
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Synced %.8s · %s · %s\n", result.Revision, state, result.URL)
	})
}
