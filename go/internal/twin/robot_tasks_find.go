package twin

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinvision"
)

// Each search order uses the queue's original owner and measured-floor policy.
// ExecuteCommand returns only after its Stop; find's cleanup therefore has no
// pending motion to stop and cannot interrupt a newer operator.
type taskFindRobot struct {
	findSenses
	robot      robotControl
	controller robotCommander
	ctx        context.Context
	start      twinrobot.SiteRobotSnapshot
	camera     *twinrobot.ViewerCamera
	mu         sync.Mutex
	view       *twinrobot.SearchCameraView
}

func (r *taskFindRobot) Status() twinrobot.SiteRobotSnapshot { return r.robot.Status() }
func (r *taskFindRobot) Stop(uint64)                         {}
func (r *taskFindRobot) execute(command twinrobot.Command) error {
	command.ExpectedCommandSequence = &r.start.CommandSequence
	command.ExpectedOdometryEpoch = &r.start.OdometryEpoch
	command.MeasuredFloor = true
	result := r.controller.ExecuteCommand(r.ctx, command)
	if result.State != "completed" {
		return errors.New(result.Message)
	}
	return nil
}
func (r *taskFindRobot) Destination(_ uint64, frame string, x, z float64, _ bool) error {
	return r.execute(twinrobot.Command{Action: "navigate", Frame: frame, X: x, Z: z})
}
func (r *taskFindRobot) Look(_ uint64, direction int) error {
	if direction == 0 {
		direction = 1
	}
	return r.execute(twinrobot.Command{Action: "turn", Degrees: 60 * direction})
}
func (r *taskFindRobot) LocateInView(x, y float64) (float64, float64, error) {
	r.mu.Lock()
	view := r.view
	r.mu.Unlock()
	if err := r.camera.CheckSearchCameraView(view); err != nil {
		return 0, 0, err
	}
	return r.findSenses.LocateInView(x, y)
}

func (s *Server) findTask(ctx context.Context, session *robotSession, controller robotCommander, start twinrobot.SiteRobotSnapshot, query string) twinrobot.CommandResult {
	fail := func(err error) twinrobot.CommandResult {
		return twinrobot.CommandResult{State: "failed", Message: err.Error(), Snapshot: session.robot.Status()}
	}
	concrete, ok := session.robot.(*twinrobot.SiteRobot)
	if !ok {
		return fail(errors.New("This controller cannot provide fresh object-search frames"))
	}
	senses, ok := session.robot.(findSenses)
	if !ok {
		return fail(errors.New("This controller cannot search for objects"))
	}
	client := localVisionClient()
	defer client.CloseIdleConnections()
	setup, cancelSetup := context.WithTimeout(ctx, 8*time.Second)
	vision, err := selectGo2ObjectVision(setup, client, "", groundingSocket)
	cancelSetup()
	if err != nil {
		return fail(err)
	}
	camera, release := concrete.BeginViewerCamera()
	defer release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	motion := &taskFindRobot{findSenses: senses, robot: session.robot, controller: controller, ctx: ctx, start: start, camera: camera}
	session.findMu.Lock()
	session.findRoot++
	root := session.findRoot
	session.find = twinrobot.FindStatus{State: "searching", Query: query}
	session.findCancel = cancel
	session.findMu.Unlock()
	job := findJob{root: root, frame: start.Frame, query: query, views: make(chan findView, 1), requireApproach: true, save: func(point RoomObject) error {
		return s.Store.SaveObject(start.Frame, normalizeObject(query, 80), point)
	}}
	if room, err := s.Store.Frame(start.Frame); err == nil {
		if point, ok := room.Objects[normalizeObject(query, 80)]; ok {
			job.known = &point
		}
	}
	done := make(chan struct{})
	go func() { defer close(done); s.find(ctx, cancel, session, motion, vision, job) }()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var lastDemand uint64
	var after time.Time
	for {
		select {
		case <-done:
			session.findMu.Lock()
			result := session.find
			session.findMu.Unlock()
			if result.State != "found" {
				return fail(errors.New(result.Message))
			}
			return twinrobot.CommandResult{State: "completed", Message: result.Message, Snapshot: session.robot.Status()}
		case <-tick.C:
			session.findMu.Lock()
			demand := session.find.WantsView
			session.findMu.Unlock()
			if demand == 0 {
				continue
			}
			if demand != lastDemand {
				lastDemand = demand
				after = time.Now()
			}
			data, view := camera.BufferedLocalizationFrame(after)
			if view == nil {
				continue
			}
			jpeg, err := twinvision.DecodeGo2JPEG(ctx, data)
			if err != nil || camera.CheckSearchCameraView(view) != nil {
				continue
			}
			motion.mu.Lock()
			motion.view = view
			motion.mu.Unlock()
			select {
			case job.views <- findView{number: demand, image: jpeg, received: view.CapturedAt()}:
				after = time.Now()
			case <-ctx.Done():
			}
		}
	}
}
