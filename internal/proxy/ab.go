package proxy

import (
	"errors"
	"regexp"
	"strings"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

var abWorkflowIDPattern = regexp.MustCompile(`^abw-[0-9a-f]{32}$`)

// abJournalFor returns the durable A/B journal rooted at the configured
// benchmark report directory. It fails closed when no benchmark runtime is
// configured so A/B state is never invented.
func abJournalFor(r *Reloader) (*benchmark.ABJournal, error) {
	if r.benchmark == nil {
		return nil, errors.New("A/B journal unavailable")
	}
	return benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
}

// abValidWorkflowID reports whether id matches the journal workflow vocabulary.
func abValidWorkflowID(id string) bool {
	return abWorkflowIDPattern.MatchString(id)
}

// abCarryForward carries forward state references from the previous snapshot so
// each snapshot remains a complete state record. The apply outcome is specific
// to the current phase; activation and restoration are durable workflow facts.
// This mirrors benchmark.abCarry in the benchmark journal tests; both sides
// have independent tests to detect drift in the snapshot completeness contract.
func abCarryForward(previous, next benchmark.ABJournalSnapshot) benchmark.ABJournalSnapshot {
	if next.TargetID == "" {
		next.TargetID = previous.TargetID
	}
	if next.ModelID == "" {
		next.ModelID = previous.ModelID
	}
	if next.ComparisonID == "" {
		next.ComparisonID = previous.ComparisonID
	}
	if next.ProposalID == "" {
		next.ProposalID = previous.ProposalID
	}
	if next.Revision == "" {
		next.Revision = previous.Revision
	}
	if next.BackupID == "" {
		next.BackupID = previous.BackupID
	}
	if next.BaselineRunID == "" {
		next.BaselineRunID = previous.BaselineRunID
	}
	if next.CandidateRunID == "" {
		next.CandidateRunID = previous.CandidateRunID
	}
	if next.VariantDiff == nil {
		next.VariantDiff = previous.VariantDiff
	}
	if next.Activation == "" {
		next.Activation = previous.Activation
	}
	if next.RestoreOutcome == "" {
		next.RestoreOutcome = previous.RestoreOutcome
	}
	if next.OperatorConfirmedAt == nil {
		next.OperatorConfirmedAt = previous.OperatorConfirmedAt
	}
	return next
}

// abVariantDiff converts reviewed modelconfig preview changes into the journal's
// bounded, non-secret variant diff vocabulary.
func abVariantDiff(changes []modelconfig.SettingChange) []benchmark.ABSettingChange {
	if len(changes) == 0 {
		return nil
	}
	diff := make([]benchmark.ABSettingChange, 0, len(changes))
	for _, change := range changes {
		diff = append(diff, benchmark.ABSettingChange{
			Setting: change.Setting,
			Before:  change.Before,
			After:   change.After,
		})
	}
	return diff
}

// abOutcomeFromMutation maps a management mutation result to the journal's
// configuration-action outcome vocabulary. An unknown outcome is never retried;
// it is recorded as-is so the workflow surfaces needs_review.
func abOutcomeFromMutation(result modelconfig.MutationResult, err error) benchmark.ABOutcome {
	if result.OutcomeUnknown || result.Durable && !result.Written ||
		result.Written && !result.Durable ||
		errors.Is(err, modelconfig.ErrTargetRenameUncertain) ||
		errors.Is(err, modelconfig.ErrTargetCommitUncertain) {
		return benchmark.ABOutcomeUnknown
	}
	if result.Written {
		return benchmark.ABOutcomeWritten
	}
	return benchmark.ABOutcomeNotWritten
}

// abValidHexID reports whether value is a 32-character lowercase-hex reference,
// matching the journal's backup and proposal identifier vocabulary.
func abValidHexID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, c := range []byte(value) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// abHasWrittenBackup reports whether the snapshot records a written apply
// outcome with a durably recorded, valid backup reference — the evidence
// confirm, measure, and restore all require.
func abHasWrittenBackup(snapshot benchmark.ABJournalSnapshot) bool {
	return snapshot.Outcome == benchmark.ABOutcomeWritten && abValidHexID(snapshot.BackupID)
}

// abApplyRoute is the journal routing decision for one apply mutation outcome.
type abApplyRoute struct {
	Phase       benchmark.ABPhase
	Outcome     benchmark.ABOutcome
	BackupID    string
	Limitations []string
}

// abApplyRouting maps a mutation outcome and its backup reference to the
// journal routing. The applied phase is only reached with a written outcome and
// a durably recorded valid backup reference. An unknown outcome, or a written
// outcome without a valid backup reference, routes to needs_review with an
// unknown outcome; the written fact is preserved in limitations. not_written
// stays in the applied phase so cancel remains the only legal continuation, and
// any backup reference is dropped because the backup was not durably recorded.
func abApplyRouting(outcome benchmark.ABOutcome, backupID string) abApplyRoute {
	valid := ""
	if abValidHexID(backupID) {
		valid = backupID
	}
	switch outcome {
	case benchmark.ABOutcomeWritten:
		if valid == "" {
			return abApplyRoute{
				Phase:   benchmark.ABPhaseNeedsReview,
				Outcome: benchmark.ABOutcomeUnknown,
				Limitations: []string{
					"apply outcome written; backup reference not durably recorded",
				},
			}
		}
		return abApplyRoute{Phase: benchmark.ABPhaseApplied, Outcome: benchmark.ABOutcomeWritten, BackupID: valid}
	case benchmark.ABOutcomeNotWritten:
		return abApplyRoute{Phase: benchmark.ABPhaseApplied, Outcome: benchmark.ABOutcomeNotWritten}
	default:
		return abApplyRoute{Phase: benchmark.ABPhaseNeedsReview, Outcome: benchmark.ABOutcomeUnknown, BackupID: valid}
	}
}

// abParseWorkflowPath splits a workflow sub-path into the workflow ID and an
// optional action suffix. It returns ok=false when the path does not identify a
// single workflow resource.
func abParseWorkflowPath(path string) (id, action string, ok bool) {
	rest, found := strings.CutPrefix(path, "/workflows/")
	if !found {
		return "", "", false
	}
	id, action, found = strings.Cut(rest, "/")
	if !found || id == "" {
		return "", "", false
	}
	return id, action, true
}
