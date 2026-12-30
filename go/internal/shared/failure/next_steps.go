package failure

import (
	"strings"
)

// NextStepsError attaches recovery steps to an error. Error() keeps the
// long-standing layout, the cause followed by each step on its own line
// indented two spaces, so every consumer of the message text is unchanged.
// JSON mode reads the steps through NextSteps and reports them separately.
type NextStepsError struct {
	Err   error
	Steps []string
	// text, when set, is the full message for an error that lays its steps
	// out in a way of its own; err's message is then the text without them.
	Text string
}

// WithNextSteps attaches steps to err. nil stays nil; no steps returns err.
func WithNextSteps(err error, steps ...string) error {
	if err == nil || len(steps) == 0 {
		return err
	}
	return &NextStepsError{Err: err, Steps: steps}
}

func (e *NextStepsError) Error() string {
	if e.Text != "" {
		return e.Text
	}
	return e.Err.Error() + "\n  " + strings.Join(e.Steps, "\n  ")
}

func (e *NextStepsError) Unwrap() error { return e.Err }

// NextSteps returns a copy of the steps attached to this error.
func (e *NextStepsError) NextSteps() []string { return append([]string(nil), e.Steps...) }

// MessageWithoutSteps is the message with the steps left out.
func (e *NextStepsError) MessageWithoutSteps() string { return e.Err.Error() }
