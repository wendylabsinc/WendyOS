package tui

import (
	"context"
	"errors"
	"io"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestProgressQuitJoinsBlockedWriter(t *testing.T) {
	p := NewProgressProgram(NewProgress("Writing"), tea.WithInput(nil), tea.WithOutput(io.Discard))
	stopped := make(chan struct{})
	workErr, uiErr := RunProgressWork(t.Context(), p, func(ctx context.Context, send func(ProgressUpdateMsg)) error {
		defer close(stopped)
		send(ProgressUpdateMsg{Written: 1})
		p.Send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
		<-ctx.Done()
		return ctx.Err()
	})
	select {
	case <-stopped:
	default:
		t.Fatal("progress returned the borrowed stream before the writer stopped")
	}
	if uiErr != nil || !errors.Is(workErr, context.Canceled) {
		t.Fatalf("quit returned %v, %v", workErr, uiErr)
	}
}
