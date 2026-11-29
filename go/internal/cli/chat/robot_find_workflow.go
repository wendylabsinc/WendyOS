package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"strings"
	"unicode"
)

const objectRoomScope = " in the room"

// A simple imperative search authorizes looking beyond the current camera
// view. Complex, quoted, conditional and explicitly stationary requests remain
// with the model, without automatic movement from this workflow.
func requestedObjectSearch(prompt string) string {
	query, _ := requestedObjectGoal(prompt)
	return query
}

func requestedObjectGoal(prompt string) (string, bool) {
	text := strings.TrimSpace(prompt)
	lower := strings.ToLower(text)
	if strings.HasPrefix(lower, "do it, find ") || strings.HasPrefix(lower, "do it, search for ") {
		text = strings.TrimSpace(text[len("do it,"):])
		lower = strings.ToLower(text)
	}
	if strings.HasPrefix(lower, "yeah search for ") {
		text = strings.TrimSpace(text[len("yeah "):])
		lower = strings.ToLower(text)
	}
	if strings.HasPrefix(lower, "please ") {
		text = strings.TrimSpace(text[7:])
		lower = strings.ToLower(text)
	}
	// These complete imperatives include authorization to search for a target
	// outside the current view. The finite object grammar below still rejects
	// conditions, quoted commands and stationary/view-only qualifiers.
	for _, prefix := range []string{"make the go2 ", "make the robot ", "have the go2 ", "have the robot "} {
		if strings.HasPrefix(lower, prefix) {
			text = strings.TrimSpace(text[len(prefix):])
			lower = strings.ToLower(text)
			break
		}
	}
	prefix := ""
	for _, candidate := range []string{"find ", "search for ", "walk to ", "go to ", "move to ", "navigate to ", "approach "} {
		if strings.HasPrefix(lower, candidate) {
			prefix = candidate
			break
		}
	}
	if prefix == "" {
		return "", false
	}
	query := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(text[len(prefix):]), ".!"))
	findOnly := prefix == "find " || prefix == "search for "
	if findOnly && len(query) > len(objectRoomScope) && strings.EqualFold(query[len(query)-len(objectRoomScope):], objectRoomScope) {
		query = strings.TrimSpace(query[:len(query)-len(objectRoomScope)])
	}
	if simplePhysicalObject(query) == "" {
		return "", false
	}
	return query, !findOnly
}

// A finite noun/adjective grammar avoids treating source-code lookup, quoted
// instructions, conditions or "remain where you are" as movement authority.
func simplePhysicalObject(query string) string {
	if query == "" || len(query) > 160 || strings.ContainsFunc(query, unicode.IsControl) {
		return ""
	}
	words := strings.Fields(strings.ToLower(query))
	if len(words) > 0 && (words[0] == "the" || words[0] == "a" || words[0] == "an") {
		words = words[1:]
	}
	normalized := strings.Join(words, " ")
	if len(words) > 0 && (words[0] == "nearest" || words[0] == "closest") {
		words = words[1:]
	}
	if len(words) == 0 || len(words) > 5 {
		return ""
	}
	switch words[len(words)-1] {
	case "chair", "door", "table", "sofa", "couch", "desk", "bike", "bicycle", "bin", "bins", "can", "cans", "box", "bottle", "cup", "mug", "bag", "backpack", "cabinet", "shelf", "plant", "window", "stool", "bench", "book", "keyboard", "monitor", "laptop", "screwdriver", "person", "human", "case":
	default:
		return ""
	}
	for _, word := range words[:len(words)-1] {
		switch word {
		case "blue", "red", "green", "yellow", "black", "white", "brown", "gray", "grey", "orange", "purple", "pink", "silver", "gold", "beige", "small", "large", "big", "wooden", "metal", "plastic", "office", "dining", "trash", "rubbish", "garbage", "recycling":
		case "pelican":
			if words[len(words)-1] != "case" {
				return ""
			}
		default:
			return ""
		}
	}
	return normalized
}

// Find/navigation requests authorize bounded search by default. Earlier
// explicit motion restrictions defer to the model, which sees their scope.
// Ordinary chat history must not silently turn off movement prerequisites.
var stationaryInstruction = regexp.MustCompile(`(?i)\b(?:(?:do not|don't|don’t|never|without|no)\s+(?:\w+\s+){0,3}(?:move|moving|motion|movement|walk|walking|turn|turning|rotate|rotation)|(?:stay|remain|remaining|keep|stand)\s+(?:\w+\s+){0,3}(?:still|stationary|here|there|place|where you are)|(?:feet|foot)\s+(?:\w+\s+){0,2}planted|(?:ask|confirm|approval|permission)\s+(?:\w+\s+){0,4}(?:mov\w*|walk\w*|turn\w*))\b`)

