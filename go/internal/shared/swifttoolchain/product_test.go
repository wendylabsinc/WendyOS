package swifttoolchain

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestFindProductNonInteractive(t *testing.T) {
	prev := execCommandContext
	t.Cleanup(func() { execCommandContext = prev })
	for _, tc := range []struct {
		name     string
		active   bool
		manifest string
		want     string
	}{
		{"executable product", false, `{"products":[{"type":{"executable":null},"name":"Viewer"}],"targets":[{"type":"executable","name":"Target"}]}`, "Viewer"},
		{"native target", true, `{"products":[{"type":{"library":null},"name":"Lib"}],"targets":[{"type":"executable","name":"Tool"}]}`, "Tool"},
		{"multiple", false, `{"targets":[{"type":"executable","name":"A"},{"type":"executable","name":"B"}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
				want := "swiftly run +" + DefaultVersion + " swift package dump-package"
				if tc.active {
					want = "swift package dump-package"
				}
				if got := name + " " + strings.Join(args, " "); got != want {
					t.Fatalf("command %q, want %q", got, want)
				}
				return exec.CommandContext(ctx, "echo", tc.manifest)
			}
			got, err := FindProduct(t.Context(), t.TempDir(), "", tc.active)
			if tc.want == "" {
				var ambiguous *AmbiguousProductError
				if !errors.As(err, &ambiguous) || strings.Join(ambiguous.Candidates, ",") != "A,B" || strings.Contains(err.Error(), "--product") {
					t.Fatalf("expected ordered executable choices without CLI policy, got %v", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestFindProductSkipsManifestWhenCancelledOrOverridden(t *testing.T) {
	prev := execCommandContext
	t.Cleanup(func() { execCommandContext = prev })
	execCommandContext = func(context.Context, string, ...string) *exec.Cmd { t.Fatal("unexpected Swift command"); return nil }
	if got, err := FindProduct(t.Context(), "", "Explicit", false); got != "Explicit" || err != nil {
		t.Fatalf("got %q, %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := FindProduct(ctx, "", "", false); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
