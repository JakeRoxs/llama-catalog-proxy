package benchmark

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWorkloadSkipValidationAcceptsValidSkipRecord(t *testing.T) {
	record := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
	record.Workloads[3].Skipped = &WorkloadSkipRecord{
		Reason:   SkipReasonUnsupportedWorkload,
		Evidence: "configured_workload: tool_echo unsupported",
	}
	record.Workloads[3].Samples = nil
	record.OutputTokensReserved--
	if err := record.Validate(); err != nil {
		t.Fatalf("valid skip record rejected: %v", err)
	}
}

func TestWorkloadSkipValidationRejectsMalformedSkipRecords(t *testing.T) {
	tests := []struct {
		name    string
		skipped *WorkloadSkipRecord
		samples []SampleResult
	}{
		{
			name:    "missing reason",
			skipped: &WorkloadSkipRecord{Evidence: "configured_workload: unsupported"},
			samples: nil,
		},
		{
			name:    "unknown reason",
			skipped: &WorkloadSkipRecord{Reason: SkipReason("unknown_reason"), Evidence: "evidence"},
			samples: nil,
		},
		{
			name:    "missing evidence",
			skipped: &WorkloadSkipRecord{Reason: SkipReasonUnsupportedWorkload},
			samples: nil,
		},
		{
			name:    "unbounded evidence",
			skipped: &WorkloadSkipRecord{Reason: SkipReasonUnsupportedWorkload, Evidence: strings.Repeat("a", 257)},
			samples: nil,
		},
		{
			name:    "invalid utf8 evidence",
			skipped: &WorkloadSkipRecord{Reason: SkipReasonUnsupportedWorkload, Evidence: string([]byte{0xff})},
			samples: nil,
		},
		{
			name:    "skip masquerades with samples",
			skipped: &WorkloadSkipRecord{Reason: SkipReasonUnsupportedWorkload, Evidence: "evidence"},
			samples: []SampleResult{{Iteration: 1, Status: SampleCompleted, Correctness: CorrectnessPassed, RequestCount: 1}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			record := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
			record.Workloads[3].Skipped = test.skipped
			record.Workloads[3].Samples = test.samples
			record.OutputTokensReserved--
			if err := record.Validate(); err == nil {
				t.Fatal("malformed skip record was accepted")
			}
		})
	}
}

func TestCompletedRunRemainsCompletedWithExplicitSkips(t *testing.T) {
	record := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
	record.Workloads[1].Skipped = &WorkloadSkipRecord{
		Reason:   SkipReasonOperatorExcluded,
		Evidence: "operator excluded reasoning_control_low",
	}
	record.Workloads[1].Samples = nil
	record.OutputTokensReserved--
	if record.Status != RunCompleted {
		t.Fatalf("status = %s, want completed", record.Status)
	}
	if err := record.Validate(); err != nil {
		t.Fatalf("completed run with skip was downgraded: %v", err)
	}
}

func TestCompareReportsSkippedCoverageWithZeroExpectedSamples(t *testing.T) {
	baseline := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
	candidate := comparisonRun("bench-00000000000000000000000000000002", 80, CorrectnessPassed, 0.5, 8000)
	baseline.Workloads[3].Skipped = &WorkloadSkipRecord{
		Reason:   SkipReasonUnsupportedWorkload,
		Evidence: "configured_workload: unsupported",
	}
	baseline.Workloads[3].Samples = nil
	baseline.OutputTokensReserved--
	report, err := Compare(baseline, candidate)
	if err != nil {
		t.Fatal(err)
	}
	skipped := report.Workloads[3].Coverage.Baseline
	if !skipped.Skipped || skipped.SkipReason != string(SkipReasonUnsupportedWorkload) ||
		skipped.SamplesRecorded != 0 || skipped.SamplesExpected != 0 {
		t.Fatalf("skipped coverage = %+v", skipped)
	}
	notSkipped := report.Workloads[3].Coverage.Candidate
	if notSkipped.Skipped || notSkipped.SkipReason != "" || notSkipped.SamplesExpected != 1 {
		t.Fatalf("non-skipped coverage = %+v", notSkipped)
	}
}

