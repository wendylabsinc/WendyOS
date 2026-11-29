package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

const (
	maxToolOutputBytes   = 32 * 1024
	maxToolArgumentBytes = 2 * 1024 * 1024
	defaultMaxRounds     = 40
)

// Engine maintains a conversation and runs model-requested tools sequentially.
// Reset and Messages are safe to call between turns; a turn holds the engine
// lock until the model and its tools have finished or acknowledged cancellation.
type Engine struct {
	mu            sync.Mutex
	provider      Provider
	executor      Executor
	system        string
	messages      []Message
	maxRounds     int
	nextID        uint64
	memory        *MemoryTools
	robotCommands *robotCommandTools
	// Local robot control skips the extra post-turn model request. Recall and
	// explicit memory tools remain available under the normal memory setting.
	skipAutomaticLearning      bool
	robotControlMode           bool
	allowAutomaticObjectSearch bool
	allowSurveyRecall          bool
	lastObjectSearch           *objectSearchReference
	robotSession               robotSessionMemory
	preferredDevice            string
}

func NewEngine(provider Provider, executor Executor, system string) *Engine {
	e := &Engine{provider: provider, executor: executor, system: system, maxRounds: defaultMaxRounds}
	e.memory, _ = executor.(*MemoryTools)
	e.Reset()
	return e
}

func (e *Engine) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.messages = nil
	e.robotSession = robotSessionMemory{}
	e.lastObjectSearch = nil
	if e.system != "" {
		e.messages = []Message{{Role: "system", Content: e.system}}
	}
}

func (e *Engine) Messages() []Message {
	e.mu.Lock()
	defer e.mu.Unlock()
	return cloneMessages(e.messages)
}

func cloneMessages(messages []Message) []Message {
	out := append([]Message(nil), messages...)
	for i := range out {
		out[i].ResponseItems = append([]json.RawMessage(nil), out[i].ResponseItems...)
		for j := range out[i].ResponseItems {
			out[i].ResponseItems[j] = append(json.RawMessage(nil), out[i].ResponseItems[j]...)
		}
		out[i].Images = append([]Image(nil), out[i].Images...)
		out[i].ToolCalls = append([]ToolCall(nil), out[i].ToolCalls...)
		for j := range out[i].ToolCalls {
			out[i].ToolCalls[j].Arguments = append(json.RawMessage(nil), out[i].ToolCalls[j].Arguments...)
		}
	}
	return out
}

func (e *Engine) Turn(ctx context.Context, prompt string, emit func(Event), approve ApproveFunc) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.provider == nil || e.executor == nil {
		return errors.New("chat requires a model provider and tools")
	}
	if strings.TrimSpace(prompt) == "" {
		return errors.New("message must not be empty")
	}
	if emit == nil {
		emit = func(Event) {}
	}
	ctx = context.WithValue(ctx, turnRuntimeKey{}, &turnRuntime{approve: approve, emit: emit, memoryEnabled: e.MemoryEnabled})
	if e.memory != nil {
		e.memory.beginTurn()
		defer e.learnMemory(ctx, prompt, emit)
	}
	e.messages = append(e.messages, Message{Role: "user", Content: prompt})
	turnStart := len(e.messages) - 1
	if isRobotRecoveryPrompt(prompt) && e.robotCommands != nil {
		recoverySerial := e.robotCommands.pendingRobotSerial()
		if recoverySerial == "" {
			return errors.New("no robot serial is available for a pending command. Specify which Go2 to reconnect and stop")
		}
		return e.runTurn(ctx, prompt, emit, approve, turnStart, recoverySerial)
	}
	err := e.runTurn(ctx, prompt, emit, approve, turnStart, "")
	var missing *missingRobotReceipt
	if ctx.Err() != nil || !errors.As(err, &missing) || e.robotCommands == nil {
		return err
	}
	serial := e.robotCommands.pendingSerialFor(missing.attempt)
	if serial == "" {
		return fmt.Errorf("%w. Automatic Stop requires the original Go2 serial", err)
	}
	// Use the normal tool and approval path, with fresh workflow state so a
	// queued navigation step cannot run after recovery.
	return e.runTurn(ctx, "", emit, approve, turnStart, serial)
}

