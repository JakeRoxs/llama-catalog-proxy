package benchmark

import "testing"

func TestEvaluateExactStringValidator(t *testing.T) {
	spec := ValidatorSpec{Kind: ValidatorExactString, Exact: "EXPECTED"}
	if got := EvaluateWorkloadValidator(spec, " \nEXPECTED\t", nil); got.Status != CorrectnessPassed {
		t.Fatalf("exact match = %+v", got)
	}
	if got := EvaluateWorkloadValidator(spec, "OTHER", nil); got.Status != CorrectnessFailed ||
		got.ErrorClass != "correctness_mismatch" {
		t.Fatalf("exact mismatch = %+v", got)
	}
}

func TestEvaluateNumericToleranceValidator(t *testing.T) {
	spec := ValidatorSpec{Kind: ValidatorNumericTolerance, NumericTarget: 3.14, NumericTolerance: 0.01}
	if got := EvaluateWorkloadValidator(spec, "3.145", nil); got.Status != CorrectnessPassed {
		t.Fatalf("within tolerance = %+v", got)
	}
	for _, response := range []string{"3.2", "NaN", "not numeric"} {
		if got := EvaluateWorkloadValidator(spec, response, nil); got.Status != CorrectnessFailed {
			t.Errorf("response %q unexpectedly passed: %+v", response, got)
		}
	}
}

func TestEvaluateJSONFieldValidatorAndSameRecordConstraints(t *testing.T) {
	spec := ValidatorSpec{
		Kind: ValidatorJSONFields,
		JSONFields: []JSONFieldExpectation{
			{Path: "fields.city", Type: JSONFieldString, ExpectedJSON: `"Paris"`},
			{Path: "count", Type: JSONFieldNumber},
		},
		SameRecordIDPaths: []string{"fields.city_record", "fields.date_record"},
	}
	good := `{"fields":{"city":"Paris","city_record":"rec-1","date_record":"rec-1"},"count":2}`
	if got := EvaluateWorkloadValidator(spec, good, nil); got.Status != CorrectnessPassed {
		t.Fatalf("valid structured response = %+v", got)
	}
	badCases := []string{
		`{"fields":{"city":"Paris","city_record":"rec-1","date_record":"rec-2"},"count":2}`,
		`{"fields":{"city":"London","city_record":"rec-1","date_record":"rec-1"},"count":2}`,
		`{"fields":{"city":"Paris","city_record":"rec-1","date_record":"rec-1"},"count":"2"}`,
		`{"fields":{"city":"Paris","city_record":"rec-1","date_record":"rec-1"},"count":2} {}`,
		`{"fields":{"city":"Paris","city_record":"rec-1"},"count":2}`,
	}
	for _, response := range badCases {
		if got := EvaluateWorkloadValidator(spec, response, nil); got.Status != CorrectnessFailed {
			t.Errorf("invalid structured response unexpectedly passed: %+v", got)
		}
	}
}

func TestEvaluateToolCallValidator(t *testing.T) {
	spec := ValidatorSpec{
		Kind: ValidatorToolCall, ToolName: "lookup",
		ToolArguments: []ToolArgumentExpectation{{Name: "query", Value: "alpha"}},
	}
	valid := []toolCall{{
		ID: "call-1", Type: "function",
		Function: toolFunction{Name: "lookup", Arguments: `{"query":"alpha"}`},
	}}
	if got := EvaluateWorkloadValidator(spec, "", valid); got.Status != CorrectnessPassed {
		t.Fatalf("valid tool call = %+v", got)
	}
	invalid := []toolCall{{
		ID: "call-2", Type: "function",
		Function: toolFunction{Name: "other", Arguments: `{"query":"alpha"}`},
	}}
	if got := EvaluateWorkloadValidator(spec, "", invalid); got.Status != CorrectnessFailed ||
		got.ErrorClass != "invalid_tool_call" {
		t.Fatalf("invalid tool call = %+v", got)
	}
	if got := EvaluateWorkloadValidator(spec, "", append(valid, valid...)); got.Status != CorrectnessFailed {
		t.Fatalf("multiple tool calls passed: %+v", got)
	}
}

func TestWorkloadRegistryDeclaresValidatorsWithoutExpectedAnswers(t *testing.T) {
	descriptors := StandardWorkloadDescriptors()
	if len(descriptors) == 0 {
		t.Fatal("no standard workload descriptors")
	}
	for _, descriptor := range descriptors {
		if descriptor.ValidatorCount < 1 {
			t.Errorf("workload %s has no validator plan", descriptor.Name)
		}
		for i := 0; i < descriptor.ValidatorCount; i++ {
			if descriptor.ValidatorKinds[i] == "" {
				t.Errorf("workload %s has empty validator kind at %d", descriptor.Name, i)
			}
		}
	}
}
