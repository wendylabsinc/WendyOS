package twin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
	"github.com/wendylabsinc/wendy/go/internal/shared/twinaction"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

// These views describe the legacy map responses used by multi-operation tools.
type commandStatusOutput struct {
	Snapshot     twinrobot.SiteRobotSnapshot `json:"snapshot"`
	Destinations map[string]RoomObject       `json:"destinations,omitempty"`
	Recognized   map[string]RoomObject       `json:"recognized_places,omitempty"`
	Localization *struct {
		State   string `json:"state"`
		Message string `json:"message"`
		Turns   int    `json:"turns"`
		Moves   int    `json:"moves"`
	} `json:"localization_search,omitempty"`
	ObjectSearch      *twinrobot.CommandResult `json:"object_search,omitempty"`
	SurveyQuery       string                   `json:"survey_query,omitempty"`
	LastSurvey        *chairsurvey.Result      `json:"last_survey,omitempty"`
	LastSessionSurvey *chairsurvey.Result      `json:"last_session_survey,omitempty"`
}

type g1InspectOutput struct {
	Configured bool          `json:"configured"`
	Ready      bool          `json:"ready,omitempty"`
	Reason     string        `json:"reason,omitempty"`
	Pose       g1Pose        `json:"pose,omitempty"`
	Mapper     g1MapperState `json:"mapper,omitempty"`
	Doorway    bool          `json:"doorway,omitempty"`
}
type floorTargetOutput struct {
	Token string  `json:"camera_target"`
	X     float64 `json:"x"`
	Z     float64 `json:"z"`
}
type registrationOutput struct {
	Status string `json:"status"`
	Method string `json:"method"`
}

func recoveryOutputSchema() *jsonschema.Schema {
	// G1 recovery returns the configured mapper's response, including its
	// backend-specific fit diagnostics.
	return &jsonschema.Schema{Type: "object", Title: "Mapper recovery", Properties: map[string]*jsonschema.Schema{
		"accepted": {Type: "boolean"}, "status": {Type: "string"},
	}}
}

func actionSchema(value any) *jsonschema.Schema {
	if value == nil {
		return &jsonschema.Schema{Type: "null"}
	}
	if schema, ok := value.(*jsonschema.Schema); ok {
		return schema
	}
	schema, err := jsonschema.ForType(reflect.TypeOf(value), &jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[[]byte]():          {Types: []string{"string", "null"}, ContentEncoding: "base64"},
		reflect.TypeFor[json.RawMessage](): {},
	}})
	if err != nil {
		panic(fmt.Sprintf("schema for twin action type %T: %v", value, err))
	}
	return schema
}

func actionOutputSchema(outputs []any) json.RawMessage {
	if len(outputs) == 0 {
		panic("twin action requires an output type")
	}
	result := actionSchema(outputs[0])
	if len(outputs) > 1 {
		alternatives := []*jsonschema.Schema{result}
		for _, output := range outputs[1:] {
			alternatives = append(alternatives, actionSchema(output))
		}
		result = &jsonschema.Schema{AnyOf: alternatives}
	}
	closed := &jsonschema.Schema{Not: &jsonschema.Schema{}}
	success := &jsonschema.Schema{
		Type: "object", Required: []string{"ok", "result"}, AdditionalProperties: closed,
		Properties: map[string]*jsonschema.Schema{
			"ok": {Enum: []any{true}}, "result": result,
		},
	}
	failure := &jsonschema.Schema{
		Type: "object", Required: []string{"ok", "error"}, AdditionalProperties: closed,
		Properties: map[string]*jsonschema.Schema{
			"ok":     {Enum: []any{false}},
			"error":  actionSchema(twinaction.Error{}),
			"result": {Type: "object", Description: "Original domain error details when supplied."},
		},
	}
	raw, err := json.Marshal(&jsonschema.Schema{Type: "object", OneOf: []*jsonschema.Schema{success, failure}})
	if err != nil {
		panic(err)
	}
	return raw
}

func actionResult(status int, body, code string) *mcp.CallToolResult {
	payload := strings.TrimSpace(body)
	structured := twinaction.Result{OK: status >= 200 && status < 300}
	if structured.OK {
		if payload == "" {
			payload = "null"
		}
		if json.Valid([]byte(payload)) {
			structured.Payload = json.RawMessage(payload)
		} else {
			status = http.StatusInternalServerError
			code, body = "invalid_result", "The twin returned an invalid action result."
			structured.OK = false
		}
	}
	if !structured.OK {
		if code == "" {
			code = actionCodeForStatus(status)
		}
		message := strings.TrimSpace(body)
		var details struct {
			Reason string `json:"reason"`
		}
		if strings.HasPrefix(message, "{") && json.Unmarshal([]byte(message), &details) == nil {
			structured.Payload = json.RawMessage(message)
			if details.Reason != "" {
				message = details.Reason
			}
		}
		if message == "" {
			message = http.StatusText(status)
		}
		structured.Error = &twinaction.Error{Code: code, Message: message}
	}
	reply := mcp.NewToolResultText(body)
	reply.StructuredContent = structured
	reply.IsError = !structured.OK
	reply.Meta = &mcp.Meta{AdditionalFields: map[string]any{"httpStatus": status}}
	return reply
}

func actionCodeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "request_rejected"
	case http.StatusUnauthorized:
		return "unauthenticated"
	case http.StatusForbidden:
		return "permission_denied"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusRequestEntityTooLarge:
		return "payload_too_large"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusServiceUnavailable:
		return "unavailable"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "timeout"
	default:
		return "internal_error"
	}
}
