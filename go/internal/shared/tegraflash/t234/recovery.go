//go:build darwin || linux || windows

package t234

import (
	"context"
	"fmt"
	"io"

	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/flashpack"
)

// PrepareRecovery reads the per-run layout and pins the flashing gadget to
// the approved port and board. The host supplies RunHelper before calling
// Recover and keeps the handoff directory private for the whole operation.
func PrepareRecovery(fp *flashpack.Flashpack, layout, workspace, handoff, port string, out io.Writer, detail func(string)) (*Stage2, error) {
	if port == "" {
		return nil, fmt.Errorf("a physical USB path is required")
	}
	plan, err := LoadXMLPlan(layout, workspace, fp.Manifest.RootfsDevice)
	if err != nil {
		return nil, err
	}
	t := fp.Manifest.Target
	return &Stage2{
		FlashPackagePath: fp.FlashPackageImage(), LayoutPath: layout, ImagesDir: workspace, Plan: plan,
		PortPath: port, StrictPort: true, StatusPath: fp.Manifest.Layout.FlashPackageStatus, LogsPath: fp.Manifest.Layout.FlashPackageLogs,
		ExpectedIdentity: IdentityExpectation{ModuleID: t.ModuleID, ModuleSKU: t.ModuleSKU, CarrierID: t.CarrierID, CarrierSKU: t.CarrierSKU},
		Out:              out, Detail: detail, TempDir: handoff,
	}, nil
}

// Recover starts the destructive handoff after recovery boot. Completion
// requires a successful final report from the same board.
func (s *Stage2) Recover(ctx context.Context) error {
	if s.RunHelper == nil || !s.StrictPort || s.PortPath == "" {
		return fmt.Errorf("missing recovery host or USB path")
	}
	if err := s.SendFlashPackage(ctx); err != nil {
		return fmt.Errorf("recovery handoff failed: %w. The flashing gadget must return on the confirmed USB path. Check the cable and USB port before retrying", err)
	}
	if err := s.WriteRootfsDevice(ctx); err != nil {
		return err
	}
	status, err := s.AwaitFinalStatus(ctx)
	if err != nil {
		return err
	}
	if status == nil || !status.Success {
		return fmt.Errorf("device did not report a successful final recovery status")
	}
	return nil
}
