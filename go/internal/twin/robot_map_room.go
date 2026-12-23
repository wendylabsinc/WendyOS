package twin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type roomSurveyOwner interface {
	searchMotionOwner
	SurveyScan(time.Time) (uint64, []sitenav.Vertex, error)
}

func (s *Server) prepareRoomSurvey(ctx context.Context, session *robotSession, q robotCommandRequest, begin activeSearchOwnerFactory) (twinrobot.CommandResult, func()) {
	result := func(state, message string) twinrobot.CommandResult {
		return twinrobot.CommandResult{State: state, Message: message, Snapshot: session.robot.Status()}
	}
	if s.Store == nil || s.Context == nil || s.Context.Err() != nil {
		return result("rejected", "The room store is unavailable."), nil
	}
	life, cancel := context.WithTimeout(s.Context, 5*time.Minute)
	stopRequestCancel := context.AfterFunc(ctx, cancel)
	owner, err := begin(life, session.robot)
	if err != nil {
		stopRequestCancel()
		cancel()
		return result("rejected", err.Error()), nil
	}
	survey, ok := owner.(roomSurveyOwner)
	if !ok {
		stopRequestCancel()
		cancel()
		owner.Close()
		return result("rejected", "The controller needs the room mapping update."), nil
	}
	initial := result("running", "Starting a new LiDAR map. I can walk to three nearby viewpoints. Say Stop to end the survey.")
	return initial, func() {
		if !stopRequestCancel() || ctx.Err() != nil {
			cancel()
			owner.Close()
			updateActiveReceipt(session, q, result("canceled", "Mapping canceled before startup."))
			return
		}
		go func() {
			defer cancel()
			state, message := s.walkAndMap(life, survey, session.serial, func(message string) {
				updateActiveReceipt(session, q, result("running", message))
			})
			owner.Close()
			updateActiveReceipt(session, q, result(state, message))
		}()
	}
}

// Keep each settled view before asking the planner for the next one. The
// private survey frame never uses a pose guessed against a saved room.
func (s *Server) walkAndMap(ctx context.Context, owner roomSurveyOwner, serial string, progress func(string)) (string, string) {
	id := uuid.NewString()
	site := Site{Version: 1, ID: id, Name: "Go2 survey " + id[:8], ModelRevision: uuid.NewString(), MetresPerModelUnit: 1, Cameras: []json.RawMessage{}}
	moves, turns, views := 0, 0, 0
	var sequence uint64
	var after time.Time
	outcome := func(err error) (string, string) {
		state := "failed"
		if errors.Is(err, twinrobot.ErrLocalizationSearchSuperseded) {
			state = "superseded"
		}
		if errors.Is(err, context.Canceled) {
			state = "canceled"
		}
		if views == 0 {
			return state, "Mapping stopped before the first scan was saved. " + err.Error()
		}
		return state, fmt.Sprintf("Mapping stopped. I saved %d views in %s. %s", views, site.Name, err)
	}
	for {
		scan, err := settledSurveyScan(ctx, owner, after)
		if err != nil {
			return outcome(err)
		}
		scan.Source, scan.ModelRevision = "go2:"+serial, site.ModelRevision
		if views == 0 {
			err = s.Store.createSurveyRoom(site, scan)
		} else {
			err = s.Store.Contribute(id, scan)
		}
		if err != nil {
			return outcome(err)
		}
		views++
		if moves == 3 {
			return "completed", fmt.Sprintf("I saved %s from %d LiDAR views, including three nearby viewpoints.", site.Name, views)
		}
		progress(fmt.Sprintf("Saved view %d in %s. Checking the floor for another viewpoint.", views, site.Name))
		sequence++
		err = owner.DiscoveryStep(sequence)
		walking := err == nil
		if !walking {
			if !errors.Is(err, twinrobot.ErrDiscoveryBlocked) || turns >= 6 {
				return outcome(err)
			}
			sequence++
			if err := owner.Look(sequence, 1); err != nil {
				return outcome(err)
			}
			turns++
		}
		state, err := waitSearchMotion(ctx, owner, walking)
		if err != nil {
			return outcome(err)
		}
		if (walking && state.DiscoveryState != 2) || (!walking && state.LookState != 2) {
			return outcome(errors.New(state.Message))
		}
		if walking {
			moves++
		}
		after = time.Now()
	}
}

func settledSurveyScan(ctx context.Context, owner roomSurveyOwner, after time.Time) (Contribution, error) {
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return Contribution{}, err
		}
		seq, vertices, err := owner.SurveyScan(after)
		if err == nil {
			points := make([]Point, len(vertices))
			for i, v := range vertices {
				points[i] = Point{v.X, v.Y, v.Z}
			}
			return Contribution{Sequence: seq, Points: points}, nil
		}
		if !errors.Is(err, twinrobot.ErrObservationUnavailable) {
			return Contribution{}, err
		}
		select {
		case <-wait.Done():
			if ctx.Err() != nil {
				return Contribution{}, ctx.Err()
			}
			return Contribution{}, errors.New("I couldn't get a fresh LiDAR scan at this viewpoint.")
		case <-ticker.C:
		}
	}
}

// Create the room and its first measured view in one atomic write.
func (s *Store) createSurveyRoom(site Site, scan Contribution) error {
	if err := validateScanPoints(scan); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	points := voxelPoints(scan.Points)
	return s.write(Room{Site: site, Revision: 1, Points: points, PointLayers: map[string][]Point{scan.Source: points}, Sources: map[string]uint64{scan.Source: scan.Sequence}})
}
