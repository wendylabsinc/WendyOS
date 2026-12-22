package commands

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

var pickDriverFn = func(title string, items []tui.PickerItem) (string, error) {
	return pickFromItemsWithColumns(title, items, []tui.PickerColumn{
		{Title: "Name", MinWidth: 16, Required: true, Value: func(i tui.PickerItem) string { return i.Name }},
		{Title: "Status", MinWidth: 12, Required: true, Value: func(i tui.PickerItem) string { return i.Type }},
		{Title: "Version", MinWidth: 10, Value: func(i tui.PickerItem) string { return i.AgentVersion }},
		{Title: "Modules", MinWidth: 12, Value: func(i tui.PickerItem) string { return i.Parameters }},
	})
}

var pickDriverActionFn = pickFromItems

func runDriversInteractive(ctx context.Context, source driverManifestOptions) error {
	target, err := resolveDriversTargetFn(ctx)
	if err != nil {
		return err
	}
	defer target.Close()
	deviceType, dl, err := deviceDriverCoords(ctx, target)
	if err != nil {
		return err
	}
	exts, err := driverExtensionsForChannelFn(ctx, deviceType, dl.GetBaseVersion(), source.nightly, source.pr)
	if err != nil {
		// An interrupt ends the command rather than reading as an outage.
		if (len(dl.GetInstalled()) == 0 && len(dl.GetBuiltinDrivers()) == 0) || ctx.Err() != nil {
			return err
		}
		// A registry outage must not prevent managing what is already on the device.
		cliLogln("%s", tui.WarningMessage(fmt.Sprintf("Could not list published drivers: %v", err)))
		if len(dl.GetBuiltinDrivers()) > 0 {
			cliLogln("Installed and built-in drivers can still be turned on or removed.")
		} else {
			cliLogln("Installed drivers can still be removed.")
		}
		exts = nil
	}
	return runDriversScreen(ctx, target.Agent, dl, exts, source)
}

// driverPickerItems includes installed-only drivers so local, stale and
// unreadable add-ons remain manageable without a published replacement.
// Bundled drivers show their state as `drivers list` does.
func driverPickerItems(dl *agentpbv2.ListDriversResponse, exts []extensionEntry) []tui.PickerItem {
	rows := map[string]tui.PickerItem{}
	for _, d := range dl.GetInstalled() {
		state := "installed"
		if driverStale(d, dl.GetKernelVersion()) {
			state = "stale"
		} else if d.GetLoaded() {
			state = "loaded"
		}
		// Prefer a usable installed copy over one staged for another kernel.
		if prev, ok := rows[d.GetName()]; ok && prev.Type != "stale" {
			continue
		}
		rows[d.GetName()] = tui.PickerItem{
			Name: d.GetName(), Type: state, AgentVersion: d.GetVersion(), Parameters: strings.Join(d.GetModulesLoad(), ", "),
			Value: d.GetName(), Hint: "Select to manage this installed driver.",
		}
	}
	for _, e := range exts {
		if !kernelMatches(e, dl.GetKernelVersion()) {
			continue
		}
		row, installed := rows[e.Name]
		if installed {
			// The row keeps what the device runs; the published build is what
			// Reinstall would apply.
			row.Hint = "Select to reinstall or remove this driver."
			if e.Version != "" {
				row.Hint = fmt.Sprintf("Published %s. %s", e.Version, row.Hint)
			}
		} else {
			row = tui.PickerItem{
				Name: e.Name, Type: "available", AgentVersion: e.Version, Parameters: strings.Join(e.ModulesLoad, ", "),
				Value: e.Name, Hint: "Select to install this driver.",
			}
		}
		rows[e.Name] = row
	}
	for _, b := range dl.GetBuiltinDrivers() {
		row := rows[b.GetName()]
		row.Name, row.Value = b.GetName(), b.GetName()
		row.Type, row.AgentVersion = builtinState(b), b.GetVersion()
		row.Hint = "Built-in driver. Select to turn it on or off."
		rows[b.GetName()] = row
	}
	items := make([]tui.PickerItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, row)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items
}

