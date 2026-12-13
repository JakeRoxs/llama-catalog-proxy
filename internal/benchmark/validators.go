package benchmark

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

type ValidatorKind string

const (
	ValidatorExactString      ValidatorKind = "exact_string"
	ValidatorNumericTolerance ValidatorKind = "numeric_tolerance"
	ValidatorJSONFields       ValidatorKind = "json_fields"
	ValidatorToolCall         ValidatorKind = "tool_call"
)

type JSONFieldType string

const (
	JSONFieldString  JSONFieldType = "string"
	JSONFieldNumber  JSONFieldType = "number"
	JSONFieldBoolean JSONFieldType = "boolean"
	JSONFieldObject  JSONFieldType = "object"
	JSONFieldArray   JSONFieldType = "array"
)

// JSONFieldExpectation declares one required JSON path and its expected type.
// ExpectedJSON, when nonempty, is a JSON-encoded exact value; raw generated
// output is never returned in ValidationOutcome.
type JSONFieldExpectation struct {
	Path         string        `json:"path"`
	Type         JSONFieldType `json:"type"`
	ExpectedJSON string        `json:"expected_json,omitempty"`
}

type ToolArgumentExpectation struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ValidatorSpec is typed, bounded validation intent. Expected values remain
// transient workload configuration and must not be copied into run reports.
type ValidatorSpec struct {
	Kind              ValidatorKind             `json:"kind"`
	Exact             string                    `json:"exact,omitempty"`
	NumericTarget     float64                   `json:"numeric_target,omitempty"`
	NumericTolerance  float64                   `json:"numeric_tolerance,omitempty"`
	JSONFields        []JSONFieldExpectation    `json:"json_fields,omitempty"`
	SameRecordIDPaths []string                  `json:"same_record_id_paths,omitempty"`
	ToolName          string                    `json:"tool_name,omitempty"`
	ToolArguments     []ToolArgumentExpectation `json:"tool_arguments,omitempty"`
}

type ValidationOutcome struct {
	Kind       ValidatorKind     `json:"kind"`
	Status     CorrectnessStatus `json:"status"`
	ErrorClass string            `json:"error_class,omitempty"`
}

// ValidationSummary fixes the expected denominator before inference begins.
// Attempted and completed checks are reported independently so transport
// failures cannot make the expected-check count shrink.
type ValidationSummary struct {
	ExpectedChecks     int `json:"expected_checks"`
	AttemptedChecks    int `json:"attempted_checks"`
	CompletedChecks    int `json:"completed_checks"`
	PassedChecks       int `json:"passed_checks"`
	FailedChecks       int `json:"failed_checks"`
	NotEvaluatedChecks int `json:"not_evaluated_checks"`
}

const (
	MaxValidationResponseBytes = 64 << 10
	MaxValidationJSONFields    = 16
	MaxValidationToolArguments = 16
	MaxValidationJSONDepth     = 8
)

func EvaluateWorkloadValidator(spec ValidatorSpec, content string, calls []toolCall) ValidationOutcome {
	outcome := ValidationOutcome{Kind: spec.Kind, Status: CorrectnessFailed}
	if len(content) > MaxValidationResponseBytes {
		outcome.ErrorClass = "validation_response_too_large"
		return outcome
	}
	switch spec.Kind {
	case ValidatorExactString:
		return validateExactString(spec, content)
	case ValidatorNumericTolerance:
		return validateNumericTolerance(spec, content)
	case ValidatorJSONFields:
		valid, class := validateJSONFields(spec, content)
		if valid {
			outcome.Status = CorrectnessPassed
		} else {
			outcome.ErrorClass = class
		}
	case ValidatorToolCall:
		if validateToolCall(spec, calls) {
			outcome.Status = CorrectnessPassed
		} else {
			outcome.ErrorClass = "invalid_tool_call"
		}
	default:
		outcome.Status = CorrectnessNotEvaluated
		outcome.ErrorClass = "unsupported_validator"
	}
	return outcome
}

func validateExactString(spec ValidatorSpec, content string) ValidationOutcome {
	outcome := ValidationOutcome{Kind: spec.Kind, Status: CorrectnessFailed}
	if spec.Exact != "" && len(spec.Exact) <= 1024 &&
		utf8.ValidString(content) && strings.TrimSpace(content) == spec.Exact {
		outcome.Status = CorrectnessPassed
	} else {
		outcome.ErrorClass = "correctness_mismatch"
	}
	return outcome
}

