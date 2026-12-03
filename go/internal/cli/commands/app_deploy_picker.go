package commands

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
)

const (
	deployDevices = iota
	deploySites
	deployTags
	deployTabCount
)

var deployTabNames = [deployTabCount]string{"Devices", "Sites", "Tags"}

type deployTargetLists [deployTabCount][]tui.ChecklistItem
type deployTargetSelections [deployTabCount][]string

type deployTargetTab struct {
	items   []tui.ChecklistItem
	query   string
	cursor  int
	editing bool
}

func (tab deployTargetTab) matches() []int {
	query := strings.ToLower(tab.query)
	var matches []int
	for i, item := range tab.items {
		if strings.Contains(strings.ToLower(item.Label), query) {
			matches = append(matches, i)
		}
	}
	return matches
}

type deployTargetPicker struct {
	tabs          [deployTabCount]deployTargetTab
	tab           int
	width, height int
	needSelection bool
	accepted      bool
	cancelled     bool
}

func newDeployTargetPicker(items deployTargetLists) deployTargetPicker {
	var m deployTargetPicker
	for i, group := range items {
		rows := slices.Clone(group)
		slices.SortFunc(rows, func(a, b tui.ChecklistItem) int {
			return cmp.Or(strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label)), strings.Compare(a.Value, b.Value))
		})
		m.tabs[i].items = rows
	}
	return m
}

func runDeployTargetPicker(items deployTargetLists) (deployTargetSelections, error) {
	result, err := tui.RunProgram(tui.NewProgram(newDeployTargetPicker(items)))
	if err != nil {
		return deployTargetSelections{}, err
	}
	picker := result.(deployTargetPicker)
	if !picker.accepted {
		return deployTargetSelections{}, tui.ErrCancelled
	}
	return picker.selections(), nil
}

func (m deployTargetPicker) selections() deployTargetSelections {
	var selected deployTargetSelections
	for i, tab := range m.tabs {
		for _, item := range tab.items {
			if item.Selected {
				selected[i] = append(selected[i], item.Value)
			}
		}
	}
	return selected
}

func (m deployTargetPicker) Init() tea.Cmd { return nil }

func (m deployTargetPicker) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tea.KeyMsg:
		tab := &m.tabs[m.tab]
		m.needSelection = false
		switch msg.Type {
		case tea.KeyTab, tea.KeyShiftTab:
			m.tab = (m.tab + tabCycleDelta(msg.String()) + deployTabCount) % deployTabCount
		case tea.KeyEsc, tea.KeyCtrlC:
			m.cancelled = true
			return m, tea.Quit
		case tea.KeyEnter:
			for _, selected := range m.selections() {
				if len(selected) > 0 {
					m.accepted = true
					return m, tea.Quit
				}
			}
			m.needSelection = true
		case tea.KeyBackspace:
			query := []rune(tab.query)
			if len(query) > 0 {
				tab.query = string(query[:len(query)-1])
			}
			tab.cursor, tab.editing = 0, tab.query != ""
		case tea.KeyCtrlU:
			tab.query, tab.cursor, tab.editing = "", 0, false
		case tea.KeyUp:
			tab.cursor, tab.editing = max(0, tab.cursor-1), false
		case tea.KeyDown:
			if !tab.editing {
				tab.cursor = max(0, min(tab.cursor+1, len(tab.matches())-1))
			}
			tab.editing = false
		case tea.KeyCtrlA:
			// Apply the same toggle to all matches on this tab. Hidden rows keep their state.
			matches := tab.matches()
			selectMatches := slices.ContainsFunc(matches, func(i int) bool { return !tab.items[i].Selected })
			for _, i := range matches {
				tab.items[i].Selected = selectMatches
			}
		case tea.KeyRight, tea.KeySpace, tea.KeyRunes:
			if msg.Type == tea.KeyRight || (msg.Type == tea.KeySpace && !tab.editing) {
				if matches := tab.matches(); tab.cursor < len(matches) {
					item := &tab.items[matches[tab.cursor]]
					item.Selected = !item.Selected
				}
			} else if !msg.Alt {
				input := string(msg.Runes)
				if msg.Type == tea.KeySpace {
					input = " "
				}
				query := []rune(tab.query + tui.StripControl(input))
				tab.query = string(query[:min(len(query), 256)])
				tab.cursor, tab.editing = 0, true
			}
		}
	}
	return m, nil
}

func (m deployTargetPicker) View() string {
	if m.accepted || m.cancelled {
		return ""
	}
	var b strings.Builder
	selected := m.selections()
	for i, name := range deployTabNames {
		if i > 0 {
			b.WriteString("  ")
		}
		if n := len(selected[i]); n > 0 {
			name += fmt.Sprintf(" (%d)", n)
		}
		if i == m.tab {
			name = tui.Header("[" + name + "]")
		}
		b.WriteString(name)
	}
	tab := m.tabs[m.tab]
	fmt.Fprintf(&b, "\nFilter %s: %s\n", strings.ToLower(deployTabNames[m.tab]), tab.query)
	hint := "Type to filter · ↑/↓ move · Space or → toggle"
	if tab.editing {
		hint = "Type to filter · ↓ focus list · → toggle · Ctrl+U clear"
	}
	fmt.Fprintln(&b, tui.Dim(hint))
	fmt.Fprintln(&b, tui.Dim("Tab/Shift+Tab switch · Ctrl+A toggle matches on this tab"))
	fmt.Fprintln(&b, tui.Dim("Enter continue · Esc cancel"))
	if m.needSelection {
		fmt.Fprintln(&b, "Select at least one deployment target.")
	}
	matches := tab.matches()
	if len(matches) == 0 {
		if tab.query == "" {
			fmt.Fprintf(&b, "No %s available.", strings.ToLower(deployTabNames[m.tab]))
		} else {
			fmt.Fprintf(&b, "No matching %s.", strings.ToLower(deployTabNames[m.tab]))
		}
	} else {
		rows := 10
		if m.height > 0 {
			rows = max(1, m.height-strings.Count(b.String(), "\n")-1)
		}
		start := max(0, min(tab.cursor-rows/2, len(matches)-rows))
		for i := start; i < min(len(matches), start+rows); i++ {
			item := tab.items[matches[i]]
			mark := "[ ]"
			if item.Selected {
				mark = "[x]"
			}
			row := mark + " " + item.Label
			if tab.cursor == i {
				row = tui.Header("▸ " + row)
			} else {
				row = "  " + row
			}
			fmt.Fprintln(&b, row+"  "+tui.Dim(item.Description))
		}
	}
	return tui.CropANSIView(strings.TrimRight(b.String(), "\n"), 0, m.width)
}
