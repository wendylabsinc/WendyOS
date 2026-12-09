package commands

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"google.golang.org/grpc"

	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func accessUpdate(m appAccessPicker, msg tea.Msg) appAccessPicker {
	updated, _ := m.Update(msg)
	return updated.(appAccessPicker)
}

func accessKeys(m appAccessPicker, keys ...tea.KeyType) appAccessPicker {
	for _, key := range keys {
		m = accessUpdate(m, tea.KeyMsg{Type: key})
	}
	return m
}

func TestAppCreatePicksPeopleAndGroups(t *testing.T) {
	_, fake := appFixture(t)
	isInteractiveTerminalFn = func() bool { return true }
	fake.users["u-ben"] = "ben@example.com"
	previous := pickAppAccess
	t.Cleanup(func() { pickAppAccess = previous })
	pickAppAccess = func(ctx context.Context, conn grpc.ClientConnInterface, org, self string, roleIDs map[string]string) ([]appGrant, error) {
		people, err := appPeople(ctx, conn, org, self)
		if err != nil {
			return nil, err
		}
		groups, err := appGroups(ctx, conn, org)
		if err != nil {
			return nil, err
		}
		m := accessUpdate(newAppAccessPicker(roleIDs), accessDirectory{accessPeople, people, nil})
		m = accessUpdate(m, accessDirectory{accessGroups, groups, nil})
		m = accessKeys(m, tea.KeySpace, tea.KeyDown, tea.KeySpace, tea.KeyUp, tea.KeySpace) // Keep Ben, remove Ana.
		m = accessKeys(m, tea.KeyShiftTab, tea.KeyDown, tea.KeyDown, tea.KeySpace)          // Developer for subsequent picks.
		m = accessKeys(m, tea.KeyShiftTab, tea.KeySpace, tea.KeyTab, tea.KeyTab)
		if view := m.View(); !strings.Contains(view, "2 selected") || !strings.Contains(view, "[x] App viewer  ben@example.com") {
			t.Fatalf("people after switching roles:\n%s", view)
		}
		m = accessKeys(m, tea.KeyEnter)
		if !m.accepted {
			t.Fatal("Enter did not accept the selection")
		}
		return m.grants(), nil
	}
	out, err := runApp(newAppCreateCmd(), "--name", "Cam", "--app", "cam", "--details", "", "--no-notifications", "--org-default", "--yes")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Access: You (App owner), ben@example.com (App viewer), https://issuer.example#ops (App developer)") {
		t.Fatalf("review:\n%s", out)
	}
	bindings := fake.signed(cloudpb.AccessService_CreateBinding_FullMethodName)
	if len(bindings) != 2 {
		t.Fatalf("got %d bindings", len(bindings))
	}
	person := bindings[0].payload.(*cloudpb.CreateBindingRequest)
	group := bindings[1].payload.(*cloudpb.CreateBindingRequest)
	if person.GetPrincipalType() != cloudpb.BindingPrincipalType_BINDING_PRINCIPAL_TYPE_USER || person.GetPrincipalId() != "u-ben" || person.GetRoleId() != "r-view" ||
		group.GetPrincipalType() != cloudpb.BindingPrincipalType_BINDING_PRINCIPAL_TYPE_GROUP || group.GetPrincipalId() != "https://issuer.example#ops" || group.GetRoleId() != "r-dev" {
		t.Fatalf("created bindings: %v %v", person, group)
	}
}

func TestAppAccessUnavailableAndEmptyDirectories(t *testing.T) {
	m := accessUpdate(appAccessPicker{}, accessDirectory{tab: accessPeople, err: errors.New("permission denied")})
	if !strings.Contains(m.View(), "permission denied") {
		t.Fatal(m.View())
	}
	m = accessKeys(m, tea.KeyDown, tea.KeySpace, tea.KeyTab)
	m = accessUpdate(m, accessDirectory{tab: accessGroups})
	if !strings.Contains(m.View(), "No groups to add") {
		t.Fatal(m.View())
	}
	m = accessKeys(m, tea.KeyDown, tea.KeySpace)
	for _, key := range []tea.KeyType{tea.KeyEsc, tea.KeyCtrlC, tea.KeyEnter} {
		result, cmd := m.Update(tea.KeyMsg{Type: key})
		final := result.(appAccessPicker)
		if cmd == nil || final.accepted != (key == tea.KeyEnter) || len(final.grants()) != 0 {
			t.Fatalf("key %v: accepted %t, grants %v", key, final.accepted, final.grants())
		}
	}
}

func TestAppAccessRequiresAnAvailableAppRole(t *testing.T) {
	for _, ids := range []map[string]string{nil, {"owner": "r-owner"}} {
		m := newAppAccessPicker(ids)
		m = accessUpdate(m, accessDirectory{tab: accessPeople, choices: []appAccessChoice{{id: "p", who: "p@example.test"}}})
		m = accessKeys(m, tea.KeySpace, tea.KeyShiftTab, tea.KeySpace, tea.KeyTab, tea.KeySpace)
		grants := m.grants()
		if len(grants) != len(ids) || (len(grants) > 0 && grants[0].role != "owner") {
			t.Fatalf("available roles %v, grants %v", ids, grants)
		}
	}
}

func TestAppAccessSearchByName(t *testing.T) {
	m := newAppAccessPicker(map[string]string{"viewer": "r-view"})
	m = accessUpdate(m, accessDirectory{tab: accessPeople, choices: []appAccessChoice{
		{id: "u-ana", who: "a@example.test", label: "Ana Díaz  a@example.test"},
		{id: "u-kim1", who: "first@example.test", label: "Jo Kim  first@example.test"},
		{id: "u-kim2", who: "second@example.test", label: "Jo Kim  second@example.test"},
	}})
	typeText := func(s string) { m = accessUpdate(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}) }
	m = accessKeys(m, tea.KeySpace) // Keep Ana selected while searching.
	typeText("/")
	typeText("jO")
	m = accessUpdate(m, tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}})
	typeText("kI")
	if view := m.View(); strings.Contains(view, "Ana Díaz") || !strings.Contains(view, "first@example.test") || !strings.Contains(view, "second@example.test") {
		t.Fatal(view)
	}
	m = accessKeys(m, tea.KeyDown, tea.KeyEnter)
	if m.accepted || m.search.Focused() {
		t.Fatal("Enter should return to the matching rows")
	}
	m = accessKeys(m, tea.KeySpace)
	typeText("/")
	typeText("x")
	if !strings.Contains(m.View(), "No matching people.") {
		t.Fatal(m.View())
	}
	m = accessKeys(m, tea.KeyEnter, tea.KeySpace)
	typeText("/")
	m = accessKeys(m, tea.KeyEsc)
	if !strings.Contains(m.View(), "[x] App viewer  Ana Díaz") {
		t.Fatal(m.View())
	}
	typeText("/")
	typeText("SECOND@")
	m = accessKeys(m, tea.KeyTab, tea.KeyShiftTab)
	if view := m.View(); strings.Contains(view, "first@example.test") || !strings.Contains(view, "[x] App viewer  Jo Kim  second@example.test") {
		t.Fatal(view)
	}
	m = accessKeys(m, tea.KeyEnter)
	grants := m.grants()
	if !m.accepted || len(grants) != 2 || grants[0].userID != "u-ana" || grants[1].userID != "u-kim2" || grants[1].role != "viewer" {
		t.Fatalf("accepted %t, grants %+v", m.accepted, grants)
	}
}
