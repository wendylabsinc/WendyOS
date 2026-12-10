// Package twinaction defines the structured MCP response shared by the twin and its app proxy.
package twinaction

import "encoding/json"

const ErrorCodeHeader = "Wendy-Action-Error-Code"

// A successful call can return a domain receipt describing a blocked or unfinished task.
type Result struct {
	OK      bool            `json:"ok"`
	Payload json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }
