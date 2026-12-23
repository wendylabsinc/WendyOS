package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/gpudiscovery"
	"github.com/wendylabsinc/wendy/go/internal/agent/inference"
)

func acceleratorPlan(requested, dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	factory := inference.ManagedFactory{Root: "/opt/wendy/accelerator", Hardware: func() inference.Hardware {
		vendor, backends := gpudiscovery.Summary(gpudiscovery.Host())
		return inference.Hardware{GPUVendor: vendor, ComputeBackends: backends}
	}}
	plan, err := factory.PrepareAccelerator(ctx, data.CampaignInference{Backend: "yolo_onnx", Accelerator: requested})
	if err != nil {
		return err
	}
	if plan.TensorRT != nil {
		plan.TensorRT.EngineDir = filepath.Join(dir, "engines")
	}
	return json.NewEncoder(os.Stdout).Encode(plan)
}
