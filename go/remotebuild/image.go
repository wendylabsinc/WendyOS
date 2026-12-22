package remotebuild

import (
	"context"
	"errors"
	"fmt"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"io"
)

// Image drives one BuildImage stream, forwarding the build host's
// plain-mode output into the supplied writer. A nil writer discards logs.
func Image(ctx context.Context, builder agentpbv2.WendyBuildServiceClient, spec *agentpbv2.BuildSpec, out io.Writer) (*agentpbv2.BuildImageResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if out == nil {
		out = io.Discard
	}
	stream, err := builder.BuildImage(ctx)
	if err != nil {
		return nil, err
	}
	if err := stream.Send(&agentpbv2.BuildImageRequest{Spec: spec}); err != nil {
		return nil, err
	}
	if err := stream.CloseSend(); err != nil {
		return nil, err
	}
	return consumeBuildProgress(stream.Recv, out)
}

// consumeBuildProgress forwards build log lines until the stream ends.
//
// Split from Image so the termination rule can be tested without a
// gRPC connection: it is the part with a way to go wrong.
func consumeBuildProgress(recv func() (*agentpbv2.BuildImageProgress, error), out io.Writer) (*agentpbv2.BuildImageResult, error) {
	for {
		msg, err := recv()
		if err == io.EOF {
			return nil, fmt.Errorf("build host closed the stream before reporting a build result: %w", io.ErrUnexpectedEOF)
		}
		if err != nil {
			return nil, err
		}
		if line := msg.GetLogLine(); line != "" {
			fmt.Fprintln(out, line)
		}
		// The result event is terminal by definition. Today the agent returns
		// right after sending it, so EOF follows immediately — but a client that
		// stops only on EOF is one trailing event away from waiting forever on a
		// build that has already finished.
		if result := msg.GetResult(); result != nil {
			return result, nil
		}
	}
}

// StartAfterDelivery runs start only after confirming a receipt for this target.
func StartAfterDelivery(result *agentpbv2.BuildImageResult, assetID string, start func() error) error {
	if err := CheckDelivery(result, assetID); err != nil {
		return err
	}
	return start()
}

// CheckDelivery requires the build host to confirm delivery to this
// target before a caller can launch an image by its mutable tag.
func CheckDelivery(result *agentpbv2.BuildImageResult, assetID string) error {
	for _, delivery := range result.GetDeliveries() {
		if delivery.GetAssetUuid() != assetID {
			continue
		}
		if delivery.GetDelivered() {
			return nil
		}
		reason := delivery.GetError()
		if reason == "" {
			reason = "delivery failed (no reason reported)"
		}
		return errors.New(reason)
	}
	return fmt.Errorf("build host returned no delivery result for asset %s", assetID)
}
