package twin

import (
	"errors"
	"log"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

func surveyKey(query string) string {
	key := normalizeObject(query, 160)
	if strings.HasSuffix(key, "chairs") {
		return strings.TrimSuffix(key, "s")
	}
	return key
}

// Keep the latest completed survey per description in this room revision.
// An ambiguous newer survey supersedes an older exact count too.
func (s *Server) rememberSurvey(result chairsurvey.Result) {
	if s.Store == nil || result.Frame == "" || result.SeenAt.IsZero() {
		return
	}
	if err := s.Store.SaveSurvey(result); err != nil {
		log.Printf("save chair survey: %v", err)
	}
}

// SaveSurvey records a completed count in the room revision that supplied its positions.
func (s *Store) SaveSurvey(result chairsurvey.Result) error {
	if !chairsurvey.Supports(result.Query) || result.SeenAt.IsZero() {
		return errors.New("invalid chair survey")
	}
	key := surveyKey(result.Query)
	return s.withRoomFrame(result.Frame, func(entry *cachedRoom) error {
		if prior, ok := entry.room.Surveys[key]; ok && !prior.SeenAt.Before(result.SeenAt) {
			return nil
		}
		r := cloneRoom(entry.room)
		if r.Surveys == nil {
			r.Surveys = make(map[string]chairsurvey.Result)
		}
		r.Surveys[key] = result
		if len(r.Surveys) > 64 {
			oldest := key
			for k, v := range r.Surveys {
				if v.SeenAt.Before(r.Surveys[oldest].SeenAt) {
					oldest = k
				}
			}
			delete(r.Surveys, oldest)
		}
		r.Revision++
		return s.write(r)
	})
}

func (s *Server) surveyStatus(session *robotSession, state twinrobot.SiteRobotSnapshot, query string) (map[string]any, error) {
	key := surveyKey(query)
	out := map[string]any{"snapshot": state, "survey_query": key}
	if state.Disconnected {
		return out, nil
	}
	if state.Aligned {
		if s.Store == nil || state.Frame == "" {
			return nil, errors.New("aligned room survey store unavailable")
		}
		err := s.Store.withRoomFrame(state.Frame, func(entry *cachedRoom) error {
			if survey, ok := entry.room.Surveys[key]; ok {
				out["last_survey"] = survey
			}
			return nil
		})
		return out, err
	}
	// A map-free survey survives in this observer's receipt history only.
	session.commandMu.Lock()
	defer session.commandMu.Unlock()
	var latest *chairsurvey.Result
	for _, receipt := range session.commandReceipts {
		search := receipt.result.ObjectSearch
		if receipt.result.State != "completed" || search == nil || search.Survey == nil {
			continue
		}
		survey := search.Survey
		if survey.Frame == "" && surveyKey(survey.Query) == key && (latest == nil || latest.SeenAt.Before(survey.SeenAt)) {
			latest = survey
		}
	}
	if latest != nil {
		out["last_session_survey"] = latest
	}
	return out, nil
}

// Read only completed surveys in the current revision of each saved room.
// An unqualified lookup returns the newest survey, never a sum across rooms.
func (s *Store) recallSurvey(query, roomName string) (chairsurvey.Recall, error) {
	result := chairsurvey.Recall{Query: query, RoomFilter: roomName}
	rooms, err := s.List()
	if err != nil {
		return result, err
	}
	for _, room := range rooms {
		if room.Removed || roomName != "" && !strings.EqualFold(room.Site.Name, roomName) {
			continue
		}
		survey, ok := room.Surveys[surveyKey(query)]
		if !ok || survey.Frame != room.Site.ID+"/"+room.Site.ModelRevision || survey.SeenAt.IsZero() {
			continue
		}
		if result.Survey == nil || survey.SeenAt.After(result.Survey.SeenAt) {
			result.Survey, result.Room = &survey, room.Site.Name
		}
	}
	return result, nil
}
