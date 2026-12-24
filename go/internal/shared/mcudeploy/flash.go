package mcudeploy

import (
	"context"
	"errors"
	"fmt"
	"github.com/wendylabsinc/wendy/go/osimage"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"io"
	"os"
)

const (
	mcuChunkSize    = 1 << 20
	mcuLogTailLines = 20
)

func mcuSpec(appID, layout, loaderPath, sketchPath string) (*agentpbv2.ArduinoSketchSpec, error) {
	loader, err := mcuImage(loaderPath)
	if err != nil {
		return nil, err
	}
	sketch, err := mcuImage(sketchPath)
	if err != nil {
		return nil, err
	}
	return &agentpbv2.ArduinoSketchSpec{Layout: layout, Loader: loader, Sketch: sketch, AppId: appID}, nil
}

func mcuImage(path string) (*agentpbv2.ArduinoImage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("microcontroller image: %w", err)
	}
	sum, err := osimage.SHA256File(path)
	if err != nil {
		return nil, fmt.Errorf("hashing %s: %w", path, err)
	}
	return &agentpbv2.ArduinoImage{Size: uint64(info.Size()), Sha256: sum}, nil
}

// flashMCU streams the spec, then the loader and sketch bytes back to back,
// and returns the agent's result. On failure it prints the helper's last lines.
func flashMCU(ctx context.Context, client agentpbv2.WendyArduinoMcuServiceClient, spec *agentpbv2.ArduinoSketchSpec, loaderPath, sketchPath string, out io.Writer) (*agentpbv2.FlashSketchResponse_Completed, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := client.FlashSketch(ctx)
	if err != nil {
		return nil, fmt.Errorf("starting the microcontroller flash: %w", err)
	}
	if err := stream.Send(&agentpbv2.FlashSketchRequest{RequestType: &agentpbv2.FlashSketchRequest_Spec{Spec: spec}}); err != nil {
		return nil, fmt.Errorf("sending the microcontroller flash spec: %w", err)
	}
	if err := sendMCUChunks(stream, loaderPath, sketchPath); err != nil {
		return nil, err
	}
	if err := stream.CloseSend(); err != nil {
		return nil, fmt.Errorf("closing the microcontroller upload: %w", err)
	}

	var tail []string
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("microcontroller flash ended without a result")
		}
		if err != nil {
			return nil, fmt.Errorf("microcontroller flash: %w", err)
		}
		switch r := resp.GetResponseType().(type) {
		case *agentpbv2.FlashSketchResponse_Progress_:
			if line := r.Progress.GetLogLine(); line != "" {
				tail = append(tail, line)
				if len(tail) > mcuLogTailLines {
					tail = tail[1:]
				}
			}
		case *agentpbv2.FlashSketchResponse_Failed_:
			for _, line := range tail {
				fmt.Fprintln(out, "  "+line)
			}
			return nil, fmt.Errorf("flashing the microcontroller: %s", r.Failed.GetErrorMessage())
		case *agentpbv2.FlashSketchResponse_Completed_:
			return r.Completed, nil
		}
	}
}

func sendMCUChunks(stream agentpbv2.WendyArduinoMcuService_FlashSketchClient, paths ...string) error {
	var readers []io.Reader
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return fmt.Errorf("opening %s: %w", p, err)
		}
		defer f.Close()
		readers = append(readers, f)
	}
	r := io.MultiReader(readers...)
	for {
		// A fresh buffer per chunk: gRPC may read a sent message after Send returns.
		buf := make([]byte, mcuChunkSize)
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if serr := stream.Send(&agentpbv2.FlashSketchRequest{RequestType: &agentpbv2.FlashSketchRequest_Chunk_{
				Chunk: &agentpbv2.FlashSketchRequest_Chunk{Data: buf[:n]}}}); serr != nil {
				// The agent closed early; its reason arrives on Recv.
				return nil
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading the microcontroller images: %w", err)
		}
	}
}
