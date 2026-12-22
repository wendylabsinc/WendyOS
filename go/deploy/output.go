package deploy

import (
	"errors"
	"io"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Output consumes a StartContainer, AttachContainer or RunContainer stream.
// Callbacks run synchronously. Started is called at most once, before reading
// any further output. In detached mode ownership returns at that point so the
// caller can drain output during readiness checks or cancel the stream.
type Output struct {
	Detached       bool
	Started        func(*pb.RunContainerLayersResponse_Started)
	Stdout, Stderr func([]byte)
}

// OutputState distinguishes an unsupported attach RPC (no response) from a
// broken live stream. Received alone does not confirm a successful start.
type OutputState struct {
	Received bool
	Started  bool
}

// Read returns the observed state even on failure. EOF is a clean end of
// output. Callers requiring a start receipt must check Started. The caller
// controls cancellation through the original RPC context.
func (o Output) Read(stream StartStream) (state OutputState, err error) {
	if stream == nil {
		return state, errors.New("missing container output stream")
	}
	for {
		response, err := stream.Recv()
		if err == io.EOF {
			return state, nil
		}
		if err != nil {
			return state, err
		}
		state.Received = true
		if start := response.GetStarted(); start != nil {
			if !state.Started {
				state.Started = true
				if o.Started != nil {
					o.Started(start)
				}
				if o.Detached {
					return state, nil
				}
			}
			continue
		}
		if out := response.GetStdoutOutput(); out != nil && o.Stdout != nil {
			o.Stdout(out.GetData())
		}
		if out := response.GetStderrOutput(); out != nil && o.Stderr != nil {
			o.Stderr(out.GetData())
		}
	}
}
