package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modeldiagnostics"
)

func TestToolChoiceCLIIsBoundedToStandardMode(t *testing.T) {
	base := []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1"}
	for _, choice := range []string{"auto", "required", "none"} {
		args := append(append([]string(nil), base...), "--tool-choice="+choice)
		parsed, err := parseRunCommandOptions(args)
		if err != nil || string(parsed.toolChoice) != choice {
			t.Fatalf("choice %q parsed=%+v err=%v", choice, parsed, err)
		}
	}
	for _, test := range []struct {
		args []string
		want string
	}{
		{args: []string{"--tool-choice=unknown"}, want: "--tool-choice must be auto, required, or none"},
		{args: []string{"--workload-mode=generation", "--tool-choice=auto"}, want: "--tool-choice is only supported in standard workload mode"},
	} {
		args := append(append([]string(nil), base...), test.args...)
		if _, err := parseRunCommandOptions(args); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("args %v error=%v, want %q", args, err, test.want)
		}
	}
}

// testWorkloads mirrors internal/benchmark/syntheticWorkloads so that test
// records built here pass RunRecord validation. Kept explicit so the CLI tests
// do not depend on unexported benchmark package symbols.
var testWorkloads = []struct {
	name            string
	category        string
	version         string
	reasoningEffort string
}{
	{"tool_round_trip", "tool_behavior", "1", ""},
	{"reasoning_control_low", "reasoning_control", "1", "low"},
	{"reasoning_control_high", "reasoning_control", "1", "high"},
	{"literal_closing_tag", "literal_text", "1", ""},
	{"system_defaults", "system_default", "1", ""},
	{"fenced_examples", "fenced_example", "1", ""},
}

// commandErrorCase describes one invalid-argument scenario for a benchmark
// CLI command. The env field is optional: cases that do not need environment
// overrides simply leave it nil.
type commandErrorCase struct {
	name string
	args []string
	env  map[string]string
	want string
}

// assertCommandValidationErrors runs each case through cmd and asserts that
// every case returns a non-nil error containing tt.want. Per-case subtests
// are preserved so failures identify the invalid input. The cmdName argument
// keeps the original failure-message wording intact.
func assertCommandValidationErrors(t *testing.T, cmdName string, cmd func(args []string) error, cases []commandErrorCase) {
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			err := cmd(tt.args)
			if err == nil {
				t.Fatalf("%s(%v) succeeded, want error containing %q", cmdName, tt.args, tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("%s(%v) error = %v, want substring %q", cmdName, tt.args, err, tt.want)
			}
		})
	}
}

func TestExecuteDispatch(t *testing.T) {
	if err := execute([]string{}); err == nil || !strings.Contains(err.Error(), "expected run or compare subcommand") {
		t.Fatalf("execute([]) = %v, want subcommand error", err)
	}
	if err := execute([]string{"bogus"}); err == nil || !strings.Contains(err.Error(), "expected run or compare subcommand") {
		t.Fatalf("execute([bogus]) = %v, want subcommand error", err)
	}
	if err := execute([]string{"run"}); err == nil || !strings.Contains(err.Error(), "allow-active-inference-interference") {
		t.Fatalf("execute([run]) = %v, want opt-in error", err)
	}
	if err := execute([]string{"compare"}); err == nil || !strings.Contains(err.Error(), "compare requires --baseline and --candidate run IDs") {
		t.Fatalf("execute([compare]) = %v, want compare error", err)
	}
}