func runDriversScreen(ctx context.Context, conn *grpcclient.AgentConnection, dl *agentpbv2.ListDriversResponse, exts []extensionEntry, source driverManifestOptions) error {
	items := driverPickerItems(dl, exts)
	if len(items) == 0 {
		cliLogln("No driver add-ons installed or published for this kernel.")
		return nil
	}
	name, err := pickDriverFn(fmt.Sprintf("Drivers: %s, kernel %s", source.label(dl.GetBaseVersion()), dl.GetKernelVersion()), items)
	if err != nil {
		return err
	}
	installed := false
	for _, d := range dl.GetInstalled() {
		if d.GetName() == name {
			installed = true
			break
		}
	}
	e, available := selectExtension(exts, name, dl.GetKernelVersion())
	builtin := findBuiltinDriver(dl, name)
	var actions []tui.PickerItem
	// As with `drivers install`, only a channel flag downloads a bundled name.
	if available && (builtin == nil || source.nightly || source.pr > 0) {
		label := "Install"
		if installed {
			label = "Reinstall"
		}
		actions = append(actions, tui.PickerItem{Name: label, Description: e.Version, Value: "install", SortKey: "1"})
	}
	removeLabel, removeNote := "Remove", ""
	if builtin != nil {
		switch builtinState(builtin) {
		case "off", "overridden", "inactive":
			actions = append(actions, tui.PickerItem{Name: "Turn on", Value: "enable", SortKey: "2"})
		}
		switch {
		case builtin.GetEnabled() && installed:
			// RemoveDriver deletes every /data copy as well, so the prompt says so.
			removeNote = " This removes the /data copy and turns the built-in copy off."
		case builtin.GetEnabled():
			removeLabel = "Turn off"
		}
	}
	removable := installed || (builtin != nil && builtin.GetEnabled())
	if removable {
		actions = append(actions, tui.PickerItem{Name: removeLabel, Value: "remove", SortKey: "3"})
	}
	actions = append(actions, tui.PickerItem{Name: "Cancel", Value: "cancel", SortKey: "4"})
	action, err := pickDriverActionFn("Manage driver "+name, actions)
	if err != nil {
		return err
	}
	switch action {
	case "install":
		if !available {
			return fmt.Errorf("no compatible driver %q published", name)
		}
		spec, err := publishedDriverSpec(e)
		if err != nil {
			return err
		}
		return installDriver(ctx, conn, spec, "")
	case "enable":
		if builtin == nil {
			return fmt.Errorf("driver %q is not built in", name)
		}
		// Enabling drops every /data copy of the name, so ask first.
		if installed {
			confirmed, err := confirmDriverRemovalFn(fmt.Sprintf("Turn on the built-in %s? This removes the /data copy.", name))
			if errors.Is(err, tui.ErrCancelled) {
				return ErrUserCancelled
			}
			if err != nil {
				return err
			}
			if !confirmed {
				cliNotice("Cancelled.")
				return nil
			}
		}
		err := enableBuiltinDriver(ctx, conn.DriverService, name)
		if !errors.Is(err, errEnableUnsupported) || !available {
			return err
		}
		spec, err := publishedDriverSpec(e)
		if err != nil {
			return err
		}
		return installDriver(ctx, conn, spec, "")
	case "remove":
		if !removable {
			return fmt.Errorf("driver %q is not installed", name)
		}
		confirmed, err := confirmDriverRemovalFn(fmt.Sprintf("%s driver %s?%s", removeLabel, name, removeNote))
		if errors.Is(err, tui.ErrCancelled) {
			return ErrUserCancelled
		}
		if err != nil {
			return err
		}
		if confirmed {
			return removeDriver(ctx, conn.DriverService, name)
		}
	case "cancel":
	default:
		return fmt.Errorf("unknown driver action %q", action)
	}
	cliNotice("Cancelled.")
	return nil
}
