package remotebuild

import (
	"errors"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"io"
	"strings"
	"testing"
)

// The result event ends the build. A client that waits for EOF instead hangs on
// a finished build the moment the server keeps the stream open past it — a
// trailing event a later agent version is free to add.
func TestConsumeBuildProgress_StopsAtResultWithoutWaitingForEOF(t *testing.T) {
	events := []*agentpbv2.BuildImageProgress{
		{Event: &agentpbv2.BuildImageProgress_LogLine{LogLine: "#1 [app 1/2] FROM python"}},
		{Event: &agentpbv2.BuildImageProgress_Result{
			Result: &agentpbv2.BuildImageResult{ImageDigest: "sha256:abc"},
		}},
	}
	i := 0
	recv := func() (*agentpbv2.BuildImageProgress, error) {
		if i >= len(events) {
			// Never EOF: a stream held open past the result is exactly the case
			// a client that only stops on EOF would block on forever.
			t.Fatal("consumed past the result event; the build had already finished")
		}
		e := events[i]
		i++
		return e, nil
	}

	var out strings.Builder
	result, err := consumeBuildProgress(recv, &out)
	if err != nil {
		t.Fatalf("consumeBuildProgress: %v", err)
	}
	if result == nil || result.GetImageDigest() != "sha256:abc" {
		t.Fatalf("result = %#v, want terminal build result", result)
	}
	if !strings.Contains(out.String(), "[app 1/2] FROM python") {
		t.Fatalf("log lines must still be forwarded, got %q", out.String())
	}
}

func TestConsumeBuildProgress_RejectsEOFWithoutResult(t *testing.T) {
	recv := func() (*agentpbv2.BuildImageProgress, error) { return nil, io.EOF }
	result, err := consumeBuildProgress(recv, io.Discard)
	if !errors.Is(err, io.ErrUnexpectedEOF) || result != nil {
		t.Fatalf("result = %#v, error = %v, want unexpected EOF", result, err)
	}
}