func TestRunCommandValidationErrors(t *testing.T) {
	tests := []commandErrorCase{
		{
			name: "missing opt-in",
			args: []string{},
			want: "live benchmark requires --allow-active-inference-interference",
		},
		{
			name: "missing endpoint",
			args: []string{"--allow-active-inference-interference"},
			env:  map[string]string{"LLAMA_CATALOG_DIAGNOSTICS_URL": ""},
			want: "set --endpoint or LLAMA_CATALOG_DIAGNOSTICS_URL",
		},
		{
			name: "repetitions zero",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--repetitions=0"},
			want: "must be positive",
		},
		{
			name: "max output zero",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--max-output-tokens=0"},
			want: "must be positive",
		},
		{
			name: "token budget zero",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--token-budget=0"},
			want: "must be positive",
		},
		{
			name: "time budget zero",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--time-budget=0"},
			want: "must be positive",
		},
		{
			name: "invalid cache state",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--cache-state=broken"},
			want: "cache state must be unknown, warm, or cold",
		},
		{
			name: "invalid workload mode",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--workload-mode=future"},
			want: "workload mode must be standard, retrieval, generation, stress, cache-sequence, or vision",
		},
		{
			name: "vision requires unknown capability acknowledgement",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--workload-mode=vision"},
			want: "vision mode requires --allow-unknown-vision-capability",
		},
		{
			name: "vision rejects streaming",
			args: []string{"--allow-active-inference-interference", "--allow-unknown-vision-capability", "--endpoint=http://127.0.0.1:1", "--workload-mode=vision", "--stream"},
			want: "vision mode does not support --stream",
		},
		{
			name: "vision rejects output above bound",
			args: []string{"--allow-active-inference-interference", "--allow-unknown-vision-capability", "--endpoint=http://127.0.0.1:1", "--workload-mode=vision", "--max-output-tokens=33"},
			want: "vision output limit must not exceed 32 tokens",
		},
		{
			name: "stress mode requires additional acknowledgement",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--workload-mode=stress"},
			want: "stress workload requires --allow-stress-workload",
		},
		{
			name: "stress acknowledgement only applies to stress mode",
			args: []string{"--allow-active-inference-interference", "--allow-stress-workload", "--endpoint=http://127.0.0.1:1"},
			want: "--allow-stress-workload requires --workload-mode=stress",
		},
		{
			name: "stress repetitions cannot be overridden",
			args: []string{"--allow-active-inference-interference", "--allow-stress-workload", "--endpoint=http://127.0.0.1:1", "--workload-mode=stress", "--repetitions=2"},
			want: "stress workload uses a fixed repetition count",
		},
		{
			name: "cache sequence repetitions cannot be overridden",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--workload-mode=cache-sequence", "--repetitions=2"},
			want: "cache sequence uses a fixed repetition count",
		},
		{
			name: "retrieval option in standard mode",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--seed=12"},
			env:  map[string]string{"LLAMA_CATALOG_DIAGNOSTICS_API_KEY": "test-key"},
			want: "retrieval settings require --workload-mode=retrieval",
		},
		{
			name: "retrieval mode requires all settings",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--workload-mode=retrieval"},
			env:  map[string]string{"LLAMA_CATALOG_DIAGNOSTICS_API_KEY": "test-key"},
			want: "--seed is required in retrieval mode",
		},
		{
			name: "retrieval mode requires corpus",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--workload-mode=retrieval", "--seed=1", "--prompt-target-tokens=256", "--needle-position=0.5"},
			env:  map[string]string{"LLAMA_CATALOG_DIAGNOSTICS_API_KEY": "test-key"},
			want: "--corpus-style is required in retrieval mode",
		},
		{
			name: "retrieval mode requires target",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--workload-mode=retrieval", "--seed=1", "--corpus-style=mixed", "--needle-position=0.5"},
			env:  map[string]string{"LLAMA_CATALOG_DIAGNOSTICS_API_KEY": "test-key"},
			want: "--prompt-target-tokens is required in retrieval mode",
		},
		{
			name: "retrieval mode requires position",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "--workload-mode=retrieval", "--seed=1", "--corpus-style=mixed", "--prompt-target-tokens=256"},
			env:  map[string]string{"LLAMA_CATALOG_DIAGNOSTICS_API_KEY": "test-key"},
			want: "--needle-position is required in retrieval mode",
		},
		{
			name: "positional arguments",
			args: []string{"--allow-active-inference-interference", "--endpoint=http://127.0.0.1:1", "extra"},
			want: "unexpected positional arguments",
		},
		{
			name: "public endpoint rejected",
			args: []string{"--allow-active-inference-interference", "--endpoint=https://example.com"},
			env:  map[string]string{"LLAMA_CATALOG_DIAGNOSTICS_API_KEY": "test-key"},
			want: "endpoint must use a loopback or private-network IP address",
		},
	}
	assertCommandValidationErrors(t, "runCommand", runCommand, tests)
}

func TestParseVisionRunOptionsRequireAcknowledgementAndPinBounds(t *testing.T) {
	options, err := parseRunCommandOptions([]string{
		"--allow-active-inference-interference",
		"--allow-unknown-vision-capability",
		"--endpoint=http://127.0.0.1:1",
		"--workload-mode=vision",
		"--max-output-tokens=24",
	})
	if err != nil {
		t.Fatal(err)
	}
	if options.workloadMode != benchmark.WorkloadVision || !options.allowUnknownVision ||
		options.repetitions != 1 || options.maxOutput != 24 {
		t.Fatalf("vision CLI options = %+v", options)
	}
	if _, err := parseRunCommandOptions([]string{
		"--allow-active-inference-interference",
		"--allow-unknown-vision-capability",
		"--endpoint=http://127.0.0.1:1",
	}); err == nil || !strings.Contains(err.Error(), "requires --workload-mode=vision") {
		t.Fatalf("vision capability acknowledgement outside vision mode: %v", err)
	}
}

