package projectrun

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectactivate"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectlayers"
	"github.com/wendylabsinc/wendy/go/internal/shared/remotehost"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (op *operation) deliver(ctx context.Context) (*deploy.Receipt, error) {
	if op.BuildHost != "" {
		if err := buildpreflight.CheckDeviceSpace(op.version); err != nil {
			return nil, err
		}
		image, err := remotehost.Build(ctx, op.target, op.req, op.remoteOptions(op.platform, op.args))
		if err != nil {
			return nil, err
		}
		return op.create(ctx, image, nil)
	}
	b := op.builder
	key := projectcheck.DeviceFingerprintKey(op.version)
	var hash string
	var receipt *deploy.Receipt
	var layers projectlayers.Result
	delivery := deploy.Delivery{
		RegistryOnly: strings.EqualFold(op.version.GetOs(), "darwin"), CreateOnly: !op.req.Start,
		Reuse: func(ctx context.Context) (bool, error) {
			input, pinned, err := b.PinnedBuildInputHash(op.Dir, op.file, op.platform, imagebuild.ResolvedStagefileBackend(ctx), op.args, op.environment)
			if err != nil || !pinned {
				return false, ctx.Err()
			}
			hash, err = imagebuild.ComputeDeployDesiredHash(input, op.Config, nil, op.environment, op.restart)
			if err != nil {
				return false, ctx.Err()
			}
			var reused bool
			receipt, reused, err = projectactivate.TryReuse(ctx, op.target, op.Config, op.req, key, hash)
			return reused, err
		},
		Prepare: func(ctx context.Context, chunked bool) error {
			return buildpreflight.Prepare(ctx, op.builderName, op.version, chunked)
		},
		Chunks: func(ctx context.Context) (bool, error) {
			var err error
			layers, err = projectlayers.Deploy(ctx, op.target, op.Config, op.req, projectlayers.Options{
				Builder: b, Version: op.version, CWD: op.Dir, Platform: op.platform, Dockerfile: op.file, BuilderName: op.builderName,
				BuildArgs: op.args, DeployEnv: op.environment, RestartPolicy: op.restart,
			})
			if layers.Started && hash != "" {
				imagebuild.SaveDeployFingerprint(op.Config.AppID, key, imagebuild.DeployFingerprint{InputHash: hash, AppVersion: op.Config.Version, LayerDiffIDs: layers.DiffIDs})
			}
			if layers.Receipt.Status != "" {
				receipt = &layers.Receipt
			}
			return layers.Started, err
		},
		Fallback: func(ctx context.Context, cause error, _ time.Duration) error {
			if !canRetryRegistry(cause, op.target.IsCloudV2, layers.RunRequested, b.RegistryPushWouldUseDocker(op.builderName)) || buildpreflight.ShouldUseBuildkit(exec.LookPath) {
				return cause
			}
			return ctx.Err()
		},
		Registry: func(ctx context.Context) error {
			var err error
			receipt, err = op.registry(ctx, layers.Hint)
			return err
		},
	}
	err := delivery.Deliver(ctx)
	return receipt, err
}

// A transport failure after RunContainer was sent is ambiguous. Only an
// explicit refusal of that RPC permits a second delivery attempt.
func canRetryRegistry(err error, cloud, requested, docker bool) bool {
	var failure *imagebuild.ImageBuildFailedError
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &failure) ||
		errors.Is(err, buildpreflight.ErrDiskSpaceLow) || errors.Is(err, imagebuild.ErrBuildFailed) || docker && errors.Is(err, buildpreflight.ErrBuildxMissing) {
		return false
	}
	return !cloud && !requested || status.Code(err) == codes.Unimplemented
}

func (op *operation) registry(ctx context.Context, hint *imagebuild.OCIReuseHint) (*deploy.Receipt, error) {
	b := op.builder
	if err := b.RequireRegistryAuth(ctx, op.target); err != nil {
		return nil, err
	}
	osName := op.version.GetOs()
	port := remotehost.RegistryPort(osName)
	repo := strings.ToLower(op.Config.AppID)
	pushed := false
	if hint != nil {
		_, direct, err := b.DirectStagefileLLBPlan(ctx, op.Dir, op.file, imagebuild.ImageBuilderDocker)
		if err != nil {
			return nil, err
		}
		if direct || b.RegistryPushWouldUseDocker(op.builderName) {
			pushed = b.TryPushExistingOCILayout(ctx, op.target, port, hint, repo) == nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !pushed {
		if err := b.BuildAndPushImageForAgent(ctx, op.target, port, osName, op.builderName, op.Dir, repo, op.platform, op.file, op.args, repo, op.req.Progress, op.req.Progress); err != nil {
			return nil, fmt.Errorf("building and pushing image: %w", err)
		}
	}
	return op.create(ctx, fmt.Sprintf("localhost:%d/%s:latest", port, repo), nil)
}
