package proxy

import (
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

func TestABCarryForwardPreservesComparisonAndWorkflowEvidence(t *testing.T) {
	confirmedAt := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	previous := benchmark.ABJournalSnapshot{
		TargetID:            "target-a",
		ModelID:             "m",
		ComparisonID:        "abc-0123456789abcdef0123456789abcdef",
		ProposalID:          "0123456789abcdef0123456789abcdef",
		Revision:            "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		BackupID:            "abcdef0123456789abcdef0123456789",
		BaselineRunID:       "bench-0123456789abcdef0123456789abcdef",
		CandidateRunID:      "bench-abcdef0123456789abcdef0123456789",
		VariantDiff:         []benchmark.ABSettingChange{{Setting: "batch", Before: "512", After: "1024"}},
		Activation:          benchmark.ABActivationOperatorConfirmed,
		OperatorConfirmedAt: &confirmedAt,
		RestoreOutcome:      benchmark.ABOutcomeWritten,
	}

	got := abCarryForward(previous, benchmark.ABJournalSnapshot{})
	if got.TargetID != previous.TargetID || got.ModelID != previous.ModelID ||
		got.ComparisonID != previous.ComparisonID ||
		got.ProposalID != previous.ProposalID ||
		got.Revision != previous.Revision ||
		got.BackupID != previous.BackupID ||
		got.BaselineRunID != previous.BaselineRunID ||
		got.CandidateRunID != previous.CandidateRunID ||
		got.Activation != benchmark.ABActivationOperatorConfirmed ||
		got.OperatorConfirmedAt != &confirmedAt ||
		got.RestoreOutcome != benchmark.ABOutcomeWritten ||
		len(got.VariantDiff) != 1 || got.VariantDiff[0].Setting != "batch" {
		t.Fatalf("carry-forward lost workflow evidence: %+v", got)
	}
}

func TestABOutcomeFromMutationTreatsUncertainWriteAsUnknown(t *testing.T) {
	tests := []struct {
		name   string
		result modelconfig.MutationResult
		err    error
		want   benchmark.ABOutcome
	}{
		{name: "not written", result: modelconfig.MutationResult{}, want: benchmark.ABOutcomeNotWritten},
		{name: "durable write", result: modelconfig.MutationResult{Written: true, Durable: true}, want: benchmark.ABOutcomeWritten},
		{name: "unknown rename", result: modelconfig.MutationResult{OutcomeUnknown: true}, want: benchmark.ABOutcomeUnknown},
		{name: "written but not durable", result: modelconfig.MutationResult{Written: true}, want: benchmark.ABOutcomeUnknown},
		{name: "durable without written", result: modelconfig.MutationResult{Durable: true}, want: benchmark.ABOutcomeUnknown},
		{name: "rename error", result: modelconfig.MutationResult{}, err: modelconfig.ErrTargetRenameUncertain, want: benchmark.ABOutcomeUnknown},
		{name: "directory sync error", result: modelconfig.MutationResult{}, err: modelconfig.ErrTargetCommitUncertain, want: benchmark.ABOutcomeUnknown},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := abOutcomeFromMutation(test.result, test.err); got != test.want {
				t.Fatalf("abOutcomeFromMutation() = %q, want %q", got, test.want)
			}
		})
	}
}
