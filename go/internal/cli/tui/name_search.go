package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// NameSearch filters a live list by name. In shortcut-driven lists, / starts
// editing and Esc clears the search. Navigation and Enter belong to the list.
type NameSearch struct {
	editing bool
	query   string
}

func (s NameSearch) Editing() bool { return s.editing }

func (s NameSearch) Prompt() string {
	return "  Filter: " + s.query + "  (esc to clear)"
}

// HandleKey reports whether the search consumed the key. A type-to-filter
// picker accepts text immediately and lets Esc quit once the query is empty.
func (s *NameSearch) HandleKey(msg tea.KeyMsg, typeToFilter bool) bool {
	if !typeToFilter && !s.editing {
		if msg.Type != tea.KeyRunes || msg.Paste || msg.Alt || len(msg.Runes) == 0 || msg.Runes[0] != '/' {
			return false
		}
		s.editing = true
		// The terminal can deliver / and the first letters together.
		msg.Runes = msg.Runes[1:]
	}
	switch msg.Type {
	case tea.KeyEsc:
		if !s.editing && s.query == "" {
			return false
		}
		*s = NameSearch{}
	case tea.KeyBackspace:
		runes := []rune(s.query)
		if len(runes) > 0 {
			s.query = string(runes[:len(runes)-1])
		}
	case tea.KeySpace, tea.KeyRunes:
		text := StripControl(string(msg.Runes))
		if msg.Type == tea.KeySpace {
			text = " "
		}
		// Cap pasted text as well as individual keystrokes.
		runes := []rune(text)
		room := 64 - len([]rune(s.query))
		s.query += string(runes[:min(room, len(runes))])
	default:
		return false
	}
	return true
}

func FilterByName[T any](items []T, search NameSearch, name func(T) string) []T {
	if search.query == "" {
		return items
	}
	query := strings.ToLower(search.query)
	var matches []T
	for _, item := range items {
		if strings.Contains(strings.ToLower(name(item)), query) {
			matches = append(matches, item)
		}
	}
	return matches
}
