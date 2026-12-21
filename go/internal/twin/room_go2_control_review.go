package twin

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

type roomControlPosition struct {
	ID   string      `json:"id"`
	Pose roomGo2Pose `json:"pose"`
}

// These are proposals, never a ready pose. Only an explicit operator
// confirmation can name a gateway-generated fit in a move request. A
// proposal is scoped to the current session, solve and odometry epoch.
func (s *Server) roomControlReview(ctx context.Context, session *robotSession, c *roomControlOwner, generation uint64, v twinrobot.SiteRobotSnapshot, previewID string) (roomControlReply, bool) {
	s.mu.Lock()
	if c.confirming {
		s.mu.Unlock()
		return roomControlReply{Status: "confirming", Handle: c.handle}, true
	}
	choices := c.choices
	s.mu.Unlock()
	if len(choices) == 0 || !v.MeasurementsReady || v.OperatorLeaseExpired {
		return roomControlReply{}, false
	}
	out := roomControlReply{Status: "review", Handle: c.handle, Supervised: v.UsingArrivalTiming}
	if out.Supervised {
		out.MaxDistance = twinrobot.MaxSupervisedLegMeters
	}
	var invalid error
	for id, choice := range choices {
		candidate, err := choice.Current(ctx)
		if err != nil {
			invalid = err
			break
		}
		out.Positions = append(out.Positions, roomControlPosition{ID: id, Pose: roomGo2Pose{candidate.X, -candidate.Z, math.Remainder(candidate.Yaw, 2*math.Pi)}})
	}
	sort.Slice(out.Positions, func(i, j int) bool { return out.Positions[i].ID < out.Positions[j].ID })
	err := invalid
	if err == nil {
		err = c.guard()
	}
	// First return the possible poses without a movement grant. Only plan
	// for the fit Bridge matched on this floor. A preview never accepts it.
	if c.goal == nil || choices[previewID] == nil {
		previewID = ""
	}
	var plan *twinrobot.RoomPlan
	if err == nil && previewID != "" {
		plan, err = c.goal.preview(ctx, choices[previewID], c.frame, &out)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.sealed || c.ctx.Err() != nil || s.robots[c.handle] != session || session.roomControl != c {
		return roomControlTerminal("Controller session expired."), true
	}
	if c.confirming {
		return roomControlReply{Status: "confirming", Handle: c.handle}, true
	}
	if c.generation != generation || len(c.choices) == 0 {
		return roomControlBlocked("Checking current Go2 position."), true
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		c.generation++
		c.token = ""
		if invalid != nil {
			c.offered, c.choices = false, nil
			c.matchMessage = invalid.Error()
		}
		return roomControlBlocked(err.Error()), true
	}
	if c.goal != nil && previewID == "" {
		c.offered, c.previewID, c.token = false, "", ""
		c.generation++
		return out, true
	}
	if !c.offered || c.tokenArrival != out.Supervised || c.previewID != previewID {
		c.previewID = previewID
		c.offered, c.tokenArrival, c.token = true, out.Supervised, ""
		c.generation++
	}
	c.recordPlan(plan)
	if c.token == "" || time.Since(c.tokenAt) > 2*time.Second {
		c.token, c.tokenAt = uuid.NewString(), time.Now()
	}
	out.Token = c.token
	return out, true
}
