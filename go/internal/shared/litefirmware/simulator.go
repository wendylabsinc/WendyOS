package litefirmware

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/litebuild"
)

// simulatorGiven returns the configurator values of a simulator profile:
// the values of the profile in the simulator section of the master
// configuration m of Wendy Lite src, which explains them. The rules give the
// other values; a question left is an error (simulatorPrompter).
func simulatorGiven(m *litebuild.Model, src litebuild.Source, profile string) (map[string]any, error) {
	values, ok := m.Simulators[profile]
	if !ok {
		return nil, simulatorIncompatible(src, profile, fmt.Errorf(
			"%s has no %s profile %q: update Wendy or choose another Wendy Lite version",
			litebuild.MasterConfFile, litebuild.SimulatorSection, profile))
	}
	return maps.Clone(values), nil
}

// CheckSimulatorChip checks the chip of a simulator build, before the
// build: esp-emu emulates only vm.LiteChip.
func CheckSimulatorChip(src litebuild.Source, profile, chip string) error {
	if chip != vm.LiteChip {
		return simulatorIncompatible(src, profile, fmt.Errorf(
			"the profile gives chip %s, but the simulator emulates an %s", chip, vm.LiteChip))
	}
	return nil
}

// simulatorIncompatible is the error of a Wendy Lite version that cannot
// be built with the values of a simulator profile.
func simulatorIncompatible(src litebuild.Source, profile string, err error) error {
	return fmt.Errorf("Wendy Lite %s cannot be built for the %s simulator: %w", src, profile, err)
}

// simulatorPrompter answers no question, even in a terminal: the values
// of a simulator profile must leave none. A question means that the Wendy
// Lite version has an attribute missing from the selected profile.
type simulatorPrompter struct {
	Reporter
	src     litebuild.Source
	profile string
}

func (p *simulatorPrompter) Select(q litebuild.Question) (int, error) {
	return 0, p.question(q)
}

func (p *simulatorPrompter) Confirm(q litebuild.Question) (bool, error) {
	return false, p.question(q)
}

func (p *simulatorPrompter) Text(q litebuild.Question, _ func(string) error) (string, error) {
	return "", p.question(q)
}

func (p *simulatorPrompter) question(q litebuild.Question) error {
	return fmt.Errorf("Wendy Lite %s asks for %q (%s), which the %s simulator does not set: update Wendy or choose another Wendy Lite version",
		p.src, q.Attr.Title(), q.Attr.Name, p.profile)
}

// Reporter displays the values selected automatically by a simulator profile.
type Reporter interface {
	Info(*litebuild.Attribute, any, string)
	Warn(litebuild.Warning)
}

// ConfigureSimulator resolves all profile inputs without prompting or reading
// saved physical-device answers.
func ConfigureSimulator(m *litebuild.Model, src litebuild.Source, profile string, reporter Reporter) (*litebuild.Result, error) {
	c, err := litebuild.NewConfigurator(m, nil)
	if err != nil {
		return nil, err
	}
	c.Given, err = simulatorGiven(m, src, profile)
	if err != nil {
		return nil, err
	}
	if reporter == nil {
		reporter = quietReporter{}
	}
	result, err := c.Run(&simulatorPrompter{Reporter: reporter, src: src, profile: profile})
	var givenErr *litebuild.GivenError
	if errors.As(err, &givenErr) {
		return nil, simulatorIncompatible(src, profile, err)
	}
	return result, err
}

type quietReporter struct{}

func (quietReporter) Info(*litebuild.Attribute, any, string) {}
func (quietReporter) Warn(litebuild.Warning)                 {}

// BuildSimulator compiles the simulator profile from the locked checkout.
// It neither asks for board settings nor persists the profile as user answers.
func BuildSimulator(ctx context.Context, dir string, model *litebuild.Model, src litebuild.Source, profile string, reporter Reporter, options CompileOptions) (*Image, error) {
	result, err := ConfigureSimulator(model, src, profile, reporter)
	if err != nil {
		return nil, err
	}
	plan, err := Steps(model, result)
	if err != nil {
		return nil, err
	}
	if err := CheckSimulatorChip(src, profile, plan.Chip); err != nil {
		return nil, err
	}
	if err := WriteConfig(dir, model, result); err != nil {
		return nil, err
	}
	return plan.Compile(ctx, dir, model.BuildProfile(result.Inputs), options)
}
