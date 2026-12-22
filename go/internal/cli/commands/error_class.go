package commands

import (
	"errors"
	"fmt"
	"os/exec"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/deviceconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectready"
)

var (
	errBuildFailed           = imagebuild.ErrBuildFailed
	errBuilderUnavailable    = buildpreflight.ErrBuilderUnavailable
	errDiskSpaceLow          = errors.New("not enough disk space")
	errBuildxMissing         = buildpreflight.ErrBuildxMissing
	errNoDevice              = errors.New("no device")
	errDeviceOffline         = errors.New("device offline")
	errDeviceUnreachable     = deviceconnect.ErrDeviceUnreachable
	errDeviceAmbiguous       = errors.New("device selection ambiguous")
	errProjectTargetMismatch = errors.New("project/target mismatch")
	errConfigInvalid         = errors.New("invalid configuration")
	errRegistryAuth          = imagebuild.ErrRegistryAuth
	errTransferFailed        = imagebuild.ErrTransferFailed
	errContainerStartFailed  = errors.New("container start failed")
	errReadinessTimeout      = projectready.ErrReadinessTimeout
	errAppCrashed            = projectready.ErrAppCrashed
	errTerminated            = errors.New("run terminated")
)

// classifiedCommandError adds a category without changing the message or
// hiding the cause from errors.Is, errors.As, and gRPC status extraction.
type classifiedCommandError struct {
	category error
	cause    error
}

func (e *classifiedCommandError) Error() string        { return e.cause.Error() }
func (e *classifiedCommandError) Unwrap() error        { return e.cause }
func (e *classifiedCommandError) Is(target error) bool { return target == e.category }

func classifyCommandError(category, cause error) error {
	if cause == nil {
		return nil
	}
	return &classifiedCommandError{category: category, cause: cause}
}

func commandErrorf(category error, format string, args ...any) error {
	return classifyCommandError(category, fmt.Errorf(format, args...))
}

// ErrorClass returns a fixed telemetry category for a known command failure,
// or "" when the caller should classify its underlying transport/OS error.
// Never return error messages, command output, paths, or other user input.
// Categories apply to all commands that share these operations, including
// run, watch, build, and device commands.
func ErrorClass(err error) string {
	if err == nil {
		return ""
	}
	var missing *errCloudDeviceNotFound
	var certErr cloudCertError
	// Termination takes priority over the interrupted operation.
	if errors.Is(err, errTerminated) {
		return "terminated"
	}
	if class := deviceconnect.ConnectionErrorClass(err); class != "" {
		return class
	}
	switch {
	case errors.As(err, &certErr):
		return "auth_certificate_failed"
	case errors.Is(err, errSimulatorUnavailable):
		return "simulator_unavailable"
	case errors.Is(err, errDeviceOffline):
		return "device_offline"
	case errors.Is(err, errDeviceAmbiguous):
		return "device_ambiguous"
	case errors.Is(err, errNoDevice), errors.Is(err, errNoCloudDevicesEnrolled), errors.As(err, &missing):
		return "no_device"
	case errors.Is(err, errProjectTargetMismatch):
		return "project_target_mismatch"
	case errors.Is(err, errRegistryAuth):
		return "registry_auth"
	case imagebuild.IsRegistryUnavailable(err):
		return "registry_unavailable"
	// Refused before a build for lack of space: the same class as the OS
	// error the build would otherwise have ended with. Ahead of
	// builder_unavailable because a pre-build refusal can name both, and
	// disk_full is how callers know nothing was deployed.
	case errors.Is(err, errDiskSpaceLow):
		return "disk_full"
	case errors.Is(err, errBuilderUnavailable):
		return "builder_unavailable"
	// A missing executable during a build is a missing tool, not a failed
	// compilation. exec.ErrNotFound survives the build failure wrapper.
	case errors.Is(err, exec.ErrNotFound):
		return "tool_not_found"
	case errors.Is(err, errConfigInvalid):
		return "config_invalid"
	case errors.Is(err, errBuildFailed), isImageBuildFailure(err):
		return "build_failed"
	case errors.Is(err, errTransferFailed):
		return "transfer_failed"
	case errors.Is(err, errContainerStartFailed):
		return "container_start_failed"
	case errors.Is(err, errReadinessTimeout):
		return "readiness_timeout"
	case errors.Is(err, errAppCrashed):
		return "app_crashed"
	default:
		return ""
	}
}
