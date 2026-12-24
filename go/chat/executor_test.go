package chat

import (
	"context"
	"sync/atomic"
)

type uiProviderFunc func(context.Context, []Message, []Tool, func(string)) (Message, error)

func (f uiProviderFunc) Stream(ctx context.Context, messages []Message, tools []Tool, emit func(string)) (Message, error) {
	return f(ctx, messages, tools, emit)
}

type uiExecutor struct {
	tools    []Tool
	executed atomic.Int32
}

func (e *uiExecutor) ListTools(context.Context) ([]Tool, error) { return e.tools, nil }

func (e *uiExecutor) Execute(context.Context, ToolCall) (string, error) {
	e.executed.Add(1)
	return "tool completed", nil
}
