package data

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestParseUncertaintyTrigger(t *testing.T) {
	valid := []struct {
		expression string
		want       []uncertaintyBound
	}{
		{"> 0.65", []uncertaintyBound{{">", 0.65}}},
		{"  <= 1  ", []uncertaintyBound{{"<=", 1}}},
		{"== 0.5", []uncertaintyBound{{"==", 0.5}}},
		{">= 0.45 and <= 0.65", []uncertaintyBound{{">=", 0.45}, {"<=", 0.65}}},
		{"> 0.2 and < 0.8", []uncertaintyBound{{">", 0.2}, {"<", 0.8}}},
		{"< 0.8 and > 0.2", []uncertaintyBound{{"<", 0.8}, {">", 0.2}}},
		{">= 0.5 and <= 0.5", []uncertaintyBound{{">=", 0.5}, {"<=", 0.5}}},
		{">= 0   and   <= 1", []uncertaintyBound{{">=", 0}, {"<=", 1}}},
	}
	for _, tc := range valid {
		got, err := parseUncertaintyTrigger(tc.expression)
		if err != nil {
			t.Errorf("parseUncertaintyTrigger(%q) error: %v", tc.expression, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseUncertaintyTrigger(%q) = %v, want %v", tc.expression, got, tc.want)
		}
	}

	rejected := []struct {
		expression string
		wantErr    string
	}{
		{"", "one comparison"},
		{"and", "one comparison"},
		{"> 0.2 and", "one comparison"},
		{"and < 0.8", "one comparison"},
		{"> 0.2 and and < 0.8", "one comparison"},
		{"> 0.1 and < 0.5 and < 0.9", "one comparison"},
		{">=0 and<=1", "must compare with a number"},
		{"0.5", "must begin with"},
		{"> 1.5", "from 0 through 1"},
		{"< -0.1", "from 0 through 1"},
		{"> NaN", "finite number"},
		{"< Inf", "finite number"},
		{"> 0.2 and < 1.5", "from 0 through 1"},
		{"> NaN and < 0.8", "finite number"},
		{"> 0.2 and > 0.8", "lower bound"},
		{"< 0.2 and <= 0.8", "lower bound"},
		{"== 0.5 and < 0.8", "lower bound"},
		{"> 0.2 and == 0.8", "lower bound"},
		{">= 0.65 and <= 0.45", "must not exceed"},
		{"< 0.2 and > 0.8", "must not exceed"},
		{"> 0.5 and < 0.5", "is empty"},
		{">= 0.5 and < 0.5", "is empty"},
		{"> 0.2 AND < 0.8", "must compare with a number"},
	}
	for _, tc := range rejected {
		_, err := parseUncertaintyTrigger(tc.expression)
		if err == nil {
			t.Errorf("parseUncertaintyTrigger(%q) accepted", tc.expression)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("parseUncertaintyTrigger(%q) error %q, want it to mention %q", tc.expression, err, tc.wantErr)
		}
	}
}

func uncertaintyCampaignYAML(expression string) []byte {
	return []byte(fmt.Sprintf(`version: 1
name: uncertainty-range
sources: [{telemetry: true}]
capture:
  buffer: 1s
  after_trigger: 1s
  triggers:
    - event: emergency_stop
    - model.uncertainty: %q
upload: {when: wifi}
export: {annotation: cvat}
`, expression))
}

func TestValidateUncertaintyRangeNamesTriggerIndex(t *testing.T) {
	for _, expression := range []string{">= 0.45 and <= 0.65", "> 0.2 and < 0.8", "> 0.65"} {
		if _, err := ParseCampaign(uncertaintyCampaignYAML(expression)); err != nil {
			t.Errorf("valid trigger %q rejected: %v", expression, err)
		}
	}
	for _, expression := range []string{
		"> 0.2 and > 0.8",
		">= 0.65 and <= 0.45",
		"> 0.1 and < 0.5 and < 0.9",
		"> 0.2 and < 1.5",
		"> 0.2 and",
	} {
		_, err := ParseCampaign(uncertaintyCampaignYAML(expression))
		if err == nil {
			t.Errorf("invalid trigger %q accepted", expression)
			continue
		}
		if !strings.Contains(err.Error(), "capture.triggers[1]") {
			t.Errorf("invalid trigger %q error %q does not name capture.triggers[1]", expression, err)
		}
	}
}

func TestMatchUncertaintyRange(t *testing.T) {
	cases := []struct {
		expression string
		value      float64
		want       bool
	}{
		// Inclusive range.
		{">= 0.45 and <= 0.65", 0.55, true},
		{">= 0.45 and <= 0.65", 0.45, true},
		{">= 0.45 and <= 0.65", 0.65, true},
		{">= 0.45 and <= 0.65", 0.44, false},
		{">= 0.45 and <= 0.65", 0.66, false},
		// Exclusive range.
		{"> 0.2 and < 0.8", 0.5, true},
		{"> 0.2 and < 0.8", 0.2, false},
		{"> 0.2 and < 0.8", 0.8, false},
		{"> 0.2 and < 0.8", 0.1, false},
		{"> 0.2 and < 0.8", 0.9, false},
		// Upper bound written first.
		{"< 0.8 and >= 0.2", 0.2, true},
		{"< 0.8 and >= 0.2", 0.8, false},
		// Single comparison keeps its behaviour.
		{"> 0.65", 0.7, true},
		{"> 0.65", 0.65, false},
	}
	for _, tc := range cases {
		campaign, err := ParseCampaign(uncertaintyCampaignYAML(tc.expression))
		if err != nil {
			t.Fatalf("ParseCampaign(%q): %v", tc.expression, err)
		}
		record := ApplicationRecord{Type: "prediction", Model: "detector", Attributes: map[string]any{"uncertainty": tc.value}}
		reason, description, matched := campaign.Match(record)
		if matched != tc.want {
			t.Errorf("%q with uncertainty %g: matched=%v, want %v", tc.expression, tc.value, matched, tc.want)
			continue
		}
		if !matched {
			continue
		}
		if wantReason := fmt.Sprintf("model_uncertainty:%g", tc.value); reason != wantReason {
			t.Errorf("%q with uncertainty %g: reason %q, want %q", tc.expression, tc.value, reason, wantReason)
		}
		if wantDescription := "model.uncertainty " + tc.expression; description != wantDescription {
			t.Errorf("%q with uncertainty %g: description %q, want %q", tc.expression, tc.value, description, wantDescription)
		}
	}
}
