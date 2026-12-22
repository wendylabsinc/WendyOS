package tui

import "github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"

// StripControl removes control and formatting characters from terminal text.
func StripControl(s string) string { return terminaloutput.StripControl(s) }