func validateNumericTolerance(spec ValidatorSpec, content string) ValidationOutcome {
	outcome := ValidationOutcome{Kind: spec.Kind, Status: CorrectnessFailed}
	value, err := strconv.ParseFloat(strings.TrimSpace(content), 64)
	if err == nil && finiteNumber(spec.NumericTarget) && finiteNumber(spec.NumericTolerance) &&
		spec.NumericTolerance >= 0 && math.Abs(value-spec.NumericTarget) <= spec.NumericTolerance {
		outcome.Status = CorrectnessPassed
	} else {
		outcome.ErrorClass = "numeric_validation_failed"
	}
	return outcome
}

func validateJSONFields(spec ValidatorSpec, content string) (bool, string) {
	if len(content) > MaxValidationResponseBytes || !utf8.ValidString(content) ||
		len(spec.JSONFields) == 0 || len(spec.JSONFields) > MaxValidationJSONFields ||
		len(spec.SameRecordIDPaths) > MaxValidationJSONFields {
		return false, "json_validation_failed"
	}
	document, ok := decodeSingleJSONDocument(content)
	if !ok {
		return false, "json_validation_failed"
	}
	seenFields := make(map[string]bool, len(spec.JSONFields))
	for _, field := range spec.JSONFields {
		if !validateJSONField(document, field, seenFields) {
			return false, "json_validation_failed"
		}
	}
	if !sameJSONRecordGroup(document, spec.SameRecordIDPaths) {
		return false, "inconsistent_record_group"
	}
	return true, ""
}

func decodeSingleJSONDocument(content string) (any, bool) {
	var document any
	decoder := json.NewDecoder(strings.NewReader(content))
	decoder.UseNumber()
	if decoder.Decode(&document) != nil {
		return nil, false
	}
	var trailing any
	return document, decoder.Decode(&trailing) == io.EOF
}

func validateJSONField(document any, field JSONFieldExpectation, seen map[string]bool) bool {
	if !validJSONPath(field.Path) || seen[field.Path] || len(field.ExpectedJSON) > 1024 {
		return false
	}
	seen[field.Path] = true
	value, ok := jsonPathValue(document, field.Path)
	if !ok || !matchesJSONFieldType(value, field.Type) {
		return false
	}
	return field.ExpectedJSON == "" || jsonFieldMatchesExpected(value, field.ExpectedJSON)
}

func jsonFieldMatchesExpected(value any, expectedJSON string) bool {
	expectedDecoder := json.NewDecoder(strings.NewReader(expectedJSON))
	expectedDecoder.UseNumber()
	var expected any
	if expectedDecoder.Decode(&expected) != nil || !jsonValuesEqual(value, expected) {
		return false
	}
	var extra any
	return expectedDecoder.Decode(&extra) == io.EOF
}

func validateToolCall(spec ValidatorSpec, calls []toolCall) bool {
	if len(calls) != 1 || spec.ToolName == "" || len(spec.ToolName) > 128 ||
		len(spec.ToolArguments) > MaxValidationToolArguments {
		return false
	}
	call := calls[0]
	if call.Type != "function" || call.Function.Name != spec.ToolName ||
		call.ID == "" || len(call.ID) > 128 || strings.ContainsAny(call.ID, "\r\n\x00") ||
		len(call.Function.Arguments) > 1024 || !utf8.ValidString(call.Function.Arguments) {
		return false
	}
	var arguments map[string]json.RawMessage
	if json.Unmarshal([]byte(call.Function.Arguments), &arguments) != nil || arguments == nil {
		return false
	}
	for _, expected := range spec.ToolArguments {
		if expected.Name == "" || len(expected.Name) > 64 || len(expected.Value) > 512 {
			return false
		}
		var value string
		raw, ok := arguments[expected.Name]
		if !ok || json.Unmarshal(raw, &value) != nil || value != expected.Value {
			return false
		}
	}
	return len(spec.ToolArguments) > 0
}

func sameJSONRecordGroup(document any, paths []string) bool {
	if len(paths) == 0 {
		return true
	}
	var expected string
	for i, path := range paths {
		if !validJSONPath(path) {
			return false
		}
		value, ok := jsonPathValue(document, path)
		recordID, valid := value.(string)
		if !ok || !valid || recordID == "" || len(recordID) > 128 {
			return false
		}
		if i == 0 {
			expected = recordID
		} else if recordID != expected {
			return false
		}
	}
	return true
}