var localizationRestriction = regexp.MustCompile(`(?i)\b(?:do not|don't|don’t|never|without|no|ask (?:me )?before|permission (?:to|before)|confirm before)\s+(?:automatically |actively )?(?:locali[sz]\w*|align\w*)\b`)

// A model may announce its next search in prose even when no tool was
// called. A reminder asks it to resolve that promise, without dispatching.
var activeSearchPromise = regexp.MustCompile(`(?im)(?:^|[.!]\s+)(?:attempting to (?:find|search for) .{1,160} from a (?:fresh|new) viewpoint|(?:i will|i'll|i’ll|i am going to) (?:now )?(?:search nearby|look around|(?:start|perform) an active search|call [\x60']?find_active))\b`)

// A camera miss can also prompt a model to announce localization without a call.
var promisedSearchLocalization = regexp.MustCompile(`(?i)\b(?:let me|i(?:'ll|’ll| will| am going to))\s+(?:(?:now|try|attempt|to|a|an|passive|active)\s+)*(?:locali[sz](?:e|ation)|align(?:ment)?)\b`)

func searchTarget(text string) string {
	text = strings.ToLower(strings.Join(strings.Fields(text), " "))
	for _, article := range []string{"the ", "an ", "a "} {
		if object, ok := strings.CutPrefix(text, article); ok {
			return object
		}
	}
	return text
}

// Some models hand the unfinished search back to the user after one frame.
var deferredObjectSearch = regexp.MustCompile(`(?i)\b(?:(?:try|consider|recommend|suggest) (?:manually )?(?:repositioning|moving|turning)\b|(?:would you like(?: me)?|you(?:'d|’d| would) like(?: me)?) to (?:try again|search|look around|locali[sz]e|align)\b)`)

func automaticObjectSearchHistory(messages []Message) bool {
	for _, message := range messages {
		if message.Role != "user" {
			continue
		}
		text := strings.TrimSpace(strings.ToLower(message.Content))
		if text == "stop" || text == "freeze" || stationaryInstruction.MatchString(text) || localizationRestriction.MatchString(text) {
			return false
		}
	}
	return true
}

func (e *Engine) automaticObjectSearchAllowed(ctx context.Context, history []Message) bool {
	if !e.robotControlMode || !e.allowAutomaticObjectSearch || !automaticObjectSearchHistory(history) {
		return false
	}
	if e.MemoryEnabled() {
		// A note under another device alias can still describe this robot. Any
		// saved note defers authorization to the model, without parsing prose.
		if ctx.Err() != nil {
			return false
		}
		root, err := e.memory.store.openDirectory(false)
		if errors.Is(err, os.ErrNotExist) {
			return true
		}
		if err != nil {
			return false
		}
		defer root.Close()
		files, err := listMemoryFiles(root)
		if err != nil {
			return false
		}
		for _, file := range files {
			if file.Type().IsRegular() && isMemoryFilename(file.Name()) {
				return false
			}
		}
	}
	return true
}

type robotFindWorkflow struct {
	query                 string
	navigate              bool
	roomScoped            bool
	serial, model         string
	refreshed             bool
	approachAttempted     bool
	queued                *ToolCall
	activeAttempted       bool
	localizationRequested bool
	stopped               bool
	approachingMatch      bool
}

// Keep the referent of the last search, never its movement evidence or ID.
type objectSearchReference struct {
	query, serial, model string
	found, roomScoped    bool
}

func (r *objectSearchReference) followUp(prompt string) *robotFindWorkflow {
	if r == nil {
		return nil
	}
	text := strings.ToLower(strings.TrimRight(strings.TrimSpace(prompt), ".!"))
	text = strings.TrimPrefix(text, "please ")
	f := &robotFindWorkflow{query: r.query, serial: r.serial, model: r.model, roomScoped: r.roomScoped}
	switch {
	case r.found && (text == "approach" || text == "approach it"):
		f.navigate, f.approachingMatch = true, true
		f.queue("robot_command", map[string]string{"action": "connect", "serial": r.serial})
	case !r.found && (text == "try again" || text == "retry" || text == "search again"):
		f.queueCameraCheck()
	default:
		return nil
	}
	return f
}

