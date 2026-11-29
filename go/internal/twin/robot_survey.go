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
	key := surveyKey(result.Query)
	err := s.Store.withRoomFrame(result.Frame, func(entry *cachedRoom) error {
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
		return s.Store.write(r)
	})
	if err != nil {
		log.Printf("save chair survey: %v", err)
	}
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