func TestValidateWorkloadSkipsAcceptsOnlyStandardMode(t *testing.T) {
	config := RequestedConfiguration{WorkloadMode: WorkloadStandard}
	if err := validateWorkloadSkips(config, []WorkloadSkip{
		{Workload: "reasoning_control_low", Reason: SkipReasonOperatorExcluded, Evidence: "excluded"},
	}); err != nil {
		t.Fatalf("valid skip rejected: %v", err)
	}
	config.WorkloadMode = WorkloadRetrieval
	if err := validateWorkloadSkips(config, []WorkloadSkip{
		{Workload: "reasoning_control_low", Reason: SkipReasonOperatorExcluded},
	}); err == nil {
		t.Fatal("skip outside standard mode was accepted")
	}
	config.WorkloadMode = WorkloadStandard
	if err := validateWorkloadSkips(config, []WorkloadSkip{
		{Workload: "unknown_workload", Reason: SkipReasonUnsupportedWorkload, Evidence: "evidence"},
	}); err == nil {
		t.Fatal("unknown workload skip was accepted")
	}
	if err := validateWorkloadSkips(config, []WorkloadSkip{
		{Workload: "reasoning_control_low", Reason: SkipReason("unknown"), Evidence: "evidence"},
	}); err == nil {
		t.Fatal("unknown skip reason was accepted")
	}
	if err := validateWorkloadSkips(config, []WorkloadSkip{
		{Workload: "reasoning_control_low", Reason: SkipReasonUnsupportedWorkload},
	}); err == nil {
		t.Fatal("skip without evidence was accepted")
	}
	if err := validateWorkloadSkips(config, []WorkloadSkip{
		{Workload: "reasoning_control_low", Reason: SkipReasonUnsupportedWorkload, Evidence: strings.Repeat("a", 257)},
	}); err == nil {
		t.Fatal("unbounded evidence was accepted")
	}
	if err := validateWorkloadSkips(config, []WorkloadSkip{
		{Workload: "reasoning_control_low", Reason: SkipReasonUnsupportedWorkload, Evidence: "e"},
		{Workload: "reasoning_control_low", Reason: SkipReasonOperatorExcluded, Evidence: "e"},
	}); err == nil {
		t.Fatal("duplicate workload skip was accepted")
	}
}

// TestWorkloadSkipsRejectedOutsideStandardMode verifies that a nonempty skip
// declaration in any non-standard mode is rejected rather than silently
// ignored. The rejection is deterministic and happens before any workload
// inference or request.
func TestWorkloadSkipsRejectedOutsideStandardMode(t *testing.T) {
	for _, mode := range []WorkloadMode{WorkloadRetrieval, WorkloadGeneration, WorkloadStress, WorkloadCacheSequence} {
		config := RequestedConfiguration{WorkloadMode: mode}
		err := validateWorkloadSkips(config, []WorkloadSkip{
			{Workload: "reasoning_control_low", Reason: SkipReasonOperatorExcluded, Evidence: "operator excluded"},
		})
		if err == nil {
			t.Fatalf("mode %q accepted workload skips", mode)
		}
		if !strings.Contains(err.Error(), "standard mode") {
			t.Fatalf("mode %q rejected skips with unexpected error: %v", mode, err)
		}
	}
}

// TestRunRejectsWorkloadSkipsOutsideStandardModeBeforeRequests verifies the
// rejection happens before any network I/O: the fake backend must see zero
// requests when Run aborts on the mode violation.
func TestRunRejectsWorkloadSkipsOutsideStandardModeBeforeRequests(t *testing.T) {
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client, err := NewAPIClient(server.URL, "test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.diagnosticInterval = 0
	options := testRunOptions(client)
	options.WorkloadMode = WorkloadGeneration
	options.WorkloadSkips = []WorkloadSkip{
		{Workload: "reasoning_control_low", Reason: SkipReasonOperatorExcluded, Evidence: "operator excluded"},
	}
	_, err = Run(context.Background(), options)
	if err == nil || !strings.Contains(err.Error(), "standard mode") {
		t.Fatalf("expected standard-mode skip rejection, got %v", err)
	}
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Fatalf("skip rejection happened after %d network requests", got)
	}
}

