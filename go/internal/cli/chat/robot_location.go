package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
)

// Keep conversational identity and operator constraints, never a previous
// frame, pose, object location or navigation token.
type robotSessionMemory struct {
	target, serial  string
	localizedSerial string
	surveyRoom      string
	restrictions    []string
}

func (m *robotSessionMemory) observe(call ToolCall, output ToolResult) {
	gatewayChanged := call.Name == "device_connect" || call.Name == "device_disconnect" || call.Name == "cloud_connect"
	if gatewayChanged || (output.RobotSerial != "" && output.RobotSerial != m.localizedSerial) {
		m.localizedSerial = ""
	}
	if gatewayChanged || (output.RobotSerial != "" && m.serial != "" && m.serial != output.RobotSerial) {
		m.target, m.serial, m.surveyRoom = "", "", ""
	}
	if call.Name == "robot_find_object" && output.RobotSerial != "" {
		var binding struct{ Query, Serial string }
		if json.Unmarshal(call.Arguments, &binding) == nil && (binding.Serial == "" || binding.Serial == output.RobotSerial) {
			subject := simplePhysicalObject(binding.Query)
			if subject == "" && chairsurvey.Supports(binding.Query) {
				subject = simplePhysicalObject(surveyNoun(binding.Query))
			}
			m.target, m.serial = subject, output.RobotSerial
		}
	}
	if call.Name == "robot_command" {
		var args struct{ Action string }
		_ = json.Unmarshal(call.Arguments, &args)
		var receipt struct {
			State        string
			Snapshot     struct{ Aligned bool }
			ObjectSearch *struct{ Query string } `json:"object_search"`
		}
		if json.Unmarshal([]byte(output.Text), &receipt) != nil {
			return
		}
		if output.RobotSerial != "" && receipt.ObjectSearch != nil && chairsurvey.Supports(receipt.ObjectSearch.Query) {
			m.target, m.serial = surveyNoun(receipt.ObjectSearch.Query), output.RobotSerial
		}
		if (args.Action == "localize" || args.Action == "localize_active") && receipt.State == "completed" && receipt.Snapshot.Aligned {
			m.localizedSerial = output.RobotSerial
		}
	}
}

func (m *robotSessionMemory) rememberRestriction(prompt string) {
	text := strings.TrimSpace(prompt)
	// A request to check a single frame without moving expires with that
	// observation. It is neither a standing rule nor reusable visual evidence.
	if _, _, observation, _ := stationaryObject(text, *m); observation {
		return
	}
	if (stationaryInstruction.MatchString(text) || localizationRestriction.MatchString(text) || strings.EqualFold(text, "freeze") || strings.EqualFold(text, "stop")) && !slices.Contains(m.restrictions, text) {
		m.restrictions = append(m.restrictions, text)
	}
}

func (e *Engine) modelMessages(start int) []Message {
	if !e.robotControlMode {
		return cloneMessages(e.messages)
	}
	var messages []Message
	if e.system != "" {
		messages = append(messages, Message{Role: "system", Content: e.system})
	}
	if e.robotSession.target != "" {
		binding, _ := json.Marshal(map[string]string{"object": e.robotSession.target, "robot_serial": e.robotSession.serial})
		messages = append(messages, Message{Role: "system", Content: "Session referent for follow-up questions: " + string(binding) + ". Check current physical evidence for this question."})
	}
	if len(e.robotSession.restrictions) > 0 {
		constraints, _ := json.Marshal(e.robotSession.restrictions)
		messages = append(messages, Message{Role: "user", Content: "Earlier operator instructions about motion or localization. Preserve their original scope: " + string(constraints)})
	}
	return append(messages, cloneMessages(e.messages[start:])...)
}

var locationQuestion = regexp.MustCompile(`^(?:(?:without moving|without turning|stay still)[, ]+)?(?:where (?:is|are)|where's|can you see|do you see) (.+?)(?:(?:,? without moving)|(?: relative to (?:you|the robot|the go2))|(?: (?:right )?now)|(?: in (?:your|the) (?:current )?view)|(?: (?:can|do) you see))*[?.!]*$`)

