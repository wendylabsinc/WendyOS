package chat

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

func LooksLikeStandaloneCredential(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) <= 20 || !strings.HasPrefix(value, "sk-") {
		return false
	}
	for _, r := range value[3:] {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
func Sanitize(s string) string {
	s = ansi.Strip(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\t", "    ")
	return strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}
func SingleLine(s string) string {
	return strings.Join(strings.Fields(Sanitize(s)), " ")
}