// TestSkippedWorkloadSerializesEmptySamplesArray verifies the report JSON
// shape: a skipped workload serializes samples as an empty array, never null.
func TestSkippedWorkloadSerializesEmptySamplesArray(t *testing.T) {
	workload := syntheticWorkloads[0]
	result := skipWorkloadResult(workload, WorkloadSkip{
		Workload: workload.Name,
		Reason:   SkipReasonOperatorExcluded,
		Evidence: "operator excluded",
	})
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"samples":[]`) {
		t.Fatalf("skipped result did not serialize an empty samples array: %s", data)
	}
	if strings.Contains(string(data), `"samples":null`) {
		t.Fatalf("skipped result serialized null samples: %s", data)
	}
}

// TestCompareDisclosesSkipCoverageMismatch verifies that unequal explicit-skip
// coverage is disclosed as a confounder without rejecting the comparison or
// inferring capability.
func TestCompareDisclosesSkipCoverageMismatch(t *testing.T) {
	name := syntheticWorkloads[3].Name
	t.Run("baseline skips while candidate executes", func(t *testing.T) {
		baseline := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
		candidate := comparisonRun("bench-00000000000000000000000000000002", 80, CorrectnessPassed, 0.5, 8000)
		baseline.Workloads[3].Skipped = &WorkloadSkipRecord{
			Reason:   SkipReasonUnsupportedWorkload,
			Evidence: "configured_workload: unsupported",
		}
		baseline.Workloads[3].Samples = nil
		baseline.OutputTokensReserved--
		report, err := Compare(baseline, candidate)
		if err != nil {
			t.Fatalf("comparison rejected: %v", err)
		}
		want := fmt.Sprintf("workload %q is skipped by the baseline but executed by the candidate", name)
		if !containsString(report.Confounders, want) {
			t.Fatalf("missing skip mismatch confounder %q in %v", want, report.Confounders)
		}
	})
	t.Run("candidate skips while baseline executes", func(t *testing.T) {
		baseline := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
		candidate := comparisonRun("bench-00000000000000000000000000000002", 80, CorrectnessPassed, 0.5, 8000)
		candidate.Workloads[3].Skipped = &WorkloadSkipRecord{
			Reason:   SkipReasonOperatorExcluded,
			Evidence: "operator excluded",
		}
		candidate.Workloads[3].Samples = nil
		candidate.OutputTokensReserved--
		report, err := Compare(baseline, candidate)
		if err != nil {
			t.Fatalf("comparison rejected: %v", err)
		}
		want := fmt.Sprintf("workload %q is executed by the baseline but skipped by the candidate", name)
		if !containsString(report.Confounders, want) {
			t.Fatalf("missing skip mismatch confounder %q in %v", want, report.Confounders)
		}
	})
	t.Run("both skip with different reasons", func(t *testing.T) {
		baseline := comparisonRun("bench-00000000000000000000000000000001", 100, CorrectnessPassed, 0.5, 8000)
		candidate := comparisonRun("bench-00000000000000000000000000000002", 80, CorrectnessPassed, 0.5, 8000)
		baseline.Workloads[3].Samples = nil
		baseline.OutputTokensReserved--
		candidate.Workloads[3].Samples = nil
		candidate.OutputTokensReserved--
		baseline.Workloads[3].Skipped = &WorkloadSkipRecord{
			Reason:   SkipReasonUnsupportedWorkload,
			Evidence: "configured_workload: unsupported",
		}
		candidate.Workloads[3].Skipped = &WorkloadSkipRecord{
			Reason:   SkipReasonOperatorExcluded,
			Evidence: "operator excluded",
		}
		report, err := Compare(baseline, candidate)
		if err != nil {
			t.Fatalf("comparison rejected: %v", err)
		}
		want := fmt.Sprintf("workload %q is skipped by both runs but with different reasons: baseline %q, candidate %q",
			name, string(SkipReasonUnsupportedWorkload), string(SkipReasonOperatorExcluded))
		if !containsString(report.Confounders, want) {
			t.Fatalf("missing differing-reason confounder %q in %v", want, report.Confounders)
		}
	})
}