type objectCountScope int

const (
	noObjectCount objectCountScope = iota
	currentViewCount
	roomCount
)

// A room question can establish a lower bound from the current camera view.
// Cross-view totals require a survey. Repeated detections can describe the same object.
var countQuestion = regexp.MustCompile(`^(?:(?:without moving|without turning|stay still)[, ]+)?(?:how many|count) (.+?)(?: (?:are there|are visible|are|can you see|do you see))?(?: (in (?:the|this|your) room|in (?:the|your) (?:current )?view|here))?(?: (?:right )?now)?(?:,? without (?:moving|turning))?[?.!]*$`)

func stationaryObject(prompt string, memory robotSessionMemory) (query, serial string, requested bool, count objectCountScope) {
	text := strings.ToLower(strings.Join(strings.Fields(prompt), " "))
	match := countQuestion.FindStringSubmatch(text)
	if match != nil {
		count = currentViewCount
		if strings.HasSuffix(match[2], " room") {
			count = roomCount
		}
	} else {
		match = locationQuestion.FindStringSubmatch(text)
	}
	if match == nil {
		return "", "", false, noObjectCount
	}
	noun := match[1]
	if noun == "it" || noun == "they" || noun == "them" {
		return memory.target, memory.serial, true, count
	}
	query = simplePhysicalObject(noun)
	if query == "" {
		query = simplePhysicalObject(strings.TrimSuffix(noun, "s"))
	}
	if query == "" {
		query = simplePhysicalObject(strings.TrimSuffix(noun, "es"))
	}
	if query == "" {
		return "", "", false, noObjectCount
	}
	if query == memory.target {
		serial = memory.serial
	}
	return query, serial, true, count
}

func (scope objectCountScope) answer(query string, matches int) string {
	noun := "matches"
	if matches == 1 {
		noun = "match"
	}
	answer := fmt.Sprintf("I see %d %s for %q in the current Go2 camera view.", matches, noun, query)
	if scope == roomCount {
		answer += " The total for the room is still unknown."
	}
	return answer
}

func go2CameraSource(source, model string) bool {
	switch source {
	case "go2_onboard_camera_local_ollama":
		return true
	case "go2_onboard_camera_dino_sam3":
		return model == "grounding-dino-tiny+sam3"
	case "go2_onboard_camera_dino_sam2": // Older digital twins report this pair.
		return model == "grounding-dino-tiny+sam2.1-hiera-tiny"
	default:
		return false
	}
}

