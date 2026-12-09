package commands

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"google.golang.org/grpc"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

type appAccessChoice struct {
	id, who, label string
	role           string // empty until selected
}

func appPeople(ctx context.Context, conn grpc.ClientConnInterface, org, selfSubject string) ([]appAccessChoice, error) {
	members, err := cloudpb.NewOrganizationServiceClient(conn).ListMembers(ctx, &cloudpb.ListMembersRequest{OrganizationId: org})
	if err != nil {
		return nil, fmt.Errorf("reading your organization's members: %w", err)
	}
	users := cloudpb.NewUserServiceClient(conn)
	var choices []appAccessChoice
	for _, m := range members.GetMembers() {
		id := m.GetUserId()
		if id == "" || (selfSubject != "" && m.GetSubject() == selfSubject) {
			continue
		}
		email, name := m.GetEmail(), m.GetName()
		if m.Email == nil { // Older servers only include the user ID in ListMembers.
			user, err := users.GetUser(ctx, &cloudpb.GetUserRequest{Id: id})
			if err != nil {
				return nil, fmt.Errorf("reading your organization's members: %w", err)
			}
			email, name = user.GetEmail(), user.GetName()
		}
		who := cmp.Or(email, id)
		label := who
		if name != "" && name != who {
			label = name + "  " + who
		}
		choices = append(choices, appAccessChoice{id: id, who: who, label: label})
	}
	return choices, nil
}

func appGroups(ctx context.Context, conn grpc.ClientConnInterface, org string) ([]appAccessChoice, error) {
	resp, err := cloudpb.NewOrganizationRealmGroupRoleServiceClient(conn).ListOrganizationRealmGroups(ctx, &cloudpb.ListOrganizationRealmGroupsRequest{OrganizationId: org})
	if err != nil {
		return nil, fmt.Errorf("reading your organization's groups: %w", err)
	}
	var choices []appAccessChoice
	for _, group := range resp.GetGroups() {
		if id := group.GetGroupName(); id != "" {
			label := id
			if name := group.GetName(); name != "" && name != id {
				label = name + "  " + id
			}
			choices = append(choices, appAccessChoice{id: id, who: id, label: label})
		}
	}
	return choices, nil
}

const (
	accessPeople = iota
	accessGroups
	accessRole
)

var accessTabNames = [...]string{"People", "Groups", "Role"}

type accessDirectory struct {
	tab     int
	choices []appAccessChoice
	err     error
}

type appAccessPicker struct {
	load          tea.Cmd
	directories   [2]*accessDirectory
	tab           int
	cursor        [3]int
	search        textinput.Model
	roles         []string
	role          string
	width, height int
	accepted      bool
	selected      int
}

func newAppAccessPicker(roleIDs map[string]string) appAccessPicker {
	m := appAccessPicker{search: textinput.New()}
	m.search.Prompt = "Search: "
	m.search.Placeholder = "Name or email"
	for _, role := range appRoles {
		if roleIDs[role] != "" {
			m.roles = append(m.roles, role)
		}
	}
	if roleIDs["viewer"] != "" {
		m.role = "viewer"
	}
	return m
}

func runAppAccessPicker(ctx context.Context, conn grpc.ClientConnInterface, org, selfSubject string, roleIDs map[string]string) ([]appGrant, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m := newAppAccessPicker(roleIDs)
	m.load = tea.Batch(func() tea.Msg {
		rows, err := appPeople(ctx, conn, org, selfSubject)
		return accessDirectory{accessPeople, rows, err}
	}, func() tea.Msg {
		rows, err := appGroups(ctx, conn, org)
		return accessDirectory{accessGroups, rows, err}
	})
	result, err := tui.RunProgram(tui.NewProgram(m, tea.WithContext(ctx)))
	if err != nil {
		return nil, err
	}
	picker := result.(appAccessPicker)
	if !picker.accepted {
		return nil, tui.ErrCancelled
	}
	return picker.grants(), nil
}

func (m appAccessPicker) grants() []appGrant {
	var grants []appGrant
	for tab, directory := range m.directories {
		if directory == nil {
			continue
		}
		for _, choice := range directory.choices {
			if choice.role == "" {
				continue
			}
			g := appGrant{who: choice.who, role: choice.role}
			if tab == accessPeople {
				g.userID = choice.id
			}
			grants = append(grants, g)
		}
	}
	return grants
}

func (m appAccessPicker) Init() tea.Cmd { return m.load }

func (m appAccessPicker) visibleChoices() []*appAccessChoice {
	if m.tab == accessRole || m.directories[m.tab] == nil {
		return nil
	}
	choices := m.directories[m.tab].choices
	query := ""
	if m.tab == accessPeople {
		query = strings.ToLower(strings.TrimSpace(m.search.Value()))
	}
	rows := make([]*appAccessChoice, 0, len(choices))
	for i := range choices {
		if query == "" || strings.Contains(strings.ToLower(choices[i].label), query) {
			rows = append(rows, &choices[i])
		}
	}
	return rows
}

