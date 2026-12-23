//go:build darwin || linux || windows

// Package liteinstall drives a source build and physical Wendy Lite install
// for hosts that present one configuration question at a time.
package liteinstall

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"

	preflight "github.com/wendylabsinc/wendy/go/installer/lite"
	"github.com/wendylabsinc/wendy/go/internal/shared/espflash"
	"github.com/wendylabsinc/wendy/go/internal/shared/espidftoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/litefirmware"
	"github.com/wendylabsinc/wendy/go/litebuild"
)

// Question is a snapshot of the next choice. Options are display strings,
// returned verbatim as answers. Empty Options requests text. An empty Name
// means the configuration is complete and Title summarizes the build.
type Question struct {
	Name, Title, Default string
	Options, Warnings    []string
	Version              string
}

// Next evaluates answers against the actual firmware configuration. Pass
// Version from the first call into every subsequent call, including Install.
// No build lock is held while the user is thinking.
func Next(ctx context.Context, version string, answers map[string]string) (*Question, error) {
	dir, src, release, err := open(ctx, version)
	if err != nil {
		return nil, err
	}
	defer release()
	model, err := litebuild.LoadFile(litebuild.MasterConfPath(dir))
	if err != nil {
		return nil, err
	}
	q, _, err := configure(model, src.Commit, answers)
	return q, err
}

func open(ctx context.Context, version string) (string, litebuild.Source, func(), error) {
	if err := litebuild.CheckGit(); err != nil {
		return "", litebuild.Source{}, nil, err
	}
	root, err := litefirmware.CacheRoot()
	if err != nil {
		return "", litebuild.Source{}, nil, err
	}
	return litefirmware.OpenFolder(ctx, root, nil, nil, espidftoolchain.WendyLiteGitURL, false, version)
}

type configuration struct {
	result *litebuild.Result
	plan   litefirmware.Plan
	chip   espflash.Chip
}

// Replay the answers through the same questions as an interactive host.
// This prevents stale or fabricated answers from overriding hidden attributes.
func configure(model *litebuild.Model, version string, answers map[string]string) (*Question, *configuration, error) {
	c, err := litebuild.NewConfigurator(model, nil)
	if err != nil {
		return nil, nil, err
	}
	p := &prompts{remaining: maps.Clone(answers), q: Question{Version: version}}
	result, err := c.Run(p)
	if err != nil && !errors.Is(err, errQuestion) {
		return nil, nil, err
	}
	if len(p.remaining) != 0 {
		return nil, nil, errors.New("the build options changed. Restart configuration")
	}
	if errors.Is(err, errQuestion) {
		return &p.q, nil, nil
	}
	plan, err := litefirmware.Steps(model, result)
	if err != nil {
		return nil, nil, err
	}
	if err := preflight.CheckCompanionHost(runtime.GOOS, plan.CompanionIDF); err != nil {
		return nil, nil, err
	}
	chip, err := espflash.ChipForTarget(plan.Chip)
	if err != nil {
		return nil, nil, err
	}
	p.q.Title = fmt.Sprintf("%s · ESP-IDF %s", espflash.ChipName(chip), plan.EIMVersion)
	if board := answers["board"]; board != "" {
		p.q.Title = board + " · " + p.q.Title
	}
	if plan.CompanionIDF != "" {
		p.q.Title += " · ESP-Hosted companion " + plan.CompanionIDF
	}
	return &p.q, &configuration{result, plan, chip}, nil
}

type prompts struct {
	remaining map[string]string
	q         Question
}

var errQuestion = errors.New("awaiting an answer")

func (p *prompts) answer(q litebuild.Question, choices []string) (string, error) {
	name := q.Attr.Name
	if value, ok := p.remaining[name]; ok {
		delete(p.remaining, name)
		return value, nil
	}
	p.q.Name, p.q.Title, p.q.Options = name, q.Attr.Title(), choices
	if i := slices.Index(q.Options, q.Default); i >= 0 {
		p.q.Default = choices[i]
	} else {
		p.q.Default = q.Attr.Key(q.Default)
	}
	return "", errQuestion
}

func (p *prompts) Select(q litebuild.Question) (int, error) {
	choices := make([]string, len(q.Options))
	for i, v := range q.Options {
		choices[i] = q.Attr.Label(v)
	}
	// Do not rely on display labels being unique.
	seen := map[string]bool{}
	for _, label := range choices {
		if seen[label] || label == "" {
			for i, v := range q.Options {
				choices[i] = q.Attr.Key(v)
			}
			break
		}
		seen[label] = true
	}
	value, err := p.answer(q, choices)
	if err != nil {
		return 0, err
	}
	i := slices.Index(choices, value)
	if i < 0 {
		return 0, fmt.Errorf("invalid answer for %s", q.Attr.Title())
	}
	return i, nil
}

func (p *prompts) Confirm(q litebuild.Question) (bool, error) {
	i, err := p.Select(q)
	if err != nil {
		return false, err
	}
	return q.Options[i].(bool), nil
}

func (p *prompts) Text(q litebuild.Question, validate func(string) error) (string, error) {
	value, err := p.answer(q, nil)
	if err != nil {
		return "", err
	}
	return value, validate(value)
}
func (p *prompts) Info(*litebuild.Attribute, any, string) {}
func (p *prompts) Warn(w litebuild.Warning)               { p.q.Warnings = append(p.q.Warnings, w.Message) }