func (f *robotFindWorkflow) queueCameraCheck() {
	args := map[string]string{"query": f.query, "serial": f.serial}
	if f.model != "" {
		args["model"] = f.model
	}
	f.queue("robot_find_object", args)
}

// The model still decides whether saved instructions permit the next step.
// Its tool menu identifies the target and step, without asking it to copy IDs.
func (f *robotFindWorkflow) followUpMenu(offered map[string]Tool) []Tool {
	var menu []Tool
	var binding map[string]string
	_ = json.Unmarshal(f.queued.Arguments, &binding)
	for _, name := range []string{"robot_find_object", "robot_command"} {
		tool, ok := offered[name]
		if !ok {
			continue
		}
		properties := map[string]any{}
		var required []string
		switch name {
		case "robot_command":
			actions := []string{"stop"}
			if f.queued.Name == name && validateArguments(tool, f.queued.Arguments) == nil {
				actions = append(actions, binding["action"])
			}
			properties["action"] = map[string]any{"type": "string", "enum": actions}
			required = []string{"action"}
		case "robot_find_object":
			if f.queued.Name != name || validateArguments(tool, f.queued.Arguments) != nil {
				continue
			}
		}
		schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
		if len(required) > 0 {
			schema["required"] = required
		}
		tool.Parameters, _ = json.Marshal(schema)
		tool.Description = fmt.Sprintf("Continue the requested %q task on Go2 %q. Chat supplies its verified target arguments.", f.query, f.serial)
		menu = append(menu, tool)
	}
	return menu
}

func (f *robotFindWorkflow) bindFollowUp(call *ToolCall) bool {
	var got, want map[string]string
	if json.Unmarshal(call.Arguments, &got) != nil || got == nil {
		return false
	}
	if call.Name == "robot_command" && got["action"] == "stop" && (got["serial"] == "" || got["serial"] == f.serial) {
		call.Arguments, _ = json.Marshal(map[string]string{"action": "stop", "serial": f.serial})
		return true
	}
	if f.queued == nil || call.Name != f.queued.Name || json.Unmarshal(f.queued.Arguments, &want) != nil || got["action"] != want["action"] {
		return false
	}
	for field, value := range got {
		if expected, exists := want[field]; !exists || expected != value {
			return false
		}
	}
	call.Arguments = f.queued.Arguments
	return true
}

func searchReference(query string, roomScoped bool, call ToolCall, result ToolResult) *objectSearchReference {
	var args struct{ Action, Query, Serial, Model string }
	if query == "" || result.RobotSerial == "" || json.Unmarshal(call.Arguments, &args) != nil ||
		searchTarget(args.Query) != searchTarget(query) || (args.Serial != "" && args.Serial != result.RobotSerial) {
		return nil
	}
	reference := &objectSearchReference{query: args.Query, serial: result.RobotSerial, model: args.Model, roomScoped: roomScoped}
	switch call.Name {
	case "robot_find_object":
		var view struct {
			Seen                 bool
			Query, Source, Model string
		}
		if json.Unmarshal([]byte(result.Text), &view) != nil || !view.Seen || view.Query != args.Query ||
			!go2CameraSource(view.Source, view.Model) || (args.Model != "" && args.Model != view.Model) {
			return nil
		}
		reference.found, reference.model = true, view.Model
	case "robot_command":
		var receipt struct {
			State  string
			Search struct {
				Seen  bool
				Query string
			} `json:"object_search"`
		}
		if args.Action != "find_active" || json.Unmarshal([]byte(result.Text), &receipt) != nil || receipt.Search.Query != args.Query {
			return nil
		}
		reference.found = receipt.State == "completed" && receipt.Search.Seen
		if !reference.found && (receipt.State != "failed" || receipt.Search.Seen) {
			return nil
		}
	default:
		return nil
	}
	return reference
}

// A verified camera miss can replace an unexecuted final promise. It never
// grants authority to search beyond this view.
func verifiedCameraMiss(call ToolCall, result ToolResult) string {
	var args struct{ Query, Serial, Model string }
	var view struct {
		Seen                 *bool
		Navigable            bool
		Query, Source, Model string
	}
	if result.RobotSerial == "" || json.Unmarshal(call.Arguments, &args) != nil || args.Query == "" ||
		(args.Serial != "" && args.Serial != result.RobotSerial) || json.Unmarshal([]byte(result.Text), &view) != nil ||
		view.Seen == nil || *view.Seen || view.Navigable || view.Query != args.Query || view.Model == "" ||
		(args.Model != "" && args.Model != view.Model) || !go2CameraSource(view.Source, view.Model) {
		return ""
	}
	return args.Query
}