func stationaryLocationAnswer(query, serial string, output ToolResult, count objectCountScope) (string, error) {
	var view struct {
		Boxes                [][]float64
		Query, Source, Model string
		Seen                 *bool
		Box                  []float64
		Range                float64 `json:"range_meters"`
		Last                 *struct {
			SeenAt   time.Time `json:"seen_at"`
			Bearing  *float64  `json:"bearing_degrees"`
			Distance *float64  `json:"distance_meters"`
		} `json:"last_seen"`
	}
	if json.Unmarshal([]byte(output.Text), &view) != nil || view.Query != query || view.Seen == nil || view.Model == "" || !go2CameraSource(view.Source, view.Model) || output.RobotSerial == "" || serial != "" && output.RobotSerial != serial {
		return "", errors.New("camera lookup did not return a verified observation for this object and robot")
	}
	if !*view.Seen {
		if count != noObjectCount {
			return count.answer(query, 0), nil
		}
		answer := fmt.Sprintf("I don't see the %s in the current Go2 camera frame.", query)
		last := view.Last
		if last != nil && !last.SeenAt.IsZero() && last.Distance != nil && *last.Distance >= 0 && last.Bearing != nil && math.Abs(*last.Bearing) <= 180 {
			side := "left"
			if *last.Bearing < 0 {
				side = "right"
			}
			direction := fmt.Sprintf("%.0f° %s of forward", math.Abs(*last.Bearing), side)
			if math.Abs(*last.Bearing) < 0.5 {
				direction = "straight ahead"
			}
			if math.Abs(*last.Bearing) > 179.5 {
				direction = "directly behind me"
			}
			answer += fmt.Sprintf(" Its last-seen position (%s) is %.1f m from me", last.SeenAt.UTC().Format(time.RFC3339), *last.Distance)
			if *last.Distance >= 0.05 {
				answer += ", " + direction
			}
			answer += "."
		}
		return answer, nil
	}
	boxes := view.Boxes
	if len(boxes) == 0 {
		boxes = [][]float64{view.Box}
	}
	positions := make([]string, 0, len(boxes))
	for _, box := range boxes {
		if len(box) != 4 || box[0] < 0 || box[1] < 0 || box[2] <= 0 || box[3] <= 0 || box[0]+box[2] > 1.000001 || box[1]+box[3] > 1.000001 {
			return "", errors.New("camera match has no valid position in the current frame")
		}
		position := "near the center"
		center := box[0] + box[2]/2
		if center < 1.0/3 {
			position = "on the left"
		} else if center > 2.0/3 {
			position = "on the right"
		}
		positions = append(positions, position)
	}
	if count != noObjectCount {
		return count.answer(query, len(positions)), nil
	}
	if len(positions) > 1 {
		return fmt.Sprintf("I see %d matches for %q in the current Go2 camera view (%s).", len(positions), query, strings.Join(positions, ", ")), nil
	}
	answer := fmt.Sprintf("I see the %s %s of the current Go2 camera view.", query, positions[0])
	if view.Range > 0 {
		answer += fmt.Sprintf(" Its measured range is %.1f m.", view.Range)
	}
	return answer, nil
}

// Each survey receipt counts only stationary frames whose camera and pose the
// controller verified. A previously captured frame also establishes a minimum.
func roomSurveyAnswer(query, serial string, initialCount int, output ToolResult) (string, error) {
	var r struct {
		robotReceipt
		Search *struct {
			Query  string
			Counts []int
			Survey *chairsurvey.Result `json:"survey"`
			Turns  int
		} `json:"object_search"`
	}
	if output.RobotSerial != serial || json.Unmarshal([]byte(output.Text), &r) != nil {
		return "", errors.New("room survey returned an unverified receipt")
	}
	views := 0
	peak := initialCount
	if r.Search != nil {
		if r.Search.Query != query || len(r.Search.Counts) > 6 {
			return "", errors.New("room survey returned mismatched camera evidence")
		}
		views = len(r.Search.Counts)
		for _, n := range r.Search.Counts {
			if n < 0 {
				return "", errors.New("room survey returned an invalid count")
			}
			peak = max(peak, n)
		}
	}
	if r.State == "completed" && (views != 6 || r.Search.Turns != 5) {
		return "", errors.New("room survey ended without six verified camera headings")
	}
	answer := fmt.Sprintf("I checked %d survey headings. The highest count in a single view was %d for %q. The total for the room is still unknown.", views, peak, query)
	switch r.State {
	case "completed":
		if survey := r.Search.Survey; survey != nil && survey.Resolved {
			total := 0
			for _, n := range r.Search.Counts {
				total += n
			}
			if survey.Query != query || survey.SeenAt.IsZero() || survey.Visible < slices.Max(r.Search.Counts) || survey.Visible > total || !chairsurvey.Supports(query) {
				return "", errors.New("distinct count conflicts with the survey evidence")
			}
			if survey.Visible >= initialCount {
				return fmt.Sprintf("I saw %s across %d survey headings. Other chairs may be hidden from this position.", surveyCountPhrase(query, survey.Visible, true), views), nil
			}
		}
		return answer, nil
	case "failed", "rejected", "canceled", "superseded":
		return "Room survey " + r.State + ". " + r.Message + " " + answer, nil
	default:
		return "", errors.New("the controller has not confirmed the room survey outcome")
	}
}
