package benchmark

import (
	"strings"
	"testing"
)

// toolWorkloadIndex returns the index of the tool-round-trip workload within
// the fixed standard-mode spec order produced by comparisonRun.
func toolWorkloadIndex(t *testing.T, record RunRecord) int {
	t.Helper()
	for i, workload := range record.Workloads {
		if workloadIsToolWorkload(workload.Name) {
			return i
		}
	}
	t.Fatalf("comparisonRun did not include the tool-round-trip workload: %+v", record.Workloads)
	return -1
}

// TestToolChoiceIntegrityAcceptsConsistentRequestLevelChoice verifies that a
// valid run declaring a typed tool choice and recording the same value on the
// tool-round-trip workload's requests passes report validation.
func TestToolChoiceIntegrityAcceptsConsistentRequestLevelChoice(t *testing.T) {
	record := comparisonRun("bench-00000000000000000000000000000031", 100, CorrectnessPassed, 0.5, 8000)
	record.Requested.ToolChoice = ToolChoiceRequired
	index := toolWorkloadIndex(t, record)
	record.Workloads[index].Samples[0].Requests[0].ToolChoice = ToolChoiceRequired
	if err := record.Validate(); err != nil {
		t.Fatalf("valid consistent tool choice rejected: %v", err)
	}
}

// TestToolChoiceIntegrityRejectsMismatchedRequestChoice verifies that a
// tampered report whose per-request tool choice disagrees with the run-level
// declaration fails validation even though the enum itself is valid.
func TestToolChoiceIntegrityRejectsMismatchedRequestChoice(t *testing.T) {
	record := comparisonRun("bench-00000000000000000000000000000032", 100, CorrectnessPassed, 0.5, 8000)
	record.Requested.ToolChoice = ToolChoiceRequired
	index := toolWorkloadIndex(t, record)
	record.Workloads[index].Samples[0].Requests[0].ToolChoice = ToolChoiceAuto
	err := record.Validate()
	if err == nil || !strings.Contains(err.Error(), "tool choice inconsistent") {
		t.Fatalf("mismatched request tool choice error = %v", err)
	}
}

// TestToolChoiceIntegrityRejectsEmptyDeclarationWithEvidence verifies that a
// declared empty tool choice with non-empty per-request evidence is treated
// as a mismatch rather than silently accepted.
func TestToolChoiceIntegrityRejectsEmptyDeclarationWithEvidence(t *testing.T) {
	record := comparisonRun("bench-00000000000000000000000000000033", 100, CorrectnessPassed, 0.5, 8000)
	index := toolWorkloadIndex(t, record)
	record.Workloads[index].Samples[0].Requests[0].ToolChoice = ToolChoiceNone
	err := record.Validate()
	if err == nil || !strings.Contains(err.Error(), "tool choice inconsistent") {
		t.Fatalf("empty declaration with evidence error = %v", err)
	}
}

// TestToolChoiceIntegrityRejectsEvidenceOnNonToolWorkload verifies that
// tool-choice evidence recorded on a workload without tool-round-trip
// requirements fails validation regardless of the run-level declaration.
func TestToolChoiceIntegrityRejectsEvidenceOnNonToolWorkload(t *testing.T) {
	record := comparisonRun("bench-00000000000000000000000000000034", 100, CorrectnessPassed, 0.5, 8000)
	record.Requested.ToolChoice = ToolChoiceNone
	for i, workload := range record.Workloads {
		if workloadIsToolWorkload(workload.Name) {
			continue
		}
		record.Workloads[i].Samples[0].Requests[0].ToolChoice = ToolChoiceNone
	}
	err := record.Validate()
	if err == nil || !strings.Contains(err.Error(), "non-tool workload") {
		t.Fatalf("non-tool workload evidence error = %v", err)
	}
}

// TestToolChoiceIntegrityAcceptsLegacyEmptySetting verifies that a legacy
// report with no tool-choice evidence at any level remains valid.
func TestToolChoiceIntegrityAcceptsLegacyEmptySetting(t *testing.T) {
	record := comparisonRun("bench-00000000000000000000000000000035", 100, CorrectnessPassed, 0.5, 8000)
	if err := record.Validate(); err != nil {
		t.Fatalf("legacy report rejected: %v", err)
	}
}
