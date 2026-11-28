package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modeldiagnostics"
)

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
