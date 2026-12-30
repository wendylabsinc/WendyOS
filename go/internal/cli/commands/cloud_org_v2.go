package commands

import (
	"context"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func organizationDirectory() accountops.Directory {
	return accountops.Directory{Refresh: cloudaccess.EnsureCloudAccessToken, Fresh: cloudaccess.OAuthAccessTokenFreshFor, Legacy: listOrgsFromCloud}
}

func cloudOrganizationName(ctx context.Context, auth *config.AuthConfig) string {
	return organizationDirectory().Name(ctx, auth)
}

// listCloudOrganizationsV2 is a var so unit tests can stub the v2 org listing
// without a live cloud connection.
var listCloudOrganizationsV2 = listCloudOrganizationsV2Impl

func listCloudOrganizationsV2Impl(ctx context.Context, auth *config.AuthConfig) ([]*pb.Organization, error) {
	return (accountops.Services{Refresh: cloudaccess.EnsureCloudAccessToken}).Organizations(ctx, auth)
}

// pickCloudOrgV2 shows the v2 organization picker. 'd' sets the default for
// every flow. When management is true ('wendy auth list-orgs'), the picker also
// lets 'd' clear the default it is pressed on, and offers 'r' (remove stored
// credentials) and Enter
// (copy the org ID) — the affordances the legacy v1 picker had, ported onto the
// v2 identity (WDY-3101). Selection flows pass management=false so Enter selects
// and the picker closes; wiring copy-on-Enter there would dead-end the wizard
// (WDY-1840).
var pickCloudOrgV2 = func(orgs []*pb.Organization, auth *config.AuthConfig, cfg *config.Config, management bool) (string, error) {
	picker := tui.NewPickerWithTitleAndColumns("Select an organisation", authPickerColumns)
	if cur, ok := cfg.ContextByName(cfg.CurrentContext); ok && cur.CloudGRPC == auth.CloudGRPC {
		picker.DefaultKey = cur.OrganizationKey()
	}
	picker.OnSetDefault = func(item tui.PickerItem) (string, error) {
		if err := persistSessionDefault(auth.CloudGRPC + "::" + item.Value.(string)); err != nil {
			return "", err
		}
		return "Default set to " + item.Name + ".", nil
	}
	if management {
		picker.OnUnsetDefault = func() (string, error) {
			c, err := config.Load()
			if err != nil {
				return "", fmt.Errorf("could not clear default: %w", err)
			}
			c.CurrentContext = ""
			c.DefaultCloudGRPC = ""
			c.DefaultOrgID = 0
			c.DefaultTenantUUID = ""
			if err := config.Save(c); err != nil {
				return "", err
			}
			return "Default cleared.", nil
		}
		picker.OnRemoveItem = func(item tui.PickerItem) (string, bool, *tui.PickerItem) {
			id, _ := item.Value.(string)
			c, err := config.Load()
			if err != nil {
				return fmt.Sprintf("Could not remove credentials: %v", err), true, nil
			}
			if !removeCloudSessionCreds(c, auth.CloudGRPC, id) {
				return fmt.Sprintf("No credentials stored for %s.", item.Name), true, nil
			}
			if err := config.Save(c); err != nil {
				return fmt.Sprintf("Could not save config: %v", err), true, nil
			}
			// Keep the row visible: the account still belongs to the org, it
			// just has no local credentials now.
			kept := item
			return fmt.Sprintf("Credentials removed for %s.", item.Name), false, &kept
		}
		picker.OnCopyItem = func(item tui.PickerItem) string {
			id, _ := item.Value.(string)
			_ = clipboardWriter(id)
			return fmt.Sprintf("Org ID %s (%s) copied to clipboard.", id, item.Name)
		}
	}
	var items []tui.PickerItem
	for _, org := range orgs {
		items = append(items, tui.PickerItem{Name: org.Name, Description: org.Id, Type: auth.CloudGRPC, DedupKey: org.Id, Value: org.Id})
	}
	model, _ := picker.Update(tui.PickerAddMsg{Items: items})
	picker = model.(tui.PickerModel)
	model, _ = picker.Update(tui.PickerDoneMsg{})
	picker = model.(tui.PickerModel)
	final, err := tui.RunProgram(tea.NewProgram(picker))
	if err != nil {
		return "", err
	}
	result := final.(tui.PickerModel)
	if result.Cancelled() || result.Selected() == nil {
		return "", ErrUserCancelled
	}
	return result.Selected().Value.(string), nil
}

// removeCloudSessionCreds drops the stored session for (cloudGRPC, tenantUUID)
// from cfg in place and reports whether one was removed. A v2 org is keyed by
// its (cloud endpoint, tenant UUID) pair — matching on the UUID alone would
// delete a same-UUID session on a different cloud.
func removeCloudSessionCreds(cfg *config.Config, cloudGRPC, tenantUUID string) bool {
	filtered := cfg.Auth[:0]
	removed := false
	for _, a := range cfg.Auth {
		if a.CloudGRPC == cloudGRPC && len(a.Certificates) > 0 && a.Certificates[0].TenantUUID() == tenantUUID {
			removed = true
			continue
		}
		filtered = append(filtered, a)
	}
	cfg.Auth = filtered
	return removed
}

func switchCloudOrganizationV2(ctx context.Context, cfg *config.Config, source *config.AuthConfig) (*config.AuthConfig, *config.Config, error) {
	orgs, err := listCloudOrganizationsV2(ctx, source)
	if err != nil {
		return nil, cfg, err
	}
	if len(orgs) == 0 {
		return nil, cfg, fmt.Errorf("your account belongs to no organizations")
	}
	id, err := pickCloudOrgV2(orgs, source, cfg, false)
	if err != nil {
		return nil, cfg, err
	}
	var chosen *pb.Organization
	for _, org := range orgs {
		if org.Id == id {
			chosen = org
			break
		}
	}
	if chosen == nil {
		return nil, cfg, fmt.Errorf("selected organization is no longer available")
	}
	find := func(cfg *config.Config) *config.AuthConfig {
		for i := range cfg.Auth {
			a := &cfg.Auth[i]
			if a.CloudGRPC == source.CloudGRPC && len(a.Certificates) > 0 && a.Certificates[0].TenantUUID() == id {
				return a
			}
		}
		return nil
	}
	if selected := find(cfg); selected != nil {
		if fresh, e := loadCloudOrgConfig(); e == nil {
			if a := find(fresh); a != nil {
				return a, fresh, nil
			}
		}
		return selected, cfg, nil
	}
	fmt.Println(tui.InfoMessage(fmt.Sprintf("No credentials are stored for %s (%s). Complete login and select that organization in the browser.", chosen.Name, id)))
	if err := relogin(ctx, source); err != nil {
		return nil, cfg, err
	}
	fresh, err := loadCloudOrgConfig()
	if err != nil {
		return nil, cfg, err
	}
	if a := find(fresh); a != nil {
		return a, fresh, nil
	}
	return nil, fresh, fmt.Errorf("login completed without credentials for selected organization %q (%s)", chosen.Name, id)
}
