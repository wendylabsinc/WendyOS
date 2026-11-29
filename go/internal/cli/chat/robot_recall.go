package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var pastObjectQuestion = regexp.MustCompile(`^(?:where (?:did you (?:last )?see|have you seen|was)|when did you (?:last )?see|did you see|have you (?:ever )?seen|do you remember (?:seeing|where you (?:last )?saw)) (.+?)(?: in (?:the )?(.+?))?[?.!]*$`)

type objectRecallQuestion struct {
	Survey    bool `json:"survey,omitempty"`
	positions bool
	Query     string `json:"query"`
	Room      string `json:"room,omitempty"`
	Serial    string `json:"serial,omitempty"`
}

func parseObjectRecall(prompt string, session robotSessionMemory) *objectRecallQuestion {
	text := strings.ToLower(strings.Join(strings.Fields(prompt), " "))
	m := pastObjectQuestion.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	query := searchTarget(strings.TrimSuffix(m[1], " last seen"))
	if query == "i" || query == "you" || query == "we" {
		return nil
	}
	if query == "it" || query == "them" {
		query = session.target
	}
	if len(query) > 160 || len(m[2]) > 80 {
		return nil
	}
	q := &objectRecallQuestion{Query: query, Room: m[2]}
	if query == session.target {
		q.Serial = session.serial
	}
	return q
}

func (q objectRecallQuestion) answer(output ToolResult) (string, error) {
	if q.Survey {
		return q.savedSurveyAnswer(output)
	}
	var r struct {
		Query, Description string
		Choices            []string
		RoomFilter         string     `json:"room_filter"`
		CameraSeen         *time.Time `json:"camera_seen"`
		MatchingRooms      *int       `json:"matching_rooms"`
		Mapped             *struct {
			Room, Frame string
			SeenAt      time.Time `json:"seen_at"`
			X, Z        *float64
		}
	}
	invalid := errors.New("the gateway did not return verified object memory for this lookup")
	if json.Unmarshal([]byte(output.Text), &r) != nil || r.Query != q.Query || r.RoomFilter != q.Room || output.RobotSerial == "" || q.Serial != "" && q.Serial != output.RobotSerial || r.MatchingRooms == nil || *r.MatchingRooms < 0 || (*r.MatchingRooms > 0) != (r.Mapped != nil) {
		return "", invalid
	}
	if len(r.Choices) > 0 {
		if len(r.Choices) < 2 || len(r.Choices) > 8 || r.CameraSeen != nil || r.Mapped != nil {
			return "", invalid
		}
		return "Which saved description do you mean? " + strings.Join(r.Choices, ", ") + ".", nil
	}
	if (r.CameraSeen != nil || r.Mapped != nil) && r.Description == "" {
		return "", invalid
	}
	var parts []string
	if r.CameraSeen != nil && (r.Mapped == nil || r.CameraSeen.After(r.Mapped.SeenAt)) {
		if q.Room != "" || r.CameraSeen.IsZero() {
			return "", invalid
		}
		parts = append(parts, fmt.Sprintf("The Go2 camera saw %q at %s. Its room position was unknown.", r.Description, r.CameraSeen.UTC().Format(time.RFC3339)))
	}
	if m := r.Mapped; m != nil {
		if m.Room == "" || m.Frame == "" || m.SeenAt.IsZero() || m.X == nil || m.Z == nil || q.Room != "" && !strings.EqualFold(q.Room, m.Room) {
			return "", invalid
		}
		parts = append(parts, fmt.Sprintf("The latest mapped sighting of %q was in %s at %s (room coordinates x %.2f m, z %.2f m).", r.Description, m.Room, m.SeenAt.UTC().Format(time.RFC3339), *m.X, *m.Z))
		if *r.MatchingRooms > 1 {
			parts = append(parts, fmt.Sprintf("%d saved room maps contain that description.", *r.MatchingRooms))
		}
	}
	if len(parts) == 0 {
		if q.Room != "" {
			return fmt.Sprintf("I found no mapped sighting of %q in a saved room named %q.", q.Query, q.Room), nil
		}
		return fmt.Sprintf("I found no saved sighting of %q.", q.Query), nil
	}
	return strings.Join(parts, " "), nil
}
