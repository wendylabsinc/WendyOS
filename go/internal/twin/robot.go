package twin

import (
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// Drop the superseded frame after its replacement is committed. A controller
// may have localized elsewhere meanwhile, so it checks its frame under lock.
func (s *Server) retireGo2Frame(frame string) {
	s.mu.Lock()
	sessions := make([]*robotSession, 0, len(s.observers))
	for _, observer := range s.observers {
		sessions = append(sessions, observer)
	}
	s.mu.Unlock()
	for _, session := range sessions {
		session.searchMu.Lock()
		if session.searchCancel != nil && slices.ContainsFunc(session.searchFrames, func(f string) bool { return strings.EqualFold(f, frame) }) {
			session.searchCancel()
		}
		session.searchMu.Unlock()
		session.robot.RetireRoomFrame(frame)
	}
}

// robotControl separates the HTTP/job lifecycle from the live transport.
// Production uses the same tested Go2 engine for every operation.
type robotControl interface {
	Snapshot() twinrobot.SiteRobotSnapshot
	LocalMapSnapshot() twinrobot.SiteRobotSnapshot
	LocalDestination(uint64, uint64, sitenav.Point, bool) error
	Status() twinrobot.SiteRobotSnapshot
	NextVideo() ([]byte, error)
	Close()
	ReleaseOperator()
	ResumeOperator(frame string, lastReserved uint64) (uint64, error)
	Stop(uint64)
	RetireRoomFrame(string)
	ResetLocalization(uint64, string) error
	StartRoomFromOdometry(uint64, string) error
	Align(uint64, string, float64, float64, float64, float64) error
	AlignWithGeometry(uint64, string, float64, float64, float64, float64, twinrobot.SiteFusionRequest) error
	SurfaceDestination(uint64, string, float64, float64, float64, bool) error
	Destination(uint64, string, float64, float64, bool) error
	twinrobot.SearchMotion
	NewDesktopSearchMotion(root uint64) twinrobot.SearchMotion
	SetArrivalTiming(uint64, bool) error
	SetUnderBodyAllowance(uint64, bool) error
	SetAllowUnobservedFloor(uint64, bool) error
	Localize(uint64, string, []sitenav.Triangle) ([]twinrobot.SiteRobotCandidate, error)
	ConfirmLocalization(uint64, uint64, string, int) error
	FuseLocalization(uint64, twinrobot.SiteFusionRequest) (twinrobot.SiteFusionReport, error)
	MappingSample() (twinrobot.MappingFrame, uint64, []sitenav.Vertex)
}