// A camera miss is intermediate evidence. With saved context the model must
// resolve movement restrictions before choosing whether to start the search.
func (f *robotFindWorkflow) searchHint(tools map[string]Tool, notes []MemoryEntry) (string, bool) {
	if f == nil || f.queued == nil {
		return "", false
	}
	tool, offered := tools[f.queued.Name]
	if !offered || validateArguments(tool, f.queued.Arguments) != nil {
		return "", false
	}
	for _, note := range notes {
		if note.Kind == "preference" && stationaryInstruction.MatchString(note.Content) {
			return "A saved user preference restricts robot motion. Check its scope. If it applies here, finish with the current camera result and keep the robot stationary.", false
		}
		if note.Kind == "preference" && localizationRestriction.MatchString(note.Content) {
			return "Check the saved localization preference before continuing. The robot can search nearby viewpoints without room alignment if the preference permits search movement.", false
		}
	}
	return "The user asked for an object search. Unless a saved restriction applies, continue in this turn by calling " + f.queued.Name + " with " + string(f.queued.Arguments) + ".", true
}

// Saved instructions leave each action to the model. Keep offering the next
// step only while it follows this search on the same robot.
func (f *robotFindWorkflow) followsAdvice(call ToolCall) bool {
	if f.queued == nil {
		var args struct{ Query string }
		return call.Name == "robot_find_object" && json.Unmarshal(call.Arguments, &args) == nil && searchTarget(args.Query) == searchTarget(f.query)
	}
	var want, got map[string]string
	return call.Name == f.queued.Name && json.Unmarshal(f.queued.Arguments, &want) == nil &&
		json.Unmarshal(call.Arguments, &got) == nil && maps.Equal(want, got)
}

// Compare localization with the queued prerequisite, including its robot.
// If the same batch contains Stop, retain it and discard the unrelated motion.
func (f *robotFindWorkflow) rejectUnrelatedLocalization(message *Message) bool {
	var stop *ToolCall
	unrelated := false
	for i, call := range message.ToolCalls {
		var args struct{ Action string }
		if call.Name != "robot_command" || json.Unmarshal(call.Arguments, &args) != nil {
			continue
		}
		switch args.Action {
		case "stop":
			stop = &message.ToolCalls[i]
		case "localize", "localize_active":
			unrelated = unrelated || !f.followsAdvice(call)
		}
	}
	if unrelated && stop != nil {
		message.Content = ""
		message.ToolCalls = []ToolCall{*stop}
		return false
	}
	return unrelated
}

func (f *robotFindWorkflow) nextCall(available []Tool, round int) (*ToolCall, error) {
	if f == nil || f.stopped {
		return nil, nil
	}
	call := f.queued
	if call == nil && round == 0 {
		args, _ := json.Marshal(map[string]string{"query": f.query})
		call = &ToolCall{Name: "robot_find_object", Arguments: args}
	}
	if call == nil {
		return nil, nil
	}
	for _, tool := range available {
		if tool.Name == call.Name && validateArguments(tool, call.Arguments) == nil {
			f.queued = nil
			return call, nil
		}
	}
	if f.queued != nil {
		f.queued = nil
		return nil, errors.New("the next object-search or approach action is unavailable under the current tool policy; no further movement was started")
	}
	return nil, nil
}

func (f *robotFindWorkflow) observeCall(call ToolCall) {
	if f == nil || call.Name != "robot_command" {
		return
	}
	var args struct{ Action string }
	_ = json.Unmarshal(call.Arguments, &args)
	switch args.Action {
	case "stop":
		f.stopped = true
		f.queued = nil
	case "find_active":
		f.activeAttempted = true
		f.queued = nil
	case "go_to_object":
		f.approachAttempted = true
		f.queued = nil
	}
}

// queue uses only fresh tool evidence. The backend revalidates its opaque
// evidence ID, pose and measured route atomically when approach is dispatched.
func (f *robotFindWorkflow) queue(name string, args map[string]string) {
	encoded, _ := json.Marshal(args)
	f.queued = &ToolCall{Name: name, Arguments: encoded}
}