func (m appAccessPicker) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case accessDirectory:
		slices.SortFunc(msg.choices, func(a, b appAccessChoice) int {
			return cmp.Or(strings.Compare(strings.ToLower(a.label), strings.ToLower(b.label)), strings.Compare(a.id, b.id))
		})
		m.directories[msg.tab] = &msg
		m.cursor[msg.tab] = 0
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.search.Width = max(1, msg.Width-len(m.search.Prompt)-1)
	case tea.KeyMsg:
		if m.search.Focused() {
			switch msg.Type {
			case tea.KeyEnter:
				m.search.Blur()
				return m, nil
			case tea.KeyTab, tea.KeyShiftTab:
				m.search.Blur()
			case tea.KeyCtrlC, tea.KeyEsc, tea.KeyUp, tea.KeyDown:
				// Use the picker controls while editing.
			default:
				return m.updateSearch(msg)
			}
		}
		row := m.cursor[m.tab]
		switch msg.String() {
		case "/":
			if m.tab == accessPeople {
				cmd := m.search.Focus()
				return m, cmd
			}
		case "tab", "shift+tab":
			m.tab = (m.tab + tabCycleDelta(msg.String()) + len(accessTabNames)) % len(accessTabNames)
		case "up", "k":
			m.cursor[m.tab] = max(0, row-1)
		case "down", "j":
			count := len(m.roles)
			if m.tab != accessRole {
				count = len(m.visibleChoices())
			}
			m.cursor[m.tab] = max(0, min(row+1, count-1))
		case " ":
			if m.tab == accessRole {
				if row < len(m.roles) {
					m.role = m.roles[row]
				}
			} else if m.role != "" {
				rows := m.visibleChoices()
				if row >= len(rows) {
					break
				}
				choice := rows[row]
				if choice.role == "" {
					choice.role = m.role
					m.selected++
				} else {
					choice.role = ""
					m.selected--
				}
			}
		case "enter":
			m.accepted = true
			return m, tea.Quit
		case "esc":
			if m.tab == accessPeople && (m.search.Focused() || m.search.Value() != "") {
				m.search.SetValue("")
				m.search.Blur()
				m.cursor[accessPeople] = 0
				return m, nil
			}
			return m, tea.Quit
		case "ctrl+c":
			return m, tea.Quit
		}
	default:
		if m.search.Focused() {
			return m.updateSearch(msg)
		}
	}
	return m, nil
}

func (m appAccessPicker) updateSearch(msg tea.Msg) (tea.Model, tea.Cmd) {
	before := m.search.Value()
	var cmd tea.Cmd
	m.search, cmd = m.search.Update(msg)
	if m.search.Value() != before {
		m.cursor[accessPeople] = 0
	}
	return m, cmd
}

func (m appAccessPicker) View() string {
	if m.accepted {
		return ""
	}
	var tabs []string
	for i, name := range accessTabNames {
		if i == m.tab {
			name = tui.Header("[" + name + "]")
		}
		tabs = append(tabs, name)
	}
	var b strings.Builder
	fmt.Fprint(&b, strings.Join(tabs, "  "))
	if m.role != "" {
		fmt.Fprintf(&b, "    %s · %d selected", appRoleLabel(m.role), m.selected)
	}
	b.WriteByte('\n')
	hint := "Space toggles access"
	switch {
	case len(m.roles) == 0:
		hint = "No app roles available"
	case m.tab == accessRole:
		hint = "Space sets the role for new selections"
	case m.role == "":
		hint = "Choose a role before adding people or groups"
	}
	navigation := "Tab/Shift+Tab switches tabs · ↑/↓ moves"
	if m.tab == accessPeople {
		navigation += " · / searches by name or email"
	}
	showSearch := m.tab == accessPeople && (m.search.Focused() || m.search.Value() != "")
	switch {
	case m.search.Focused():
		hint = "Type to search · Enter browses matches · Esc clears search"
	case showSearch:
		hint += " · Enter continues · Esc clears search"
	default:
		hint += " · Enter continues · Esc cancels"
	}
	fmt.Fprintf(&b, "%s\n%s\n", tui.Dim(navigation), tui.Dim(hint))
	if showSearch {
		b.WriteString(m.search.View())
	}
	b.WriteByte('\n')
	rows := m.visibleChoices()
	if m.tab != accessRole {
		d := m.directories[m.tab]
		switch {
		case d == nil:
			fmt.Fprintf(&b, "Loading %s…", strings.ToLower(accessTabNames[m.tab]))
		case d.err != nil:
			fmt.Fprintf(&b, "%s\nUse --access to specify a grant by hand.", tui.StripControl(d.err.Error()))
		case len(d.choices) == 0:
			fmt.Fprintf(&b, "No %s to add.", strings.ToLower(accessTabNames[m.tab]))
		case len(rows) == 0:
			b.WriteString("No matching people.")
		}
	}
	count := len(rows)
	if m.tab == accessRole {
		count = len(m.roles)
	}
	height := max(1, m.height-5)
	if m.height == 0 {
		height = 10
	}
	row := m.cursor[m.tab]
	start := max(0, min(row-height/2, count-height))
	for i := start; i < min(count, start+height); i++ {
		var label, mark string
		if m.tab == accessRole {
			label, mark = appRoleLabel(m.roles[i]), "( )"
			if m.roles[i] == m.role {
				mark = "(•)"
			}
		} else {
			c := rows[i]
			label, mark = tui.StripControl(c.label), "[ ]"
			if m.role == "" {
				mark = " · "
			}
			if c.role != "" {
				mark = "[x]"
				label = appRoleLabel(c.role) + "  " + label
			}
		}
		line := "  " + mark + " " + label
		if i == row {
			line = tui.Header("▸ " + line[2:])
		}
		b.WriteString(line + "\n")
	}
	return tui.CropANSIView(strings.TrimRight(b.String(), "\n"), 0, m.width)
}