func (e *Engine) runTurn(ctx context.Context, prompt string, emit func(Event), approve ApproveFunc, turnStart int, recoverySerial string) error {
	reply := func(text string) error {
		e.messages = append(e.messages, Message{Role: "assistant", Content: text})
		emit(Event{Type: "text", Text: text})
		return ctx.Err()
	}
	localizationNudges := 0
	alignmentRequest := e.robotControlMode && standaloneAlignment.MatchString(strings.ToLower(strings.TrimSpace(prompt)))
	var walk *directWalk
	var stepped *steppedRobotTurn
	if e.robotControlMode {
		var answer string
		walk, answer = requestedWalk(prompt, e.messages[:turnStart])
		if answer != "" {
			e.lastObjectSearch = nil
			return reply(answer)
		}
		stepped = requestedSteppedTurn(prompt)
	}
	var objectSearch *robotFindWorkflow
	place := requestedPlace(prompt)
	var placeCommand *ToolCall
	placeLookup := placeStatusLookup{serial: e.robotSession.localizedSerial, gateway: e.preferredDevice}
	query, navigate := requestedObjectGoal(prompt)
	roomScoped := strings.HasSuffix(strings.ToLower(strings.TrimRight(strings.TrimSpace(prompt), ".!")), objectRoomScope)
	location, locationSerial, locationQuestion, countScope := stationaryObject(prompt, e.robotSession)
	survey := surveyQuestion(prompt, e.robotSession)
	e.robotSession.surveyRoom = ""
	locationQuestion = locationQuestion && e.allowAutomaticObjectSearch
	recalling := e.allowSurveyRecall && survey != nil
	if recalling {
		location, locationSerial, locationQuestion = survey.Query, survey.Serial, survey.Room == ""
	}
	if e.robotControlMode {
		defer e.robotSession.rememberRestriction(prompt)
		subject := simplePhysicalObject(query)
		if locationQuestion && location != "" {
			subject = location
		}
		if subject != "" && subject != e.robotSession.target {
			e.robotSession.target, e.robotSession.serial = subject, ""
		}
	}
	locationTool := "robot_find_object"
	if recalling {
		locationTool = "robot_status"
	}
	var recall *objectRecallQuestion
	if recalling && survey.Room != "" {
		recall = survey
	} else if !recalling && e.robotControlMode && e.allowAutomaticObjectSearch {
		recall = parseObjectRecall(prompt, e.robotSession)
	}
	var roomSurvey *robotFindWorkflow
	var firstViewCount int
	reconnected := false
	previousSearch := e.lastObjectSearch
	followUp := previousSearch.followUp(prompt)
	e.lastObjectSearch = nil
	workflow := followUp
	if workflow != nil {
		query, navigate, roomScoped = workflow.query, workflow.navigate, workflow.roomScoped
	} else if query != "" {
		workflow = &robotFindWorkflow{query: query, navigate: navigate, roomScoped: roomScoped}
		if navigate && e.allowAutomaticObjectSearch && e.robotSession.localizedSerial != "" && automaticObjectSearchHistory(e.messages[:turnStart]) {
			// Bind the camera lookup to the localized robot. The camera result
			// determines whether the next step needs localization.
			workflow.serial = e.robotSession.localizedSerial
			workflow.queueCameraCheck()
			followUp = workflow
		}
	}
	if workflow != nil && e.automaticObjectSearchAllowed(ctx, e.messages[:turnStart]) {
		objectSearch = workflow
	}
	// With saved context the model decides whether movement is permitted.
	// Give it the actual next tool and bound arguments after a verified miss.
	var searchAdvice *robotFindWorkflow
	searchReminderSent := false
	if workflow != nil && objectSearch == nil && e.allowAutomaticObjectSearch && (followUp != nil || automaticObjectSearchHistory(e.messages[:turnStart])) {
		searchAdvice = workflow
	}
	var cameraMiss string
	memoryWarned := false
	lastFailedTool, consecutiveFailures := "", 0
	roundLimit := e.maxRounds
	for round := 0; round < roundLimit; round++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Connecting to a device can expose a different set of MCP tools.
		available, err := e.executor.ListTools(ctx)
		if err != nil {
			return fmt.Errorf("listing tools: %w", err)
		}
		byName := make(map[string]Tool, len(available))
		for _, tool := range available {
			if _, exists := byName[tool.Name]; exists {
				return fmt.Errorf("duplicate tool name %q", tool.Name)
			}
			byName[tool.Name] = tool
		}
		emit(Event{Type: "status", Text: "Thinking…"})
		var streamed strings.Builder
		messages := e.modelMessages(turnStart)
		if e.memory != nil {
			messages = e.refreshMemoryHistory(ctx, messages)
		}
		var notes []MemoryEntry
		var recallErr error
		if e.MemoryEnabled() {
			notes, recallErr = e.memory.store.Search(ctx, prompt, "", 8)
			if recallErr != nil && !memoryWarned {
				emit(Event{Type: "memory", Text: "Could not recall notes: " + recallErr.Error()})
				memoryWarned = true
			}
			messages = withRecalledMemory(messages, notes)
		}
		searchHint, searchActionPending := searchAdvice.searchHint(byName, notes)
		if recallErr != nil {
			searchActionPending = false
		} else if searchHint != "" {
			if searchReminderSent {
				searchHint += " The previous suggestion did not execute a tool. Execute the permitted next step or report the concrete blocker."
			}
			messages = append(messages, Message{Role: "system", Content: searchHint})
		}
		_, offersRobotCommand := byName["robot_command"]
		holdAlignmentText := alignmentRequest && offersRobotCommand
		holdText := searchActionPending || cameraMiss != "" || holdAlignmentText || walk != nil
		var message Message
		if objectSearch != nil && !e.automaticObjectSearchAllowed(ctx, e.messages[:turnStart]) {
			if followUp != nil {
				searchAdvice = followUp
			}
			objectSearch = nil
		}
		forced, workflowErr := objectSearch.nextCall(available, round)
		if workflowErr != nil {
			return workflowErr
		}
		if place != "" && e.allowAutomaticObjectSearch && automaticObjectSearchHistory(e.messages[:turnStart]) {
			if round == 0 {
				if status, ok := byName["robot_status"]; ok && !status.RequiresApproval {
					placeLookup.readStatus()
				}
			}
			if next := placeLookup.next; next != nil {
				tool, ok := byName[next.Name]
				if !ok || validateArguments(tool, next.Arguments) != nil {
					return errors.New("the current tool policy does not allow checking this Go2's map")
				}
				forced = next
			} else if placeCommand != nil && e.automaticObjectSearchAllowed(ctx, e.messages[:turnStart]) {
				command, ok := byName["robot_command"]
				if !ok || validateArguments(command, placeCommand.Arguments) != nil {
					return errors.New("named navigation is unavailable under the current tool policy")
				}
				forced = placeCommand
			}
		}
		if walk != nil {
			next, err := walk.next(byName)
			if errors.Is(err, errWalkUnavailable) {
				return reply("This session does not offer a " + walk.direction + " walk. Update the Wendy CLI and digital-twin app to use it.")
			}
			if err != nil {
				return err
			}
			if next.Name == "robot_status" || e.automaticObjectSearchAllowed(ctx, e.messages[:turnStart]) {
				forced = &next
			}
		}
		if stepped != nil {
			if round == 0 {
				if status, ok := byName["robot_status"]; ok && !status.RequiresApproval {
					forced = &ToolCall{Name: "robot_status", Arguments: json.RawMessage("{}")}
				}
			} else if stepped.completed > 0 {
				next := stepped.next()
				forced = &next
			}
		}
		if locationQuestion {
			if location == "" {
				return errors.New("which object should I check in the current camera view?")
			}
			args := map[string]string{"query": location}
			if locationSerial != "" {
				args["serial"] = locationSerial
			}
			if locationTool == "device_connect" {
				args = map[string]string{"device": e.preferredDevice}
			}
			encoded, _ := json.Marshal(args)
			tool, ok := byName[locationTool]
			if !ok || validateArguments(tool, encoded) != nil {
				return fmt.Errorf("stationary Go2 lookup requires %s under the current tool policy", locationTool)
			}
			forced = &ToolCall{Name: tool.Name, Arguments: encoded}
		}
		if recall != nil {
			if recall.Query == "" {
				return errors.New("which object should I look up in the saved sightings?")
			}
			args, _ := json.Marshal(recall)
			tool, ok := byName["robot_recall_object"]
			if !ok || validateArguments(tool, args) != nil {
				return errors.New("saved Go2 sightings require the robot_recall_object tool on the connected gateway")
			}
			forced = &ToolCall{Name: tool.Name, Arguments: args}
		}
		if roomSurvey != nil && roomSurvey.queued != nil && e.automaticObjectSearchAllowed(ctx, e.messages[:turnStart]) {
			tool, ok := byName["robot_command"]
			if !ok || validateArguments(tool, roomSurvey.queued.Arguments) != nil {
				return errors.New("the connected gateway does not offer a room-count survey")
			}
			forced = roomSurvey.queued
		}
		if forced == nil {
			forced = e.robotEvidenceCall(prompt, available, round)
		}
		if recoverySerial != "" {
			action := "connect"
			if round > 0 {
				action = "stop"
			}
			args, _ := json.Marshal(map[string]string{"action": action, "serial": recoverySerial})
			tool, ok := byName["robot_command"]
			if !ok || validateArguments(tool, args) != nil {
				return fmt.Errorf("cannot %s Go2 %s under the current tool policy. Stop is unconfirmed", action, recoverySerial)
			}
			forced = &ToolCall{Name: tool.Name, Arguments: args}
		}
		if forced != nil {
			message = Message{ToolCalls: []ToolCall{*forced}}
			if walk != nil && forced.Name == "robot_command" {
				message.Content = fmt.Sprintf("Requesting a %g m walk %s.", walk.distance, walk.direction)
			}
			if recoverySerial != "" && round == 0 {
				message.Content = "Reconnecting to Go2 " + recoverySerial + " to request Stop."
			}
			if roomSurvey != nil && forced == roomSurvey.queued {
				message.Content = "The current view cannot establish a room total. I'll turn in place to check other headings."
			}
			if forced == placeCommand {
				message.Content = "I'll move to " + place + "."
			}
			if objectSearch != nil && forced.Name == "robot_command" {
				var goal struct{ Action string }
				_ = json.Unmarshal(forced.Arguments, &goal)
				switch goal.Action {
				case "localize_active":
					message.Content = "I'll localize Go2 in the saved room, then check the camera again."
				case "find_active":
					message.Content = "The object is not in the current view. I'll search nearby viewpoints with bounded movement."
				case "go_to_object":
					message.Content = "The target has a verified approach route. I'll move to its stand-off position."
				}
			}
		} else {
			modelTools := available
			if walk != nil {
				// With saved instructions, let the model decline or select the
				// exact walk. Bind the distance and serial before approval.
				modelTools = []Tool{walk.modelTool(byName["robot_command"])}
			}
			if followUp != nil && searchAdvice != nil && searchAdvice.queued != nil {
				modelTools = searchAdvice.followUpMenu(byName)
				messages = append(messages, Message{Role: "system", Content: "For this follow-up the tool is already bound to the previous robot and target. Use the offered tool for the next permitted step. Chat supplies the serial, query, model and any fresh evidence ID. If a restriction prevents the action, explain it."})
			}
			message, err = e.provider.Stream(ctx, messages, modelTools, func(chunk string) {
				streamed.WriteString(chunk)
				if !holdText {
					emit(Event{Type: "text", Text: chunk})
				}
			})
		}
		if message.Usage != nil {
			emit(Event{Type: "usage", Usage: message.Usage})
		}
		if err != nil {
			// Partial tool calls are never executed or recorded. Retaining only
			// streamed prose allows the next turn to resume a valid conversation.
			if streamed.Len() > 0 && !holdText {
				e.messages = append(e.messages, Message{Role: "assistant", Content: streamed.String()})
			}
			return fmt.Errorf("model response: %w", err)
		}
		message.Role = "assistant"
		message.ToolCallID = ""
		if message.Content == "" {
			message.Content = streamed.String()
		}
		if walk != nil && forced == nil && len(message.ToolCalls) > 0 {
			if len(message.ToolCalls) != 1 || message.ToolCalls[0].Name != "robot_command" || validateArguments(walk.modelTool(byName["robot_command"]), message.ToolCalls[0].Arguments) != nil {
				return errors.New("the proposed command did not match the requested walk")
			}
			message.ToolCalls[0].Arguments = walk.command().Arguments
			message.Content = fmt.Sprintf("Requesting a %g m walk %s.", walk.distance, walk.direction)
		}
		if followUp != nil && forced == nil && len(message.ToolCalls) > 0 {
			// A model considering saved instructions can decline or Stop. It
			// cannot substitute another target, an old ID or a movement step.
			if len(message.ToolCalls) != 1 || !followUp.bindFollowUp(&message.ToolCalls[0]) {
				if searchActionPending && !searchReminderSent {
					searchReminderSent = true
					continue
				}
				return errors.New("the proposed action did not match the next verified step for this robot and object")
			}
		}
		promise := len(message.ToolCalls) == 0 && (activeSearchPromise.MatchString(message.Content) || promisedSearchLocalization.MatchString(message.Content))
		if searchActionPending {
			if promise || (len(message.ToolCalls) == 0 && deferredObjectSearch.MatchString(message.Content)) || searchAdvice.rejectUnrelatedLocalization(&message) {
				if searchReminderSent {
					return errors.New("only the current camera view was checked; the model did not start the requested search")
				}
				searchReminderSent = true
				continue
			}
		} else if cameraMiss != "" && promise {
			message.Content = fmt.Sprintf("The Go2 camera did not see %q in the current view.", cameraMiss)
		}
		if holdAlignmentText && len(message.ToolCalls) == 1 {
			if announcement := alignmentAnnouncement(message.ToolCalls[0]); announcement != "" {
				message.Content = announcement
			}
		}
		pendingLocalization := e.robotControlMode && len(message.ToolCalls) == 0 && needsLocalizationContinuation(e.messages[turnStart:], message.Content)
		if message.Content != "" && (streamed.Len() == 0 || holdText) && !(pendingLocalization && holdAlignmentText) {
			emit(Event{Type: "text", Text: message.Content})
		}
		if stepped != nil {
			if err := stepped.bind(message.ToolCalls); err != nil {
				return err
			}
		}
		validation := make([]error, len(message.ToolCalls))
		seenIDs := make(map[string]bool)
		for _, previous := range e.messages {
			for _, call := range previous.ToolCalls {
				seenIDs[call.ID] = true
			}
		}
		for i := range message.ToolCalls {
			call := &message.ToolCalls[i]
			if call.ID == "" || seenIDs[call.ID] {
				for {
					e.nextID++
					call.ID = fmt.Sprintf("wendy_call_%d", e.nextID)
					if !seenIDs[call.ID] {
						break
					}
				}
			}
			seenIDs[call.ID] = true
			tool, known := byName[call.Name]
			if !known {
				validation[i] = fmt.Errorf("unknown tool %q; use a tool from the current tool list", call.Name)
			} else {
				validation[i] = validateArguments(tool, call.Arguments)
			}
			// Invalid JSON cannot be sent back through providers that represent
			// tool inputs as JSON objects. The error result records the rejection.
			var object map[string]any
			if json.Unmarshal(call.Arguments, &object) != nil || object == nil {
				call.Arguments = json.RawMessage(`{}`)
			}
		}
		e.messages = append(e.messages, message)
		if len(message.ToolCalls) == 0 {
			if pendingLocalization {
				if localizationNudges >= 2 {
					return errors.New("the model did not issue the promised localization command; localization did not start and the requested navigation has not completed")
				}
				localizationNudges++
				e.messages = append(e.messages, Message{Role: "system", Content: localizationContinuationReminder})
				continue
			}
			return ctx.Err()
		}
		cameraMiss = ""
		var turnErr error
		var terminalAnswer string
		for i, call := range message.ToolCalls {
			objectSearch.observeCall(call)
			var advised *robotFindWorkflow
			if searchAdvice != nil {
				if len(message.ToolCalls) == 1 && searchAdvice.followsAdvice(call) {
					searchAdvice.queued = nil
					searchAdvice.observeCall(call)
					advised = searchAdvice
				} else if len(message.ToolCalls) != 1 || call.Name == "robot_command" || call.Name == "robot_find_object" {
					searchAdvice = nil
				}
			}
			var result string
			var images []Image
			var callFailure error
			emit(Event{Type: "tool_start", Call: &call})
			switch {
			case turnErr != nil:
				result = "Tool was not executed because the turn was interrupted."
			case ctx.Err() != nil:
				turnErr = ctx.Err()
				result = "Tool was not executed because the turn was canceled."
			case terminalAnswer != "":
				result = "Tool was not executed because the requested search is complete."
			case validation[i] != nil:
				if stepped != nil {
					turnErr = validation[i]
				}
				callFailure = validation[i]
				result = "Tool error: " + validation[i].Error()
			default:
				allowed := !byName[call.Name].RequiresApproval
				if !allowed && approve != nil {
					emit(Event{Type: "status", Text: "Waiting for approval…", Call: &call})
					allowed, turnErr = approve(ctx, call)
				}
				switch {
				case turnErr != nil:
					result = "Tool was not executed: approval interrupted."
				case ctx.Err() != nil:
					turnErr = ctx.Err()
					result = "Tool was not executed because the turn was canceled."
				case !allowed:
					if recoverySerial != "" {
						terminalAnswer = "Recovery was declined. Stop is unconfirmed."
					}
					if roomSurvey != nil {
						terminalAnswer = countScope.answer(location, firstViewCount) + " The look-around was declined."
					}
					if recalling {
						terminalAnswer = "Survey lookup was declined."
					} else if locationQuestion {
						terminalAnswer = "I could not check the current view because camera access was declined."
					}
					if followUp != nil && roomSurvey == nil {
						terminalAnswer = "The requested action stopped because approval was declined."
					}
					if forced != nil && (forced == placeCommand || forced == placeLookup.next) {
						terminalAnswer = "Navigation stopped because approval was declined."
					}
					if walk != nil {
						terminalAnswer = "The requested walk was declined."
					}
					if stepped != nil {
						terminalAnswer = "The stepped turn stopped because approval was declined."
					}
					if (objectSearch != nil && objectSearch.localizationRequested) || (advised != nil && advised.localizationRequested) {
						terminalAnswer = "The object search stopped because approval was declined."
					}
					searchAdvice = nil
					result = "User denied permission. Tool was not executed; do not retry this action without new user instructions."
				default:
					emit(Event{Type: "status", Text: "Running " + call.Name + "…", Call: &call})
					var output ToolResult
					var toolErr error
					if executor, ok := e.executor.(MediaExecutor); ok {
						output, toolErr = executor.ExecuteResult(ctx, call)
					} else {
						output.Text, toolErr = e.executor.Execute(ctx, call)
					}
					result = output.Text
					if toolErr == nil {
						images, toolErr = validateImages(output.Images)
					}
					if recoverySerial != "" {
						var receipt robotReceipt
						switch {
						case toolErr != nil:
							turnErr = fmt.Errorf("Stop is unconfirmed: %w", toolErr)
						case json.Unmarshal([]byte(output.Text), &receipt) != nil || receipt.State != "completed":
							turnErr = fmt.Errorf("Stop is unconfirmed. Controller response: %s %s", receipt.State, receipt.Message)
						case round > 0:
							terminalAnswer = "Go2 acknowledged Stop. The earlier command's outcome is unknown. You can request a new move."
						}
					}
					if (e.robotControlMode || e.allowSurveyRecall) && toolErr == nil {
						e.robotSession.observe(call, output)
					}
					if recall != nil && call.Name == "robot_recall_object" && ctx.Err() == nil {
						if toolErr != nil {
							turnErr = toolErr
						} else {
							terminalAnswer, turnErr = recall.answer(output)
							if turnErr == nil {
								e.robotSession.target, e.robotSession.serial = recall.Query, output.RobotSerial
								if recall.Survey {
									e.robotSession.surveyRoom = recall.Room
								}
							}
						}
					}
					if roomSurvey != nil && call.Name == "robot_command" && ctx.Err() == nil {
						var args struct{ Action string }
						_ = json.Unmarshal(call.Arguments, &args)
						if args.Action == "count_active" {
							if toolErr != nil {
								turnErr = toolErr
							} else {
								terminalAnswer, turnErr = roomSurveyAnswer(location, roomSurvey.serial, firstViewCount, output)
							}
						} else if args.Action == "stop" && toolErr == nil {
							terminalAnswer = "Room count stopped."
						}
					}
					if locationQuestion && ctx.Err() == nil {
						switch {
						case toolErr != nil && call.Name == locationTool && !reconnected && e.preferredDevice != "" && strings.HasPrefix(strings.TrimSpace(output.Text), "[NOT_CONNECTED]"):
							locationTool = "device_connect"
							reconnected = true
						case toolErr != nil:
							turnErr = toolErr
						case call.Name == "device_connect":
							locationTool = "robot_find_object"
							if recalling {
								locationTool = "robot_status"
							}
						case recalling:
							terminalAnswer, turnErr = recalledSurveyAnswer(location, locationSerial, survey.positions, output)
							if turnErr == nil {
								e.robotSession.target, e.robotSession.serial = location, output.RobotSerial
							}
						default:
							terminalAnswer, turnErr = stationaryLocationAnswer(location, locationSerial, output, countScope)
							if turnErr == nil && countScope == roomCount && !stationaryInstruction.MatchString(prompt) && len(e.robotSession.restrictions) == 0 && recallErr == nil {
								var view struct {
									Seen  bool
									Model string
									Boxes [][]float64
								}
								_ = json.Unmarshal([]byte(output.Text), &view)
								if view.Seen {
									firstViewCount = max(1, len(view.Boxes))
								}
								survey := &robotFindWorkflow{query: location, serial: output.RobotSerial, model: view.Model}
								survey.queue("robot_command", map[string]string{"action": "count_active", "query": location, "serial": output.RobotSerial, "model": view.Model})
								_, canSurvey := survey.searchHint(byName, notes)
								if canSurvey {
									roomSurvey, followUp, searchAdvice = survey, survey, survey
									locationQuestion = false
									terminalAnswer = ""
								}
							}
						}
					}
					if forced != nil && forced == placeLookup.next && ctx.Err() == nil {
						placeCommand, terminalAnswer, turnErr = placeLookup.observe(place, output, toolErr)
					}
					if walk != nil && ctx.Err() == nil {
						terminalAnswer, turnErr = walk.observe(call, output, toolErr)
					}
					if stepped != nil && ctx.Err() == nil {
						if toolErr == nil {
							terminalAnswer, turnErr = stepped.observe(call, output)
						} else {
							turnErr = toolErr
						}
					}
					if ctx.Err() == nil {
						if toolErr == nil && len(message.ToolCalls) == 1 && e.robotControlMode && call.Name == "robot_find_object" {
							cameraMiss = verifiedCameraMiss(call, output)
						}
						if workflowErr := objectSearch.observeResult(call, output, toolErr); workflowErr != nil {
							turnErr = workflowErr
						}
						if advised != nil {
							if err := advised.observeResult(call, output, toolErr); err != nil {
								if advised.localizationRequested || followUp != nil {
									turnErr = err
								}
								searchAdvice = nil
							} else if advised.queued == nil {
								searchAdvice = nil
							}
						}
						if toolErr == nil && turnErr == nil && e.allowAutomaticObjectSearch && query != "" && !navigate {
							if reference := searchReference(query, roomScoped, call, output); reference != nil {
								e.lastObjectSearch = reference
								e.robotSession.target, e.robotSession.serial = simplePhysicalObject(reference.query), reference.serial
								if reference.found {
									target := simplePhysicalObject(query)
									terminalAnswer = fmt.Sprintf("The Go2 camera found a match for %q.", target)
									var matches struct{ Boxes [][4]float64 }
									if call.Name == "robot_find_object" && json.Unmarshal([]byte(output.Text), &matches) == nil && len(matches.Boxes) > 1 {
										terminalAnswer = fmt.Sprintf("The Go2 camera found %d matches for %q.", len(matches.Boxes), target)
									}
								} else if followUp != nil {
									var receipt robotReceipt
									_ = json.Unmarshal([]byte(output.Text), &receipt)
									terminalAnswer = "Search failed. " + receipt.Message
								}
							}
						}
					}
					if e.memory != nil && ctx.Err() == nil {
						e.memory.observe(call, output, toolErr)
					}
					if toolErr != nil {
						if call.Name == "robot_find_object" && (objectSearch != nil || advised != nil) {
							terminalAnswer = "Camera lookup failed. " + toolErr.Error()
							if followUp != nil && !navigate && !followUp.activeAttempted && !followUp.localizationRequested {
								// A failed stationary retry leaves the same search available
								// if the user retries again after the link recovers.
								e.lastObjectSearch = previousSearch
							}
						}
						var monitoringErr *robotMonitoringError
						if turnErr == nil && (errors.As(toolErr, &monitoringErr) || errors.Is(toolErr, errRobotReceiptUnknown)) {
							turnErr = toolErr
						}
						callFailure = toolErr
						result = "Tool error: " + toolErr.Error()
						if output.Text != "" {
							result += "\n" + output.Text
						}
					}
					if ctx.Err() != nil {
						turnErr = ctx.Err()
					}
				}
			}
			if callFailure != nil && turnErr == nil {
				if lastFailedTool == call.Name {
					consecutiveFailures++
				} else {
					lastFailedTool, consecutiveFailures = call.Name, 1
				}
				if consecutiveFailures >= 3 {
					turnErr = fmt.Errorf("stopped after three consecutive %s failures: %w", call.Name, callFailure)
				}
			} else if turnErr == nil {
				lastFailedTool, consecutiveFailures = "", 0
			}
			if len(images) > 0 {
				result = fmt.Sprintf("[%d image(s) attached for visual inspection.]\n%s", len(images), result)
			}
			modelResult := result
			if callFailure == nil && turnErr == nil {
				var outcome string
				modelResult, outcome = robotResultEvidence(call, result)
				if outcome != "" {
					var receiptAnswer string
					if len(message.ToolCalls) == 1 && terminalAnswer == "" {
						if (followUp != nil && followUp.approachAttempted) || (forced != nil && forced == placeCommand) {
							receiptAnswer = outcome
						} else {
							receiptAnswer = standaloneRobotAnswer(prompt, call, outcome, result)
						}
					}
					if receiptAnswer != "" {
						terminalAnswer = receiptAnswer
					} else {
						emit(Event{Type: "robot_outcome", Text: outcome, Call: &call})
					}
				}
			}
			result = truncateOutput(result)
			e.messages = append(e.messages, Message{Role: "tool", ToolCallID: call.ID, Content: truncateOutput(modelResult), Images: images})
			e.trimImageHistory()
			emit(Event{Type: "tool_result", Text: result, Call: &call})
		}
		// Every announced tool call now has a result, including on cancellation.
		if turnErr != nil {
			return turnErr
		}
		if stepped != nil && forced != nil && forced.Name == "robot_command" && terminalAnswer == "" {
			// Verified repeats are bounded by the requested angle and use no model round.
			roundLimit++
		}
		if forced == placeCommand {
			placeCommand = nil
		}
		if terminalAnswer != "" {
			return reply(terminalAnswer)
		}
	}
	return fmt.Errorf("stopped after %d model rounds; send another message to continue", e.maxRounds)
}

func validateArguments(tool Tool, raw json.RawMessage) error {
	if len(raw) > maxToolArgumentBytes {
		return errors.New("tool arguments exceed the 2 MiB limit")
	}
	var arguments map[string]any
	if err := json.Unmarshal(raw, &arguments); err != nil {
		return fmt.Errorf("invalid JSON arguments: %w", err)
	}
	if arguments == nil {
		return errors.New("tool arguments must be a JSON object")
	}
	if len(tool.Parameters) == 0 {
		return nil
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
		return fmt.Errorf("invalid tool schema: %w", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return fmt.Errorf("resolving tool schema: %w", err)
	}
	if err := resolved.Validate(arguments); err != nil {
		return fmt.Errorf("invalid arguments for %s: %w", tool.Name, err)
	}
	return nil
}

func truncateOutput(output string) string {
	output = strings.ToValidUTF8(output, "�")
	if len(output) <= maxToolOutputBytes {
		return output
	}
	const suffix = "\n[Output truncated at 32 KiB.]"
	end := maxToolOutputBytes - len(suffix)
	for end > 0 && !utf8.RuneStart(output[end]) {
		end--
	}
	return output[:end] + suffix
}
