package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
)

// decodeToolChoiceRequest decodes a benchmark job request body through the
// production decoder with a nil client. The decoder is pure validation and
// normalization; it never contacts the benchmark API, so no network fixture
// is required and any failure below is a pure decode-layer rejection. These
// tests assert only the proxy's request contract; backend tool-choice
// semantics are out of scope.
func decodeToolChoiceRequest(t *testing.T, body string) (benchmark.RunOptions, error) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, benchmarkJobsPath, strings.NewReader(body))
	req.Header.Set(contentTypeHeader, "application/json")
	return decodeBenchmarkJobRequest(req, nil)
}

// TestToolChoiceDecodeAcceptsStandardEnumValues verifies that each of the
// three standard tool-choice values survives decoding into RunOptions
// unchanged.
func TestToolChoiceDecodeAcceptsStandardEnumValues(t *testing.T) {
	for _, choice := range []benchmark.ToolChoiceMode{
		benchmark.ToolChoiceAuto,
		benchmark.ToolChoiceRequired,
		benchmark.ToolChoiceNone,
	} {
		t.Run(string(choice), func(t *testing.T) {
			body := fmt.Sprintf(`{"backend":"local","model":"m","tool_choice":%q}`, string(choice))
			options, err := decodeToolChoiceRequest(t, body)
			if err != nil {
				t.Fatalf("standard-mode tool_choice %q rejected: %v", choice, err)
			}
			if options.ToolChoice != choice {
				t.Fatalf("ToolChoice = %q, want %q", options.ToolChoice, choice)
			}
			if options.WorkloadMode != benchmark.WorkloadStandard {
				t.Fatalf("workload mode = %q, want standard", options.WorkloadMode)
			}
		})
	}
}

// TestToolChoiceDecodeEmptyPreservesServerDefault verifies that an absent,
// empty, or null tool_choice decodes without error and leaves RunOptions
// empty, so the server default is preserved. An empty value is valid in any
// workload mode.
func TestToolChoiceDecodeEmptyPreservesServerDefault(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"omitted", `{"backend":"local","model":"m"}`},
		{"empty string", `{"backend":"local","model":"m","tool_choice":""}`},
		{"null", `{"backend":"local","model":"m","tool_choice":null}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			options, err := decodeToolChoiceRequest(t, c.body)
			if err != nil {
				t.Fatalf("empty tool_choice rejected: %v", err)
			}
			if options.ToolChoice != "" {
				t.Fatalf("ToolChoice = %q, want empty (server default)", options.ToolChoice)
			}
		})
	}
}

// TestToolChoiceDecodeRejectsInvalidStandardValue verifies that a tool_choice
// outside the closed enum fails closed in standard mode. The case-sensitive
// comparison rejects casing variants, and the OpenAI named-function object
// form fails at JSON decode time.
func TestToolChoiceDecodeRejectsInvalidStandardValue(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			"unknown value",
			`{"backend":"local","model":"m","tool_choice":"unknown"}`,
			"invalid tool_choice for workload mode",
		},
		{
			"uppercase casing",
			`{"backend":"local","model":"m","tool_choice":"Auto"}`,
			"invalid tool_choice for workload mode",
		},
		{
			"openai forced function",
			`{"backend":"local","model":"m","tool_choice":"forced"}`,
			"invalid tool_choice for workload mode",
		},
		{
			"named function object",
			`{"backend":"local","model":"m","tool_choice":{"type":"function","function":{"name":"search"}}}`,
			"invalid JSON request",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := decodeToolChoiceRequest(t, c.body)
			if err == nil {
				t.Fatal("invalid tool_choice accepted")
			}
			if err.Error() != c.wantErr {
				t.Fatalf("err = %q, want %q", err.Error(), c.wantErr)
			}
		})
	}
}

// TestToolChoiceDecodeRejectsNonStandardModeValues verifies that tool_choice
// is rejected in every non-standard workload mode even when the value is a
// valid enum member. The guard runs before mode-specific validation, so the
// rejection message is deterministic regardless of other missing fields.
func TestToolChoiceDecodeRejectsNonStandardModeValues(t *testing.T) {
	modes := []struct {
		name  string
		mode  benchmark.WorkloadMode
		extra string
	}{
		{"retrieval", benchmark.WorkloadRetrieval, `"prompt_target_tokens":1000,"needle_position":0.5,"corpus_style":"technical","seed":42`},
		{"generation", benchmark.WorkloadGeneration, ""},
		{"stress", benchmark.WorkloadStress, `"allow_stress_workload":true`},
		{"cache sequence", benchmark.WorkloadCacheSequence, ""},
		{"vision", benchmark.WorkloadVision, `"allow_unknown_vision_capability":true`},
	}
	for _, mode := range modes {
		for _, choice := range []benchmark.ToolChoiceMode{
			benchmark.ToolChoiceAuto,
			benchmark.ToolChoiceRequired,
			benchmark.ToolChoiceNone,
		} {
			t.Run(mode.name+"/"+string(choice), func(t *testing.T) {
				extra := ""
				if mode.extra != "" {
					extra = "," + mode.extra
				}
				body := fmt.Sprintf(`{"backend":"local","model":"m","workload_mode":%q,"tool_choice":%q%s}`,
					string(mode.mode), string(choice), extra)
				options, err := decodeToolChoiceRequest(t, body)
				if err == nil {
					t.Fatalf("tool_choice %q accepted in %s mode", choice, mode.name)
				}
				if err.Error() != "invalid tool_choice for workload mode" {
					t.Fatalf("err = %q, want %q", err.Error(), "invalid tool_choice for workload mode")
				}
				if options.ToolChoice != "" {
					t.Fatalf("rejected request leaked ToolChoice %q into RunOptions", options.ToolChoice)
				}
			})
		}
	}
}

// TestToolChoiceDecodeEmptyAcceptedInNonStandardMode verifies the inverse
// boundary: an empty tool_choice remains valid in non-standard modes, so
// existing mode requests without tool_choice keep decoding unchanged.
func TestToolChoiceDecodeEmptyAcceptedInNonStandardMode(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			"retrieval",
			`{"backend":"local","model":"m","workload_mode":"retrieval","prompt_target_tokens":1000,"needle_position":0.5,"corpus_style":"technical","seed":42}`,
		},
		{
			"vision",
			`{"backend":"local","model":"m","workload_mode":"vision","allow_unknown_vision_capability":true}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			options, err := decodeToolChoiceRequest(t, c.body)
			if err != nil {
				t.Fatalf("%s mode without tool_choice rejected: %v", c.name, err)
			}
			if options.ToolChoice != "" {
				t.Fatalf("ToolChoice = %q, want empty", options.ToolChoice)
			}
		})
	}
}
