package commands

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
)

func TestDeployPickerSearchAcrossTabs(t *testing.T) {
	m := newDeployTargetPicker(deployTargetLists{
		deployDevices: {{Label: "Yankee J", Value: "dev1"}, {Label: "Yankee K", Value: "dev2"}, {Label: "Other", Value: "dev3"}},
		deploySites:   {{Label: "West Plant", Value: "site1"}},
		deployTags:    {{Label: "Yankee J", Value: "tag:1,west"}},
	})
	update := func(msg tea.Msg) {
		next, _ := m.Update(msg)
		m = next.(deployTargetPicker)
	}
	key := func(k tea.KeyType) { update(tea.KeyMsg{Type: k}) }
	write := func(s string) {
		for _, r := range s {
			if r == ' ' {
				key(tea.KeySpace)
			} else {
				update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
			}
		}
	}
	update(tea.WindowSizeMsg{Width: 80, Height: 24})
	key(tea.KeyEnter)
	if m.accepted || !strings.Contains(m.View(), "Select at least one") {
		t.Fatal(m.View())
	}
	write("yankee j")
	if view := m.View(); !strings.Contains(view, "Filter devices: yankee j") || !strings.Contains(view, "Yankee J") || strings.Contains(view, "Yankee K") {
		t.Fatal(view)
	}
	key(tea.KeyRight)
	key(tea.KeyTab)
	write("west p")
	key(tea.KeyDown)
	key(tea.KeySpace)
	key(tea.KeyTab)
	write("yankee j")
	key(tea.KeyCtrlA)
	key(tea.KeyTab)
	if view := m.View(); !strings.Contains(view, "[Devices (1)]") || !strings.Contains(view, "Filter devices: yankee j") || !strings.Contains(view, "[x] Yankee J") {
		t.Fatal(view)
	}
	key(tea.KeyBackspace)
	key(tea.KeyCtrlA) // both Yankees are now selected
	write("k")
	key(tea.KeyCtrlA) // deselect only K
	key(tea.KeyCtrlU)
	key(tea.KeyShiftTab)
	write(" extra")
	if view := m.View(); !strings.Contains(view, "No matching tags") || !strings.Contains(view, "Tags (1)") {
		t.Fatal(view)
	}
	key(tea.KeyCtrlA) // no matches: preserve existing picks
	key(tea.KeyEnter)
	want := deployTargetSelections{deployDevices: {"dev1"}, deploySites: {"site1"}, deployTags: {"tag:1,west"}}
	if !m.accepted || !reflect.DeepEqual(m.selections(), want) {
		t.Fatalf("selected %v, want %v", m.selections(), want)
	}
}

func TestDeployPickerScrollAndCancel(t *testing.T) {
	var items deployTargetLists
	for i := range 30 {
		items[deployDevices] = append(items[deployDevices], tui.ChecklistItem{Label: fmt.Sprintf("Device %02d", i)})
	}
	m := newDeployTargetPicker(items)
	update := func(msg tea.Msg) {
		next, _ := m.Update(msg)
		m = next.(deployTargetPicker)
	}
	update(tea.WindowSizeMsg{Width: 80, Height: 12})
	for range 29 {
		update(tea.KeyMsg{Type: tea.KeyDown})
	}
	view := m.View()
	if strings.Contains(view, "Device 00") || !strings.Contains(view, "▸ [ ] Device 29") || len(strings.Split(view, "\n")) > 12 {
		t.Fatal(view)
	}
	update(tea.KeyMsg{Type: tea.KeyTab})
	if !strings.Contains(m.View(), "No sites available") {
		t.Fatal(m.View())
	}
	update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.accepted || !m.cancelled {
		t.Fatal("expected cancellation")
	}
}
