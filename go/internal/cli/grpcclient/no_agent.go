package grpcclient

import (
	"errors"
	"fmt"
)

// ErrNoAgent marks a target that was found but has no WendyOS agent to connect
// to, such as a Wendy Lite board. Trying again cannot change that.
var ErrNoAgent = errors.New("device has no WendyOS agent")

type noAgentError struct{ msg string }

func (e noAgentError) Error() string      { return e.msg }
func (noAgentError) Is(target error) bool { return target == ErrNoAgent }

// NoAgentError is an error with this message that matches ErrNoAgent.
func NoAgentError(format string, a ...any) error {
	return noAgentError{fmt.Sprintf(format, a...)}
}