func validJSONPath(path string) bool {
	if len(path) == 0 || len(path) > 256 {
		return false
	}
	parts := strings.Split(path, ".")
	if len(parts) > MaxValidationJSONDepth {
		return false
	}
	for _, part := range parts {
		if !validJSONPathPart(part) {
			return false
		}
	}
	return true
}

func validJSONPathPart(part string) bool {
	if part == "" || len(part) > 64 {
		return false
	}
	for _, c := range part {
		if !(c == '_' || c == '-' || c >= 'a' && c <= 'z' ||
			c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func jsonPathValue(document any, path string) (any, bool) {
	current := document
	for _, part := range strings.Split(path, ".") {
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = object[part]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func matchesJSONFieldType(value any, fieldType JSONFieldType) bool {
	switch fieldType {
	case JSONFieldString:
		_, ok := value.(string)
		return ok
	case JSONFieldNumber:
		_, ok := value.(json.Number)
		return ok
	case JSONFieldBoolean:
		_, ok := value.(bool)
		return ok
	case JSONFieldObject:
		_, ok := value.(map[string]any)
		return ok
	case JSONFieldArray:
		_, ok := value.([]any)
		return ok
	default:
		return false
	}
}

func jsonValuesEqual(left, right any) bool {
	leftBytes, leftErr := json.Marshal(left)
	rightBytes, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftBytes, rightBytes)
}

func finiteNumber(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func expectedValidationChecks(config RequestedConfiguration, skips []WorkloadSkip) int {
	skipped := make(map[string]bool, len(skips))
	for _, skip := range skips {
		skipped[skip.Workload] = true
	}
	expected := 0
	for _, spec := range config.workloadSpecs() {
		if skipped[spec.Name] {
			continue
		}
		if descriptor, ok := WorkloadDescriptorFor(spec.Name); ok {
			expected += descriptor.ValidatorCount * config.Repetitions
		}
	}
	return expected
}

func workloadValidatorCount(name string) int {
	descriptor, ok := WorkloadDescriptorFor(name)
	if !ok {
		return 0
	}
	return descriptor.ValidatorCount
}

func validValidatorKind(kind ValidatorKind) bool {
	switch kind {
	case ValidatorExactString, ValidatorNumericTolerance, ValidatorJSONFields, ValidatorToolCall:
		return true
	default:
		return false
	}
}

func validValidationErrorClass(class string, status CorrectnessStatus) bool {
	if status == CorrectnessPassed {
		return class == ""
	}
	switch class {
	case "correctness_mismatch", "numeric_validation_failed", "json_validation_failed",
		"inconsistent_record_group", "invalid_tool_call", "unexpected_tool_output",
		"validation_response_too_large":
		return true
	default:
		return false
	}
}

func finalizeValidationSummary(record *RunRecord) {
	if record.Validation == nil {
		return
	}
	summary := record.Validation
	summary.AttemptedChecks = 0
	summary.CompletedChecks = 0
	summary.PassedChecks = 0
	summary.FailedChecks = 0
	for _, workload := range record.Workloads {
		for _, sample := range workload.Samples {
			summary.AttemptedChecks += sample.ValidationChecksAttempted
			for _, check := range sample.ValidationChecks {
				summary.CompletedChecks++
				switch check.Status {
				case CorrectnessPassed:
					summary.PassedChecks++
				case CorrectnessFailed:
					summary.FailedChecks++
				}
			}
		}
	}
	summary.NotEvaluatedChecks = summary.ExpectedChecks - summary.CompletedChecks
}

func recordValidationOutcome(sample *SampleResult, outcome ValidationOutcome) {
	sample.ValidationChecks = append(sample.ValidationChecks, outcome)
	if outcome.Status == CorrectnessFailed {
		sample.Correctness = CorrectnessFailed
		if sample.ErrorClass == "" && outcome.ErrorClass != "" {
			sample.ErrorClass = outcome.ErrorClass
		}
		return
	}
	if outcome.Status != CorrectnessPassed || len(sample.ValidationChecks) < sample.ValidationChecksExpected {
		return
	}
	for _, check := range sample.ValidationChecks {
		if check.Status != CorrectnessPassed {
			return
		}
	}
	sample.Correctness = CorrectnessPassed
}
