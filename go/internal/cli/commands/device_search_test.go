package commands

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

func searchKeys(m tea.Model, text string) tea.Model {
	for _, r := range text {
		m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	return m
}

func TestDevicePickerSearchSelectsCloudMatchAfterRefresh(t *testing.T) {
	m := newDevicePickerModel(context.Background(), tui.NewPicker(), pickerAuth(7), 0, true, devicePickerCloudTab)
	target := &cloudpb.Asset{Id: 2, Name: "lab-SQUADron"}
	other := &cloudpb.Asset{Id: 1, Name: "other"}
	scan := func(assets ...*cloudpb.Asset) {
		updated, _ := m.Update(devicePickerCloudMsg{msg: cloudScanMsg{assets: assets}})
		m = updated.(devicePickerModel)
	}
	scan(other, target)
	m = searchKeys(m, "/squadro").(devicePickerModel)
	scan(&cloudpb.Asset{Id: 3, Name: "other-squadron"}, other, target)
	result, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	choice, ok := result.(devicePickerModel).choice()
	if !ok || choice.Cloud != target {
		t.Fatalf("selected %+v after the cloud roster changed, want %v", choice, target)
	}
}

func TestDiscoverSearchAcrossTabs(t *testing.T) {
	m := newTestDiscoverTabsModel(7, 7)
	update := func(msg tea.Msg) {
		updated, _ := m.Update(msg)
		m = updated.(discoverTabsModel)
	}
	update(discoverTabsLocalMsg{msg: usbScanMsg{devices: []models.USBDevice{{DisplayName: "kit-a"}, {DisplayName: "kit-b"}}}})
	update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/B")})
	if len(m.local.tableItems) != 1 || m.local.tableItems[0].info.Name != "kit-b" {
		t.Fatalf("unexpected Nearby matches: %s", m.View())
	}

	update(tea.KeyMsg{Type: tea.KeyTab})
	update(discoverTabsSimulatorMsg{msg: simulatorVMsMsg{vms: []vm.Status{stoppedVM("lab-rack", ""), stoppedVM("spare", "")}}})
	m = searchKeys(m, "/rack").(discoverTabsModel)
	if view := m.View(); m.action != devicePickerNoAction || !strings.Contains(view, "lab-rack") || strings.Contains(view, "spare") {
		t.Fatalf("unexpected Simulator matches: %s", view)
	}

	update(tea.KeyMsg{Type: tea.KeyTab})
	update(discoverTabsCloudMsg{msg: cloudScanMsg{assets: []*cloudpb.Asset{{Id: 1, Name: "node"}}}})
	m = searchKeys(m, "/out").(discoverTabsModel)
	update(tea.KeyMsg{Type: tea.KeyEnter})
	if view := m.View(); m.action != devicePickerNoAction || m.cloud.flashMessage != "" || !strings.Contains(view, "No matches") {
		t.Fatalf("empty Cloud search ran a shortcut or copied a row: %s", view)
	}
	update(tea.KeyMsg{Type: tea.KeyEsc})
	if view := m.View(); !strings.Contains(view, "node") || !strings.Contains(view, "o switch") {
		t.Fatalf("Esc did not restore the Cloud list and shortcuts: %s", view)
	}

	update(tea.KeyMsg{Type: tea.KeyTab})
	if view := m.View(); !strings.Contains(view, "kit-b") || strings.Contains(view, "kit-a") {
		t.Fatalf("Nearby lost its search after switching tabs: %s", view)
	}
}