// TestVisionRunDefaultsPinSingleRequestAndBoundedOutput verifies the vision
// defaults: exactly one request and a 32-token output cap, with no streaming.
func TestVisionRunDefaultsPinSingleRequestAndBoundedOutput(t *testing.T) {
	options, err := parseRunCommandOptions([]string{
		"--allow-active-inference-interference",
		"--allow-unknown-vision-capability",
		"--endpoint=http://127.0.0.1:1",
		"--workload-mode=vision",
	})
	if err != nil {
		t.Fatalf("valid vision invocation rejected: %v", err)
	}
	if options.workloadMode != benchmark.WorkloadVision {
		t.Fatalf("workload mode = %q, want %q", options.workloadMode, benchmark.WorkloadVision)
	}
	if options.repetitions != 1 {
		t.Fatalf("repetitions = %d, want 1 (pinned server-side)", options.repetitions)
	}
	if options.maxOutput != benchmark.MaxVisionOutputTokens {
		t.Fatalf("max output = %d, want %d (pinned default)", options.maxOutput, benchmark.MaxVisionOutputTokens)
	}
	if options.streaming {
		t.Fatal("vision defaults must not enable streaming")
	}
	if !options.allowUnknownVision {
		t.Fatal("acknowledgement flag not recorded")
	}
}

// TestVisionRunRejectsRepetitionsOverride verifies that an explicit
// --repetitions flag is rejected in vision mode, before any client creation.
func TestVisionRunRejectsRepetitionsOverride(t *testing.T) {
	_, err := parseRunCommandOptions([]string{
		"--allow-active-inference-interference",
		"--allow-unknown-vision-capability",
		"--endpoint=http://127.0.0.1:1",
		"--workload-mode=vision",
		"--repetitions=2",
	})
	if err == nil || !strings.Contains(err.Error(), "vision workload uses exactly one request; do not set --repetitions") {
		t.Fatalf("repetitions override not rejected: err=%v", err)
	}
}

// TestVisionRunRejectsExplicitOutputAboveBound verifies that an explicit
// --max-output-tokens value above the vision bound is rejected at parse time.
func TestVisionRunRejectsExplicitOutputAboveBound(t *testing.T) {
	_, err := parseRunCommandOptions([]string{
		"--allow-active-inference-interference",
		"--allow-unknown-vision-capability",
		"--endpoint=http://127.0.0.1:1",
		"--workload-mode=vision",
		"--max-output-tokens=33",
	})
	if err == nil || !strings.Contains(err.Error(), "vision output limit must not exceed 32 tokens") {
		t.Fatalf("output cap above bound not rejected: err=%v", err)
	}
}

func TestRunCommandStandardModeRemainsDefault(t *testing.T) {
	options, err := parseRunCommandOptions([]string{
		"--endpoint=http://127.0.0.1:1",
		"--allow-active-inference-interference",
	})
	if err != nil {
		t.Fatal(err)
	}
	if options.workloadMode != benchmark.WorkloadStandard || options.retrieval != nil {
		t.Fatalf("default mode/options = %q/%+v, want standard without retrieval settings", options.workloadMode, options.retrieval)
	}
	if len(options.workloadSkips) != 0 {
		t.Fatalf("workloadSkips = %v, want empty when no skip flag is present", options.workloadSkips)
	}
	if options.streaming {
		t.Fatal("streaming must remain disabled by default")
	}
}

func TestRunCommandStreamingOptIn(t *testing.T) {
	options, err := parseRunCommandOptions([]string{
		"--endpoint=http://127.0.0.1:1",
		"--allow-active-inference-interference",
		"--stream",
	})
	if err != nil || !options.streaming {
		t.Fatalf("stream opt-in = %v, err=%v", options.streaming, err)
	}
}

