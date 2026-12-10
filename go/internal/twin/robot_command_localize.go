package twin

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

type passiveRobotLocalizer interface {
	LocalizeCommand(context.Context, twinrobot.SiteFusionRequest) twinrobot.CommandResult
}

func (s *Server) localizationRooms(name string) ([]Room, error) {
	if s.Store == nil {
		return nil, errors.New("the digital twin has no room store")
	}
	rooms, err := s.Store.List()
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	prefix := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(name, "..."), "…"))
	_, hexErr := hex.DecodeString(prefix)
	shortID := len(prefix) == 8 && hexErr == nil
	var matches, prefixes []Room
	for _, room := range rooms {
		if room.Removed {
			continue
		}
		if strings.EqualFold(room.Site.ID, name) {
			return []Room{room}, nil
		}
		if name == "" && room.HasLocalizationGeometry || strings.EqualFold(strings.TrimSpace(room.Site.Name), name) {
			matches = append(matches, room)
		}
		if shortID && strings.HasPrefix(strings.ToLower(room.Site.ID), prefix) {
			prefixes = append(prefixes, room)
		}
	}
	if len(matches) == 0 && len(prefixes) > 1 {
		return nil, fmt.Errorf("room ID prefix %q matches more than one capture; use a full room ID", prefix)
	}
	if len(matches) == 0 {
		matches = prefixes
	}
	if len(matches) > 0 {
		return matches, nil
	}
	if name != "" {
		return nil, fmt.Errorf("no saved room named %q; choose an existing digital-twin room", name)
	}
	return nil, errors.New("no saved room has localization geometry; open a saved room's localization view once to upload its architectural geometry")
}

func (room Room) localizationMap(frame, serial string) twinrobot.SiteFusionRequest {
	g := room.LocalizationGeometry
	return twinrobot.SiteFusionRequest{Frame: frame, Architecture: g.Architecture, Furniture: g.Furniture, Chairs: g.Chairs, Reference: room.References[serial]}
}

func (s *Server) localizationInput(name, serial string) (twinrobot.SiteFusionRequest, error) {
	var input twinrobot.SiteFusionRequest
	rooms, err := s.localizationRooms(name)
	if err != nil {
		return input, err
	}
	var candidates []twinrobot.SiteFusionRequest
	for _, summary := range rooms {
		if !summary.HasLocalizationGeometry && len(rooms) > 1 {
			continue
		}
		frame := summary.Site.ID + "/" + summary.Site.ModelRevision
		room, err := s.Store.Frame(frame)
		if err != nil {
			return input, err
		}
		g := room.LocalizationGeometry
		if g == nil || !room.HasLocalizationGeometry || g.Frame != frame {
			return input, fmt.Errorf("room %q has no localization geometry for its current revision; open its localization view to upload the saved architectural geometry", room.Site.Name)
		}
		candidates = append(candidates, room.localizationMap(frame, serial))
	}
	if len(candidates) == 0 {
		return input, errors.New("the matching rooms have no localization geometry")
	}
	input = candidates[0]
	input.Alternatives = candidates[1:]
	return input, nil
}

func (s *Server) localizeCommand(ctx context.Context, session *robotSession, q robotCommandRequest, controller robotCommander) twinrobot.CommandResult {
	reject := func(message string) twinrobot.CommandResult {
		return twinrobot.CommandResult{State: "rejected", Message: message, Snapshot: session.robot.Status()}
	}
	if ctx.Err() != nil {
		return twinrobot.CommandResult{State: "canceled", Message: ctx.Err().Error(), Snapshot: session.robot.Status()}
	}
	state := session.robot.Status()
	if state.Moving || controller.CommandActive() {
		return reject("A movement command is active. Wait for its outcome or stop it before localizing.")
	}
	// A motion command can be waiting for startup measurements before acquiring
	// the engine's active intent. Do not alter its coordinate frame in that gap.
	s.mu.Lock()
	pendingSetup := len(s.commandSetups[session.serial]) > 1
	s.mu.Unlock()
	session.commandMu.Lock()
	pendingCommand := false
	for id, receipt := range session.commandReceipts {
		if id != q.RequestID && receipt.result.State == "running" {
			pendingCommand = true
			break
		}
	}
	session.commandMu.Unlock()
	if pendingSetup || pendingCommand {
		return reject("Another robot command is pending. Resolve or stop it before localizing.")
	}
	localizer, ok := session.robot.(passiveRobotLocalizer)
	if !ok {
		return reject("This digital-twin controller needs the passive localization update.")
	}
	input, err := s.localizationInput(q.Destination, session.serial)
	if err != nil {
		return reject(err.Error())
	}
	var result twinrobot.CommandResult
	// Bind matching and confirmation to this persisted geometry revision. A
	// concurrent room removal cannot make a confirmed result use a stale frame.
	err = s.Store.withFrame(input.Frame, func() error {
		for _, candidate := range input.Alternatives {
			parts := strings.SplitN(candidate.Frame, "/", 2)
			entry, err := s.Store.roomSnapshot(parts[0])
			if err != nil {
				return err
			}
			if entry.room.Removed || entry.room.Site.ModelRevision != parts[1] {
				return errors.New("room frame changed")
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		result = localizer.LocalizeCommand(ctx, input)
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return twinrobot.CommandResult{State: "canceled", Message: ctx.Err().Error(), Snapshot: session.robot.Status()}
		}
		return reject(err.Error())
	}
	if result.State == "completed" && (!result.Snapshot.Aligned || !input.ContainsFrame(result.Snapshot.Frame)) {
		return reject("The controller did not confirm a position in the selected room.")
	}
	return result
}
