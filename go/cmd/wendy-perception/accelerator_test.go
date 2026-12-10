package main

import (
	"context"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/inference"
)

func TestFirstPartyAcceleratorUsesTheAgentFallback(t *testing.T) {
	factory := inference.ManagedFactory{Root: t.TempDir(), Hardware: func() inference.Hardware { return inference.Hardware{} }}
	for _, requested := range []string{"auto", "cpu"} {
		plan, err := factory.PrepareAccelerator(context.Background(), data.CampaignInference{Backend: "yolo_onnx", Accelerator: requested})
		if err != nil || len(plan.Candidates) != 1 || plan.Candidates[0] != "cpu" || plan.TensorRT != nil {
			t.Fatalf("%s: %+v %v", requested, plan, err)
		}
	}
	for _, requested := range []string{"tensorrt", "unknown"} {
		if _, err := factory.PrepareAccelerator(context.Background(), data.CampaignInference{Backend: "yolo_onnx", Accelerator: requested}); err == nil {
			t.Fatalf("accepted unavailable %s", requested)
		}
	}
}
