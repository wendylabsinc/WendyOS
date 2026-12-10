package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
)

// Only past-tense questions select historical evidence. Present-tense
// questions continue through the fresh camera and survey paths.
var previousCount = regexp.MustCompile(`^how many(?: (.+?))? did you (?:last )?(?:see|count|find)(?: last time| in (?:the|this) room| (?:on|in) (?:your|the) last (?:scan|survey))?$`)
var previousPositions = regexp.MustCompile(`^(?:where did you (?:last )?(?:see|find)|where were) (.+?)(?: last time| (?:on|in) (?:your|the) last (?:scan|survey))?$`)

func surveyQuestion(prompt string, memory robotSessionMemory) *objectRecallQuestion {
	text := strings.TrimRight(strings.ToLower(strings.Join(strings.Fields(prompt), " ")), "?.!")
	text, scope, scoped := strings.Cut(text, " in ")
	room := strings.TrimPrefix(scope, "the ")
	switch scope {
	case "the room", "this room", "the last scan", "your last scan", "the last survey", "your last survey":
		room = ""
	}
	if scoped && (scope == "" || len(room) > 80) {
		return nil
	}
	match := previousCount.FindStringSubmatch(text)
	positions := match == nil
	if positions {
		match = previousPositions.FindStringSubmatch(text)
	}
	if match == nil {
		return nil
	}
	noun := match[1]
	if positions && noun != "them" && noun != "they" && !strings.HasSuffix(noun, "chairs") {
		return nil
	}
	query := simplePhysicalObject(strings.TrimSuffix(noun, "s"))
	switch noun {
	case "", "them", "they", "it":
		query = memory.target
		if !scoped {
			room = memory.surveyRoom
		}
	}
	if !chairsurvey.Supports(query) {
		return nil
	}
	q := &objectRecallQuestion{Query: query, Room: room, Survey: true, positions: positions}
	if query == memory.target {
		q.Serial = memory.serial
	}
	return q
}

func recalledSurveyAnswer(query, serial string, positions bool, output ToolResult) (string, error) {
	var status struct {
		Query    string `json:"survey_query"`
		Snapshot struct {
			Aligned, Pose, Moving, Disconnected, MeasurementsReady, IdleMeasurementsReady bool
			Frame                                                                         string
			X, Z, Yaw                                                                     float64
		}
		Session *chairsurvey.Result `json:"last_session_survey"`
		Last    *chairsurvey.Result `json:"last_survey"`
	}
	if output.RobotSerial == "" || serial != "" && output.RobotSerial != serial || json.Unmarshal([]byte(output.Text), &status) != nil {
		return "", errors.New("could not verify the robot's survey history")
	}
	if status.Query != query {
		return "", errors.New("the gateway did not confirm a survey lookup for this object")
	}
	r, pose := status.Last, status.Snapshot
	if pose.Disconnected || !pose.Aligned || pose.Frame == "" {
		if h := status.Session; !pose.Disconnected && h != nil && h.Frame == "" && surveyNoun(h.Query) == query && h.Visible >= 0 && h.Visible <= 30 && !h.SeenAt.IsZero() {
			return fmt.Sprintf("The survey at %s recorded %s. I have no room alignment for those sightings.", h.SeenAt.UTC().Format(time.RFC3339), surveyCountPhrase(query, h.Visible, h.Resolved)), nil
		}
		return "I need a current room alignment to look up its saved chair survey.", nil
	}
	if r == nil {
		return fmt.Sprintf("I have no saved survey for %q in this room.", query), nil
	}
	if r.Frame != pose.Frame || surveyNoun(r.Query) != query || r.SeenAt.IsZero() || r.Visible < 0 || r.Visible > 30 || (r.Resolved && len(r.Positions) != r.Visible) {
		return "", errors.New("saved survey does not match the room or object")
	}
	answer := fmt.Sprintf("The survey at %s recorded %s across six headings.", r.SeenAt.UTC().Format(time.RFC3339), surveyCountPhrase(query, r.Visible, r.Resolved))
	if positions && r.Resolved && len(r.Positions) > 0 {
		if pose.Moving || !pose.Pose || !(pose.MeasurementsReady || pose.IdleMeasurementsReady) {
			return answer + " I need a fresh stationary pose to give their bearings from here.", nil
		}
		for i, p := range r.Positions {
			dx, dz := p.X-pose.X, p.Z-pose.Z
			degrees := math.Remainder(math.Atan2(-dz, dx)-pose.Yaw, 2*math.Pi) * 180 / math.Pi
			direction := "left"
			if degrees < 0 {
				direction = "right"
			}
			answer += fmt.Sprintf(" Chair %d was %.1f m away at %.0f° %s of my current heading.", i+1, math.Hypot(dx, dz), math.Abs(degrees), direction)
		}
	}
	if positions && !r.Resolved {
		answer += " The sightings did not establish separate positions."
	}
	return answer, nil
}

func surveyNoun(query string) string {
	noun := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(query)), "s")
	return strings.TrimPrefix(noun, "the ")
}

func surveyCountPhrase(query string, n int, resolved bool) string {
	noun := surveyNoun(query)
	if n != 1 {
		noun += "s"
	}
	if resolved {
		return fmt.Sprintf("%d distinct %s", n, noun)
	}
	return fmt.Sprintf("at least %d %s", n, noun)
}

func (q objectRecallQuestion) savedSurveyAnswer(output ToolResult) (string, error) {
	var r chairsurvey.Recall
	invalid := errors.New("the gateway did not verify the requested saved room survey")
	if json.Unmarshal([]byte(output.Text), &r) != nil || output.RobotSerial == "" || q.Serial != "" && q.Serial != output.RobotSerial || r.Query != q.Query || r.RoomFilter != q.Room {
		return "", invalid
	}
	s := r.Survey
	if s == nil {
		return fmt.Sprintf("I found no saved survey for %q in %q.", q.Query, q.Room), nil
	}
	if r.Room == "" || !strings.EqualFold(r.Room, q.Room) || s.Frame == "" || surveyNoun(s.Query) != q.Query || s.SeenAt.IsZero() || s.Visible < 0 || s.Visible > 30 || s.Resolved && len(s.Positions) != s.Visible || !s.Resolved && len(s.Positions) != 0 {
		return "", invalid
	}
	answer := fmt.Sprintf("The survey in %s at %s recorded %s.", r.Room, s.SeenAt.UTC().Format(time.RFC3339), surveyCountPhrase(q.Query, s.Visible, s.Resolved))
	if q.positions {
		if !s.Resolved {
			return answer + " The sightings did not establish separate positions.", nil
		}
		for i, p := range s.Positions {
			answer += fmt.Sprintf(" Chair %d was at room coordinates x %.2f m, z %.2f m.", i+1, p.X, p.Z)
		}
	}
	return answer, nil
}