func TestRunCommandWorkloadSkipValidParsing(t *testing.T) {
	options, err := parseRunCommandOptions([]string{
		"--endpoint=http://127.0.0.1:1",
		"--allow-active-inference-interference",
		"--workload-skip=tool_round_trip:unsupported_workload:operator declared no tool support in configured metadata",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(options.workloadSkips) != 1 {
		t.Fatalf("workloadSkips = %v, want exactly one entry", options.workloadSkips)
	}
	skip := options.workloadSkips[0]
	if skip.Workload != "tool_round_trip" || skip.Reason != benchmark.SkipReasonUnsupportedWorkload ||
		skip.Evidence != "operator declared no tool support in configured metadata" {
		t.Fatalf("skip = %+v, want tool_round_trip/unsupported_workload/declared evidence", skip)
	}
}

func TestRunCommandWorkloadSkipMultipleDistinctEntries(t *testing.T) {
	options, err := parseRunCommandOptions([]string{
		"--endpoint=http://127.0.0.1:1",
		"--allow-active-inference-interference",
		"--workload-skip=tool_round_trip:unsupported_workload:no tool support",
		"--workload-skip=system_defaults:operator_excluded:operator excluded: deliberate; not inference",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(options.workloadSkips) != 2 {
		t.Fatalf("workloadSkips = %v, want two entries", options.workloadSkips)
	}
	if options.workloadSkips[1].Evidence != "operator excluded: deliberate; not inference" {
		t.Fatalf("evidence was truncated at a delimiter: %q", options.workloadSkips[1].Evidence)
	}
	if options.workloadSkips[1].Reason != benchmark.SkipReasonOperatorExcluded {
		t.Fatalf("second skip reason = %q, want operator_excluded", options.workloadSkips[1].Reason)
	}
}

func TestRunCommandWorkloadSkipValidationErrors(t *testing.T) {
	base := []string{
		"--endpoint=http://127.0.0.1:1",
		"--allow-active-inference-interference",
	}
	cases := []struct {
		name  string
		extra []string
		want  string
	}{
		{
			name:  "malformed format without evidence field",
			extra: []string{"--workload-skip=tool_round_trip:unsupported_workload"},
			want:  "workload skip must be formatted as WORKLOAD:REASON:EVIDENCE",
		},
		{
			name:  "unknown workload",
			extra: []string{"--workload-skip=bogus_workload:unsupported_workload:some evidence"},
			want:  "workload skip names an unknown workload",
		},
		{
			name:  "unknown reason",
			extra: []string{"--workload-skip=tool_round_trip:not_a_reason:some evidence"},
			want:  "workload skip reason must be unsupported_workload or operator_excluded",
		},
		{
			name:  "empty evidence",
			extra: []string{"--workload-skip=tool_round_trip:unsupported_workload:"},
			want:  "workload skip must specify a workload, a reason, and evidence",
		},
		{
			name:  "oversized evidence",
			extra: []string{"--workload-skip=tool_round_trip:unsupported_workload:" + strings.Repeat("x", 257)},
			want:  "workload skip evidence exceeds 256 bytes",
		},
		{
			name:  "invalid UTF-8 evidence",
			extra: []string{"--workload-skip=tool_round_trip:unsupported_workload:bad\xffbyte"},
			want:  "workload skip evidence must be valid UTF-8",
		},
		{
			name: "duplicate workload across entries",
			extra: []string{
				"--workload-skip=tool_round_trip:unsupported_workload:first evidence",
				"--workload-skip=tool_round_trip:operator_excluded:second evidence",
			},
			want: "duplicate workload skip",
		},
		{
			name: "skip with generation mode",
			extra: []string{
				"--workload-mode=generation",
				"--workload-skip=tool_round_trip:unsupported_workload:evidence",
			},
			want: "workload skips are only valid in standard mode",
		},
		{
			name: "skip with cache-sequence mode",
			extra: []string{
				"--workload-mode=cache-sequence",
				"--workload-skip=tool_round_trip:unsupported_workload:evidence",
			},
			want: "workload skips are only valid in standard mode",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			args := append(append([]string{}, base...), tt.extra...)
			_, err := parseRunCommandOptions(args)
			if err == nil {
				t.Fatalf("parseRunCommandOptions(%v) succeeded, want error containing %q", args, tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("parseRunCommandOptions(%v) error = %v, want substring %q", args, err, tt.want)
			}
		})
	}
}

func TestRunCommandWorkloadSkipRejectedBeforeNetwork(t *testing.T) {
	err := runCommandWithDir([]string{
		"--endpoint=http://127.0.0.1:1",
		"--backend=default",
		"--model=test-model",
		"--allow-active-inference-interference",
		"--workload-skip=tool_round_trip:not_a_reason:some evidence",
	}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "workload skip reason must be") {
		t.Fatalf("runCommandWithDir error = %v, want CLI skip validation error (not a network error)", err)
	}
}

func TestRunCommandWorkloadSkipAtBoundAccepted(t *testing.T) {
	evidence := strings.Repeat("e", 256)
	options, err := parseRunCommandOptions([]string{
		"--endpoint=http://127.0.0.1:1",
		"--allow-active-inference-interference",
		"--workload-skip=tool_round_trip:unsupported_workload:" + evidence,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(options.workloadSkips) != 1 || options.workloadSkips[0].Evidence != evidence {
		t.Fatalf("skip = %+v, want 256-byte evidence accepted verbatim", options.workloadSkips)
	}
}

func TestRunCommandStressProfileIsExplicitAndFixed(t *testing.T) {
	options, err := parseRunCommandOptions([]string{
		"--endpoint=http://127.0.0.1:1",
		"--workload-mode=stress",
		"--allow-active-inference-interference",
		"--allow-stress-workload",
	})
	if err != nil {
		t.Fatal(err)
	}
	if options.workloadMode != benchmark.WorkloadStress || !options.allowStress ||
		options.repetitions != benchmark.StressRepetitions {
		t.Fatalf("stress profile options = %+v", options)
	}
}

func TestRunCommandCacheSequenceHasFixedRepetitionCount(t *testing.T) {
	options, err := parseRunCommandOptions([]string{
		"--endpoint=http://127.0.0.1:1",
		"--workload-mode=cache-sequence",
		"--allow-active-inference-interference",
	})
	if err != nil {
		t.Fatal(err)
	}
	if options.workloadMode != benchmark.WorkloadCacheSequence ||
		options.repetitions != benchmark.CacheSequenceRepetitions {
		t.Fatalf("cache sequence options = %+v", options)
	}
}

func TestRunCommandGenerationWritesPrivateReport(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/diagnostics/v1/models":
			now := time.Now().UTC()
			snapshot := modeldiagnostics.ModelSnapshot{
				Identity:  modeldiagnostics.ModelIdentity{PublicID: "test-model", BackendID: "default", LocalID: "test-model"},
				Lifecycle: &modeldiagnostics.ModelLifecycleSnapshot{CurrentState: "ready", Observed: true, ObservedAt: &now},
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []*modeldiagnostics.ModelSnapshot{&snapshot}, "coverage": "complete"})
		case r.URL.Path == "/v1/chat/completions":
			var body struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
				MaxTokens int `json:"max_tokens"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 1 ||
				body.Messages[0].Role != "user" || body.MaxTokens > benchmark.MaxOutputTokens {
				http.Error(w, "invalid generation request", http.StatusBadRequest)
				return
			}
			w.Header().Set("X-Request-ID", fmt.Sprintf("%032x", requests.Add(1)))
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{
				map[string]any{"message": map[string]string{"content": "GENERATION_PRIVATE_RESPONSE"}},
			}})
		case strings.HasPrefix(r.URL.Path, "/diagnostics/v1/requests/"):
			id := strings.TrimPrefix(r.URL.Path, "/diagnostics/v1/requests/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"request_id": id, "backend_id": "default",
				"proxy_observation": map[string]any{
					"transport_outcome": "returned", "generation_outcome": "completed",
					"inspection_state": "full", "predicted_n": 128,
					"predicted_ms": 1000, "first_output_ms": 100,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("LLAMA_CATALOG_DIAGNOSTICS_API_KEY", "test-key")

	reportDir := t.TempDir()
	err := runCommandWithDir([]string{
		"--endpoint=" + server.URL, "--backend=default", "--model=test-model",
		"--workload-mode=generation", "--allow-active-inference-interference",
	}, reportDir)
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("generation requests = %d, want 1", requests.Load())
	}
	entries, err := os.ReadDir(reportDir)
	if err != nil {
		t.Fatal(err)
	}
	var reportPath string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "bench-") && strings.HasSuffix(entry.Name(), ".json") {
			reportPath = filepath.Join(reportDir, entry.Name())
		}
	}
	if reportPath == "" {
		t.Fatal("generation report was not written")
	}
	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var report benchmark.RunRecord
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Requested.WorkloadMode != benchmark.WorkloadGeneration ||
		len(report.Workloads) != 1 || report.Workloads[0].Name != "technical_generation" ||
		report.Workloads[0].Samples[0].Correctness != benchmark.CorrectnessNotEvaluated {
		t.Fatalf("generation report = %+v", report)
	}
	if strings.Contains(string(data), "GENERATION_PRIVATE_RESPONSE") {
		t.Fatal("generation response leaked into persisted report")
	}
}

func serveRetrievalModels(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-key" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	now := time.Now().UTC()
	snapshot := modeldiagnostics.ModelSnapshot{
		Identity: modeldiagnostics.ModelIdentity{
			PublicID: "test-model", BackendID: "default", LocalID: "test-model",
		},
		Lifecycle: &modeldiagnostics.ModelLifecycleSnapshot{
			CurrentState: "ready", Observed: true, ObservedAt: &now,
		},
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"models": []*modeldiagnostics.ModelSnapshot{&snapshot}, "coverage": "complete"})
}

func serveRetrievalCompletion(w http.ResponseWriter, r *http.Request, requests *atomic.Int32, needlePattern *regexp.Regexp) {
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 1 {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	match := needlePattern.FindString(body.Messages[0].Content)
	if match == "" {
		http.Error(w, "retrieval needle not found", http.StatusBadRequest)
		return
	}
	id := fmt.Sprintf("%032x", requests.Add(1))
	w.Header().Set("X-Request-ID", id)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{"message": map[string]string{"content": match}}},
	})
}

func serveRetrievalRequestObservation(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-key" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/diagnostics/v1/requests/")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"request_id": id, "backend_id": "default",
		"proxy_observation": map[string]any{
			"transport_outcome": "returned", "generation_outcome": "completed",
			"inspection_state": "full",
		},
	})
}

func readRetrievalReport(t *testing.T, reportDir string) benchmark.RunRecord {
	t.Helper()
	entries, err := os.ReadDir(reportDir)
	if err != nil {
		t.Fatal(err)
	}
	var reportPath string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") && strings.HasPrefix(entry.Name(), "bench-") {
			reportPath = filepath.Join(reportDir, entry.Name())
		}
	}
	if reportPath == "" {
		t.Fatal("retrieval run report was not written")
	}
	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var report benchmark.RunRecord
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	return report
}

func assertRetrievalReport(t *testing.T, report benchmark.RunRecord) {
	t.Helper()
	if report.Requested.WorkloadMode != benchmark.WorkloadRetrieval ||
		report.Requested.Retrieval == nil ||
		report.Requested.Retrieval.Seed != 12345 ||
		report.Requested.Retrieval.Corpus != "mixed" ||
		report.Requested.Retrieval.TargetTokens != 256 ||
		report.Requested.Retrieval.Position != 0.5 {
		t.Fatalf("retrieval configuration was not recorded: %+v", report.Requested)
	}
	if len(report.Workloads) != 1 || report.Workloads[0].Name != "retrieval" ||
		report.Workloads[0].Samples[0].Correctness != benchmark.CorrectnessPassed {
		t.Fatalf("retrieval result = %+v", report.Workloads)
	}
}

func TestRunCommandRetrievalWritesReport(t *testing.T) {
	var requests atomic.Int32
	needlePattern := regexp.MustCompile(`SYNTH-\d{10}-ZXQ`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/diagnostics/v1/models":
			serveRetrievalModels(w, r)
		case r.URL.Path == "/v1/chat/completions":
			serveRetrievalCompletion(w, r, &requests, needlePattern)
		case strings.HasPrefix(r.URL.Path, "/diagnostics/v1/requests/"):
			serveRetrievalRequestObservation(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("LLAMA_CATALOG_DIAGNOSTICS_API_KEY", "test-key")

	reportDir := t.TempDir()
	err := runCommandWithDir([]string{
		"--endpoint=" + server.URL,
		"--backend=default",
		"--model=test-model",
		"--workload-mode=retrieval",
		"--seed=12345",
		"--corpus-style=mixed",
		"--prompt-target-tokens=256",
		"--needle-position=0.5",
		"--allow-active-inference-interference",
	}, reportDir)
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("chat requests = %d, want 1", requests.Load())
	}

	report := readRetrievalReport(t, reportDir)
	assertRetrievalReport(t, report)
}

func TestRunCommandRetrievalUsesEngineValidationBeforeNetwork(t *testing.T) {
	t.Setenv("LLAMA_CATALOG_DIAGNOSTICS_API_KEY", "test-key")
	err := runCommandWithDir([]string{
		"--endpoint=http://127.0.0.1:1",
		"--backend=default",
		"--model=test-model",
		"--workload-mode=retrieval",
		"--seed=12345",
		"--corpus-style=unknown",
		"--prompt-target-tokens=256",
		"--needle-position=0.5",
		"--allow-active-inference-interference",
	}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "invalid retrieval corpus") {
		t.Fatalf("runCommandWithDir error = %v, want engine retrieval validation error", err)
	}
}

func TestCompareCommandValidationErrors(t *testing.T) {
	tests := []commandErrorCase{
		{
			name: "missing baseline",
			args: []string{"--candidate=bench-00000000000000000000000000000001"},
			want: "compare requires --baseline and --candidate run IDs",
		},
		{
			name: "missing candidate",
			args: []string{"--baseline=bench-00000000000000000000000000000001"},
			want: "compare requires --baseline and --candidate run IDs",
		},
		{
			name: "positional arguments",
			args: []string{"--baseline=bench-00000000000000000000000000000001", "--candidate=bench-00000000000000000000000000000002", "extra"},
			want: "compare requires --baseline and --candidate run IDs",
		},
	}
	assertCommandValidationErrors(t, "compareCommand", compareCommand, tests)
}

func TestCompareCommandWithDirRunNotFound(t *testing.T) {
	dir := t.TempDir()
	id1 := "bench-" + strings.Repeat("0", 31) + "1"
	id2 := "bench-" + strings.Repeat("0", 31) + "2"
	err := compareCommandWithDir(dir, id1, id2)
	if err == nil {
		t.Fatal("expected error for missing runs")
	}
	if !errors.Is(err, benchmark.ErrRunNotFound) {
		t.Fatalf("expected ErrRunNotFound, got %v", err)
	}
}

func TestCompareCommandWithDirSuccess(t *testing.T) {
	dir := t.TempDir()
	id1 := "bench-00000000000000000000000000000001"
	id2 := "bench-00000000000000000000000000000002"
	rec1 := newValidRunRecord(t, id1)
	rec2 := newValidRunRecord(t, id2)
	if _, err := benchmark.WriteRun(dir, rec1); err != nil {
		t.Fatal(err)
	}
	if _, err := benchmark.WriteRun(dir, rec2); err != nil {
		t.Fatal(err)
	}
	if err := compareCommandWithDir(dir, id1, id2); err != nil {
		t.Fatal(err)
	}
	name := "comparison-" + id1 + "-" + id2 + ".json"
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("comparison report not written: %v", err)
	}
	var report benchmark.ComparisonReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.SchemaVersion != benchmark.SchemaVersion {
		t.Fatalf("schema version = %d, want %d", report.SchemaVersion, benchmark.SchemaVersion)
	}
	if report.BaselineRunID != id1 {
		t.Fatalf("baseline run id = %q, want %q", report.BaselineRunID, id1)
	}
	if report.CandidateRunID != id2 {
		t.Fatalf("candidate run id = %q, want %q", report.CandidateRunID, id2)
	}
	if len(report.Workloads) != len(testWorkloads) {
		t.Fatalf("workload count = %d, want %d", len(report.Workloads), len(testWorkloads))
	}
}

func TestReportDirectoryFrom(t *testing.T) {
	t.Run("success excludes output dir", testReportDirectoryFromSuccess)
	t.Run("error cases", testReportDirectoryFromErrorCases)
	t.Run("error when no repository root", testReportDirectoryFromNoRepositoryRoot)
}

// testReportDirectoryFromSuccess verifies that a repository whose .gitignore
// excludes benchmark-runs/ resolves to the default output directory.
func testReportDirectoryFromSuccess(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("benchmark-runs/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := reportDirectoryFrom(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(dir, benchmark.DefaultOutputDir) {
		t.Fatalf("report directory = %q, want %q", got, filepath.Join(dir, benchmark.DefaultOutputDir))
	}
}

// testReportDirectoryFromErrorCases groups the two error scenarios: a
// .gitignore that lacks the benchmark-runs/ rule, and no .gitignore at all.
func testReportDirectoryFromErrorCases(t *testing.T) {
	t.Helper()
	t.Run("missing rule", testReportDirectoryFromMissingRule)
	t.Run("no gitignore", testReportDirectoryFromNoGitignore)
}

// testReportDirectoryFromMissingRule verifies that a repository whose .gitignore
// lacks the benchmark-runs/ rule is rejected.
func testReportDirectoryFromMissingRule(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("# nothing\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := reportDirectoryFrom(dir)
	if err == nil {
		t.Fatal("expected error for missing rule")
	}
	if !strings.Contains(err.Error(), "repository .gitignore must exclude benchmark-runs/") {
		t.Fatalf("error = %v, want repository .gitignore must exclude benchmark-runs/", err)
	}
}

// testReportDirectoryFromNoGitignore verifies that a repository with no
// .gitignore is rejected.
func testReportDirectoryFromNoGitignore(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := reportDirectoryFrom(dir)
	if err == nil {
		t.Fatal("expected error when no .gitignore")
	}
	if !strings.Contains(err.Error(), "repository .gitignore must exclude benchmark-runs/") {
		t.Fatalf("error = %v, want repository .gitignore must exclude benchmark-runs/", err)
	}
}

// testReportDirectoryFromNoRepositoryRoot verifies that a directory without a
// .git repository root is rejected.
func testReportDirectoryFromNoRepositoryRoot(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	_, err := reportDirectoryFrom(dir)
	if err == nil {
		t.Fatal("expected error when no repository root")
	}
	if !strings.Contains(err.Error(), "could not locate the repository root") {
		t.Fatalf("error = %v, want repository root error", err)
	}
}

func TestContainsIgnoreRule(t *testing.T) {
	tests := []struct {
		name     string
		contents string
		rule     string
		want     bool
	}{
		{"exact rule", "benchmark-runs/\n", "benchmark-runs/", true},
		{"rule with comment", "# comment\nbenchmark-runs/\n", "benchmark-runs/", true},
		{"no trailing slash", "benchmark-runs\n", "benchmark-runs/", false},
		{"whitespace trimmed", "  benchmark-runs/  \n", "benchmark-runs/", true},
		{"empty", "", "benchmark-runs/", false},
		{"different rule", "other/\n", "benchmark-runs/", false},
		{"multiple lines", "a/\nbenchmark-runs/\nb/\n", "benchmark-runs/", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containsIgnoreRule(tt.contents, tt.rule); got != tt.want {
				t.Fatalf("containsIgnoreRule(%q, %q) = %v, want %v", tt.contents, tt.rule, got, tt.want)
			}
		})
	}
}

func newValidRunRecord(t *testing.T, runID string) benchmark.RunRecord {
	t.Helper()
	now := time.Now().UTC()
	ready := &benchmark.ModelObservation{
		State: "ready",
		Identity: modeldiagnostics.ModelIdentity{
			PublicID:  "test-model",
			BackendID: "default",
			LocalID:   "test-model",
		},
		Lifecycle: &modeldiagnostics.ModelLifecycleSnapshot{
			CurrentState: "ready",
			Observed:     true,
			ObservedAt:   &now,
		},
		ConfigState: "not_exposed_by_diagnostics_api",
	}
	record := benchmark.RunRecord{
		SchemaVersion:   benchmark.SchemaVersion,
		RunID:           runID,
		WorkloadVersion: benchmark.WorkloadVersion,
		StartedAt:       now,
		CompletedAt:     now.Add(time.Second),
		Status:          benchmark.RunCompleted,
		Requested: benchmark.RequestedConfiguration{
			Backend:       "default",
			Model:         "test-model",
			Temperature:   0,
			TopP:          1,
			MaxOutput:     64,
			Reasoning:     "per_workload",
			CacheState:    benchmark.CacheUnknown,
			CacheEvidence: "declared_unverified",
			Repetitions:   1,
			Concurrency:   1,
			TimeBudget:    "1m0s",
			TokenBudget:   4096,
		},
		OutputTokensReserved: 0,
		ModelBefore:          ready,
		ModelAfter:           ready,
		Limitations:          []string{},
	}
	sample := benchmark.SampleResult{
		Iteration:    1,
		Status:       benchmark.SampleCompleted,
		Correctness:  benchmark.CorrectnessPassed,
		RequestCount: 1,
		InputBytes:   10,
		OutputBytes:  3,
		Requests: []benchmark.RequestMeasurement{
			{
				StartedAt:       now,
				EndedAt:         now.Add(time.Millisecond),
				HTTPStatus:      200,
				RequestBytes:    20,
				PromptBytes:     10,
				ResponseBytes:   30,
				OutputBytes:     3,
				MaxTokens:       1,
				DiagnosticState: "available",
			},
		},
	}
	for _, w := range testWorkloads {
		// Each workload must match syntheticWorkloads[i] metadata and carry
		// exactly one sample so a completed run validates cleanly.
		record.Workloads = append(record.Workloads, benchmark.WorkloadResult{
			Name:            w.name,
			Category:        w.category,
			Version:         w.version,
			ReasoningEffort: w.reasoningEffort,
			Samples:         []benchmark.SampleResult{sample},
		})
		record.OutputTokensReserved++
	}
	return record
}
