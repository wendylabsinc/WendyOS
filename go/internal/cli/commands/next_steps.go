package commands

import (
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

// withNextStepsText is withNextSteps for a message whose steps are already
// laid out in a form of its own: text is the full message a person sees,
// and err the same message without the steps.
func withNextStepsText(err error, text string, steps ...string) error {
	if err == nil || len(steps) == 0 {
		return err
	}
	return &failure.NextStepsError{Err: err, Steps: steps, Text: text}
}

// NextSteps collects the recovery steps attached anywhere in err's chain,
// outermost first, following both branches of errors.Join. Any error type
// with a NextSteps() []string method contributes.
func NextSteps(err error) []string {
	var steps []string
	_, operatorSteps := sessionbroker.OperatorRecovery(err)
	steps = append(steps, operatorSteps...)
	steps = append(steps, ResetCleanupRecovery(err)...)
	walkErrorChain(err, func(e error) {
		if e == errBuildxMissing {
			steps = append(steps, buildxInstallSteps()...)
		}
		if carrier, ok := e.(interface{ NextSteps() []string }); ok {
			steps = append(steps, carrier.NextSteps()...)
		}
	})
	return steps
}

// StripNextSteps removes, from text that shows err, the steps of the errors
// in err's chain that lay their steps out in a form of their own (those with
// a MessageWithoutSteps method): each one's full message is replaced by its
// message without the steps. Steps in the standard layout, a line
// "\n  step", are left for the caller to cut, since text may have been
// reworded around them.
func StripNextSteps(text string, err error) string {
	walkErrorChain(err, func(e error) {
		if custom, ok := e.(interface{ MessageWithoutSteps() string }); ok {
			text = strings.Replace(text, e.Error(), custom.MessageWithoutSteps(), 1)
		}
	})
	return text
}

// messageWithoutNextSteps is err's message with the steps attached anywhere in
// its chain left out, for a summary line that leaves the steps to the error
// printed after it.
func messageWithoutNextSteps(err error) string {
	text := StripNextSteps(err.Error(), err)
	for _, step := range NextSteps(err) {
		text = strings.Replace(text, "\n  "+step, "", 1)
	}
	return text
}

// walkErrorChain calls visit on err and every error it wraps, outermost
// first, following both branches of errors.Join.
func walkErrorChain(err error, visit func(error)) {
	if err == nil {
		return
	}
	visit(err)
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, inner := range wrapped.Unwrap() {
			walkErrorChain(inner, visit)
		}
	case interface{ Unwrap() error }:
		walkErrorChain(wrapped.Unwrap(), visit)
	}
}

func withNextSteps(err error, steps ...string) error { return failure.WithNextSteps(err, steps...) }
