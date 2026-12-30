package services

import (
	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/wendylabsinc/wendy/go/internal/agent/oshealth"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type OSUpdateService struct {
	agentpbv2.UnimplementedWendyOSUpdateServiceServer
	logger        *zap.Logger
	isWendyOSHost func() bool
	stateDir      string
	installer     *AgentInstaller
	selectUpdater func(requested, artifactURL string) (osUpdater, error)
	driverStager  DriverSlotStager
}

func NewOSUpdateService(logger *zap.Logger, installer *AgentInstaller) *OSUpdateService {
	return &OSUpdateService{
		logger:        logger,
		isWendyOSHost: defaultIsWendyOSHost,
		stateDir:      oshealth.DefaultStateDir,
		installer:     installer,
		selectUpdater: func(requested, artifactURL string) (osUpdater, error) {
			return selectUpdater(logger, requested, artifactURL)
		},
	}
}

// SetDriverStager makes UpdateOS stage driver add-ons for the slot it writes.
func (s *OSUpdateService) SetDriverStager(d DriverSlotStager) { s.driverStager = d }

func (s *OSUpdateService) UpdateOS(req *agentpbv2.UpdateOSRequest, stream grpc.ServerStreamingServer[agentpbv2.UpdateOSResponse]) error {
	s.logger.Info("UpdateOS started",
		zap.String("artifact_url", req.GetArtifactUrl()), zap.String("updater", req.GetUpdaterBackend()))

	verifying := func() {
		_ = stream.Send(&agentpbv2.UpdateOSResponse{ResponseType: &agentpbv2.UpdateOSResponse_Progress_{
			Progress: &agentpbv2.UpdateOSResponse_Progress{Phase: "Verifying the agent update"},
		}})
	}
	if msg := osUpdateTrialGate(stream.Context(), verifying); msg != "" {
		return sendOSUpdateFailureV2(stream, msg)
	}

	if !s.installer.TryLock() {
		s.logger.Warn("UpdateOS rejected: another update is already in progress")
		return sendOSUpdateFailureV2(stream, updateInProgressMessage)
	}
	defer s.installer.Unlock()
	defer holdSupervisorWake()()

	if !s.isWendyOSHost() {
		s.logger.Warn("UpdateOS rejected: host is not a WendyOS OTA target", zap.String("artifact_url", req.GetArtifactUrl()))
		return sendOSUpdateFailureV2(stream, osUpdateUnsupportedForHostMessage)
	}

	if osUpdateStagedThisBoot(s.stateDir) {
		s.logger.Warn("UpdateOS rejected: an installed OS update is waiting for a reboot")
		return sendOSUpdateFailureV2(stream, osUpdateAwaitingRebootMessage)
	}

	// Stop the auto-updater so it can't SIGTERM the in-flight install mid-OTA;
	// see inhibitAutoUpdater. Restored on return.
	restoreUpdater := inhibitAutoUpdater(s.logger)
	defer restoreUpdater()

	updater, err := s.selectUpdater(req.GetUpdaterBackend(), req.GetArtifactUrl())
	if err != nil {
		s.logger.Warn("UpdateOS rejected: no usable updater backend", zap.Error(err))
		return sendOSUpdateFailureV2(stream, err.Error())
	}
	s.logger.Info("UpdateOS using backend", zap.String("backend", updater.name()))

	sendProgress := func(phase string, percent int32) {
		_ = stream.Send(&agentpbv2.UpdateOSResponse{
			ResponseType: &agentpbv2.UpdateOSResponse_Progress_{
				Progress: &agentpbv2.UpdateOSResponse_Progress{Phase: phase, Percent: percent},
			},
		})
	}

	gate, release, err := prepareDriverGate(stream.Context(), s.driverStager, req.GetArtifactUrl(), req.GetAllowDriverLoss(), sendProgress)
	if err == nil {
		defer release()
		err = updater.install(stream.Context(), req.GetArtifactUrl(), gate, sendProgress)
	}
	if err != nil {
		return sendOSUpdateFailureV2(stream, err.Error())
	}

	recordPendingOSUpdate(s.logger, s.stateDir, req.GetArtifactUrl(), updater.name())

	return stream.Send(&agentpbv2.UpdateOSResponse{
		ResponseType: &agentpbv2.UpdateOSResponse_Completed_{
			Completed: &agentpbv2.UpdateOSResponse_Completed{RebootRequired: true},
		},
	})
}

// sendOSUpdateFailureV2 sends a terminal Failed response on the v2 UpdateOS stream.
func sendOSUpdateFailureV2(stream grpc.ServerStreamingServer[agentpbv2.UpdateOSResponse], msg string) error {
	return stream.Send(&agentpbv2.UpdateOSResponse{
		ResponseType: &agentpbv2.UpdateOSResponse_Failed_{
			Failed: &agentpbv2.UpdateOSResponse_Failed{ErrorMessage: msg},
		},
	})
}