func (f *robotFindWorkflow) observeResult(call ToolCall, result ToolResult, err error) error {
	if f == nil || f.stopped || f.approachAttempted {
		return nil
	}
	var args struct{ Action, Query, Serial, Model string }
	if json.Unmarshal(call.Arguments, &args) != nil {
		return nil
	}
	if f.approachingMatch && call.Name == "robot_command" && args.Action == "connect" {
		if err != nil {
			return err
		}
		var receipt robotReceipt
		if args.Serial != f.serial || result.RobotSerial != f.serial || json.Unmarshal([]byte(result.Text), &receipt) != nil || receipt.State != "completed" {
			return errors.New("could not confirm observations on the Go2 that found the object")
		}
		f.queueCameraCheck()
		return nil
	}
	if f.localizationRequested && call.Name == "robot_command" && args.Action == "localize_active" {
		if err != nil {
			return err
		}
		var receipt struct {
			State, Message string
			Snapshot       struct{ Aligned bool }
		}
		if f.serial == "" || args.Serial != f.serial || result.RobotSerial != f.serial {
			return errors.New("object search stopped because the localization result belongs to a different or unknown robot")
		}
		if json.Unmarshal([]byte(result.Text), &receipt) != nil || receipt.State != "completed" || !receipt.Snapshot.Aligned {
			if receipt.Message != "" {
				return errors.New("object search stopped during localization: " + receipt.Message)
			}
			return errors.New("object search stopped because localization did not confirm the robot's position")
		}
		f.queue("robot_find_object", map[string]string{"query": f.query, "serial": f.serial, "model": f.model})
		return nil
	}
	if err != nil {
		return nil
	}
	if call.Name == "robot_command" && args.Action == "find_active" {
		if !f.navigate || !f.activeAttempted || f.refreshed {
			return nil
		}
		var receipt struct {
			State  string
			Search struct {
				Seen  bool
				Query string
			} `json:"object_search"`
		}
		if json.Unmarshal([]byte(result.Text), &receipt) != nil || receipt.State != "completed" || !receipt.Search.Seen {
			return nil
		}
		if f.serial == "" || result.RobotSerial != f.serial || args.Serial != f.serial || args.Model != f.model || searchTarget(args.Query) != searchTarget(f.query) || receipt.Search.Query != args.Query {
			return errors.New("the completed search did not match the original robot and target; no approach was started")
		}
		f.refreshed = true
		f.queue("robot_find_object", map[string]string{"query": args.Query, "serial": f.serial, "model": f.model})
		return nil
	}
	if (f.activeAttempted && !f.refreshed) || call.Name != "robot_find_object" || searchTarget(args.Query) != searchTarget(f.query) {
		return nil
	}
	var observation struct {
		Seen                  *bool
		Navigable             bool
		Query, Model, Source  string
		EvidenceID            string `json:"evidence_id"`
		LocalizationAvailable bool   `json:"localization_available"`
		Message               string
	}
	if json.Unmarshal([]byte(result.Text), &observation) != nil || observation.Seen == nil || (!*observation.Seen && observation.Navigable) {
		if f.approachingMatch {
			return errors.New("the camera returned incomplete approach evidence")
		}
		return nil
	}
	if *observation.Seen && !f.navigate {
		return nil
	}
	if result.RobotSerial == "" || (args.Serial != "" && args.Serial != result.RobotSerial) || (f.serial != "" && f.serial != result.RobotSerial) {
		return errors.New("the camera result did not identify the same robot; no further movement was started")
	}
	if observation.Query != args.Query || !go2CameraSource(observation.Source, observation.Model) || observation.Model == "" || (args.Model != "" && args.Model != observation.Model) || (f.model != "" && f.model != observation.Model) {
		return errors.New("the object lookup did not return matching camera evidence; no further movement was started")
	}
	f.serial, f.model = result.RobotSerial, observation.Model
	if f.approachingMatch && (!*observation.Seen || !observation.Navigable || strings.TrimSpace(observation.EvidenceID) == "") {
		if observation.Message != "" {
			return fmt.Errorf("cannot approach %q. %s", f.query, observation.Message)
		}
		return fmt.Errorf("the fresh camera and LiDAR check did not confirm a route to %q", f.query)
	}
	if *observation.Seen {
		if observation.Navigable && strings.TrimSpace(observation.EvidenceID) != "" {
			f.queue("robot_command", map[string]string{"action": "go_to_object", "serial": f.serial, "evidence_id": observation.EvidenceID})
		}
		return nil
	}
	if !f.activeAttempted {
		if (f.navigate || f.roomScoped) && observation.LocalizationAvailable && !f.localizationRequested {
			f.localizationRequested = true
			f.query = args.Query
			f.queue("robot_command", map[string]string{"action": "localize_active", "serial": f.serial})
		} else {
			f.queue("robot_command", map[string]string{"action": "find_active", "query": args.Query, "serial": f.serial, "model": f.model})
		}
	}
	return nil
}
