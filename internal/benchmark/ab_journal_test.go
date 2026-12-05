package benchmark

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/identity"
)

// abHexID returns a deterministic lowercase-hex identifier of the given length.
func abHexID(length int) string {
	out := make([]byte, length/2)
	for i := range out {
		out[i] = byte(i%16) + 1
	}
	return hex.EncodeToString(out)[:length]
}

func abProposalID() string { return abHexID(32) }
func abDigest() string     { return abHexID(64) }
func abRunID() string      { return "bench-" + abHexID(32) }

func abBaseSnapshot(workflowID string, sequence int, phase ABPhase) ABJournalSnapshot {
	return ABJournalSnapshot{
		SchemaVersion: ABJournalSchemaVersion,
		WorkflowID:    workflowID,
		TargetID:      "target-a",
		ModelID:       "test-model",
		Sequence:      sequence,
		RecordedAt:    time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC),
		Phase:         phase,
	}
}

// abCarry is an independent test oracle for proxy.abCarryForward. It forwards
// state references from the previous snapshot so each snapshot remains a
// complete state record. The recorded restore outcome is carried once set so
// completion can be validated against it. Phase-specific apply fields are
// never carried; they describe the current phase only. Operator confirmation
// may only be carried within the same workflow, never across workflows sharing
// a comparison ID. Keep this mirror independent so journal lifecycle fixtures
// can validate the production carry-forward contract.
func abCarry(previous, next ABJournalSnapshot) ABJournalSnapshot {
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
	if next.RestoreOutcome == "" {
		next.RestoreOutcome = previous.RestoreOutcome
	}
	if next.Activation == "" {
		next.Activation = previous.Activation
	}
	if next.OperatorConfirmedAt == nil {
		next.OperatorConfirmedAt = previous.OperatorConfirmedAt
	}
	return next
}

// abFullLifecycle returns a sequence of valid snapshots spanning open through
// completed for one comparison variant, each carrying the fields its phase
// requires. The lifecycle order is: open, proposed (baseline recorded),
// apply_intent, applied, confirmed (operator activation), measured (candidate
// run), restore_intent, restored, completed.
func abFullLifecycle(workflowID string) []ABJournalSnapshot {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	stamped := func(seq int, phase ABPhase) ABJournalSnapshot {
		s := abBaseSnapshot(workflowID, seq, phase)
		s.RecordedAt = base.Add(time.Duration(seq) * time.Minute)
		return s
	}
	open := stamped(1, ABPhaseOpen)
	proposed := stamped(2, ABPhaseProposed)
	proposed.ProposalID = abProposalID()
	proposed.Revision = abDigest()
	proposed.BaselineRunID = abRunID()
	proposed.VariantDiff = []ABSettingChange{{Setting: "context", Before: "4096", After: "8192"}}
	applyIntent := abCarry(proposed, stamped(3, ABPhaseApplyIntent))
	applied := abCarry(proposed, stamped(4, ABPhaseApplied))
	applied.Outcome = ABOutcomeWritten
	applied.BackupID = abProposalID()
	confirmed := abCarry(applied, stamped(5, ABPhaseConfirmed))
	confirmed.Activation = ABActivationOperatorConfirmed
	confirmed.Outcome = ABOutcomeWritten
	confirmedAt := base.Add(5 * time.Minute)
	confirmed.OperatorConfirmedAt = &confirmedAt
	measured := abCarry(confirmed, stamped(6, ABPhaseMeasured))
	measured.CandidateRunID = "bench-" + strings.Repeat("a", 32)
	measured.Outcome = ABOutcomeWritten
	restoreIntent := abCarry(measured, stamped(7, ABPhaseRestoreIntent))
	restored := abCarry(restoreIntent, stamped(8, ABPhaseRestored))
	restored.RestoreOutcome = ABOutcomeWritten
	completed := abCarry(restored, stamped(9, ABPhaseCompleted))
	return []ABJournalSnapshot{open, proposed, applyIntent, applied, confirmed, measured, restoreIntent, restored, completed}
}

// abRecordLifecycle records snapshots in order: the first is created, the
// rest are appended with the preceding sequence as the expected value.
func abRecordLifecycle(t *testing.T, journal *ABJournal, workflowID string, snapshots []ABJournalSnapshot) {
	t.Helper()
	for i, snapshot := range snapshots {
		if i == 0 {
			if err := journal.Create(snapshot); err != nil {
				t.Fatalf("Create(%d): %v", snapshot.Sequence, err)
			}
			continue
		}
		if err := journal.Append(workflowID, snapshot.Sequence-1, snapshot); err != nil {
			t.Fatalf("Append(%d): %v", snapshot.Sequence, err)
		}
	}
}

// abLinkComparison stamps the shared comparison ID on every snapshot of one
// variant lifecycle.
func abLinkComparison(lifecycle []ABJournalSnapshot, comparisonID string) {
	for i := range lifecycle {
		lifecycle[i].ComparisonID = comparisonID
	}
}

// abSetConfirmation stamps the variant's own operator confirmation timestamp
// on every snapshot so later phases carry the variant's confirmation, not
// the fixture default.
func abSetConfirmation(lifecycle []ABJournalSnapshot, confirmedAt time.Time) {
	for i := range lifecycle {
		lifecycle[i].OperatorConfirmedAt = &confirmedAt
	}
}

// abVerifyVariantWorkflow reads one variant workflow back and asserts its
// review state, comparison linkage, confirmation timestamp, and activation.
func abVerifyVariantWorkflow(t *testing.T, journal *ABJournal, lifecycle []ABJournalSnapshot, comparisonID string) {
	t.Helper()
	id := lifecycle[0].WorkflowID
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Review != ABReviewOK || state.Phase != ABPhaseCompleted {
		t.Fatalf("%s: review=%q phase=%q, want ok/completed", id, state.Review, state.Phase)
	}
	if state.Snapshot.ComparisonID != comparisonID {
		t.Fatalf("%s: comparison ID = %q, want %q", id, state.Snapshot.ComparisonID, comparisonID)
	}
	want := lifecycle[4].OperatorConfirmedAt
	if state.Snapshot.OperatorConfirmedAt == nil || !state.Snapshot.OperatorConfirmedAt.Equal(*want) {
		t.Fatalf("%s: confirmation = %v, want %v", id, state.Snapshot.OperatorConfirmedAt, want)
	}
	if state.Snapshot.Activation != ABActivationOperatorConfirmed {
		t.Fatalf("%s: activation = %q, want operator_confirmed", id, state.Snapshot.Activation)
	}
}

func TestABJournalRoundTripPersistsFullLifecycle(t *testing.T) {
	dir := t.TempDir()
	journal, err := NewABJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	workflowID, err := NewABWorkflowID()
	if err != nil {
		t.Fatal(err)
	}
	if !abwIDPattern.MatchString(workflowID) {
		t.Fatalf("workflow ID %q does not match pattern", workflowID)
	}
	lifecycle := abFullLifecycle(workflowID)
	abRecordLifecycle(t, journal, workflowID, lifecycle)
	state, err := journal.Read(workflowID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Review != ABReviewOK {
		t.Fatalf("review = %q, want ok", state.Review)
	}
	if state.Phase != ABPhaseCompleted {
		t.Fatalf("phase = %q, want completed", state.Phase)
	}
	if state.Sequence != 9 {
		t.Fatalf("sequence = %d, want 9", state.Sequence)
	}
	if state.Snapshot.ProposalID == "" || state.Snapshot.Revision == "" {
		t.Fatal("proposal reference lost in round trip")
	}
	if len(state.Snapshot.VariantDiff) != 1 || state.Snapshot.VariantDiff[0].Setting != "context" {
		t.Fatal("variant diff lost in round trip")
	}
	if state.Snapshot.BaselineRunID == "" || state.Snapshot.CandidateRunID == "" {
		t.Fatal("run references lost in round trip")
	}
	if state.Snapshot.OperatorConfirmedAt == nil || state.Snapshot.OperatorConfirmedAt.IsZero() {
		t.Fatal("operator confirmation lost in round trip")
	}

	states, err := journal.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 {
		t.Fatalf("List returned %d workflows, want 1", len(states))
	}
	if states[0].WorkflowID != workflowID {
		t.Fatalf("List workflow ID = %q, want %q", states[0].WorkflowID, workflowID)
	}
}

func TestABJournalBindingPersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	journal, err := NewABJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	workflowID, _ := NewABWorkflowID()
	snapshot := abBaseSnapshot(workflowID, 1, ABPhaseOpen)
	if err := journal.Create(snapshot); err != nil {
		t.Fatal(err)
	}
	proposed := abBaseSnapshot(workflowID, 2, ABPhaseProposed)
	proposed.ProposalID = abProposalID()
	proposed.Revision = abDigest()
	if err := journal.Append(workflowID, 1, abCarry(snapshot, proposed)); err != nil {
		t.Fatal(err)
	}
	// A fresh store simulates a restart: the binding must survive unchanged
	// in both the reconstructed state and the listing.
	restarted, err := NewABJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := restarted.Read(workflowID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Snapshot.TargetID != snapshot.TargetID || state.Snapshot.ModelID != snapshot.ModelID {
		t.Fatalf("binding lost across reopen: %+v", state.Snapshot)
	}
	states, err := restarted.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 || states[0].Snapshot.TargetID != snapshot.TargetID ||
		states[0].Snapshot.ModelID != snapshot.ModelID {
		t.Fatalf("listing lost the binding: %+v", states)
	}
}

// TestABJournalUnboundRecordFailsClosed simulates a pre-binding version 2
// record written without target/model fields. It must surface as corrupt and
// needs_review rather than resuming with an inferred identity.
func TestABJournalUnboundRecordFailsClosed(t *testing.T) {
	dir := t.TempDir()
	journal, err := NewABJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	workflowID, _ := NewABWorkflowID()
	unbound := abBaseSnapshot(workflowID, 1, ABPhaseOpen)
	unbound.SchemaVersion = 2
	unbound.TargetID = ""
	unbound.ModelID = ""
	data, err := json.Marshal(unbound)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ABJournalDirName), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ABJournalDirName, workflowID+"-000001.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	state, err := journal.Read(workflowID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Review != ABReviewCorrupt || state.Phase != ABPhaseNeedsReview {
		t.Fatalf("unbound record review = %q phase = %q, want corrupt/needs_review", state.Review, state.Phase)
	}
	// Appending to an unbound chain must fail closed as well.
	if err := journal.Append(workflowID, 1, abCarry(state.Snapshot, abBaseSnapshot(workflowID, 2, ABPhaseCanceled))); err == nil {
		t.Fatal("append to unbound record succeeded; want rejection")
	}
}

func TestABJournalAppendSequenceAndImmutability(t *testing.T) {
	dir := t.TempDir()
	journal, err := NewABJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	workflowID, _ := NewABWorkflowID()
	lifecycle := abFullLifecycle(workflowID)
	if err := journal.Create(lifecycle[0]); err != nil {
		t.Fatal(err)
	}
	if err := journal.Append(workflowID, 1, lifecycle[1]); err != nil {
		t.Fatal(err)
	}

	// A stale expected sequence is rejected and leaves the committed file intact.
	proposedPath := filepath.Join(dir, ABJournalDirName, workflowID+"-000002.json")
	before, err := os.ReadFile(proposedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Append(workflowID, 1, lifecycle[1]); err == nil {
		t.Fatal("append with stale expected sequence succeeded; want ErrABJournalStale")
	} else if !errors.Is(err, ErrABJournalStale) {
		t.Fatalf("append error = %v, want ErrABJournalStale", err)
	}
	after, err := os.ReadFile(proposedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("committed snapshot file was modified by a stale append")
	}

	// A non-contiguous sequence (skipping) is rejected by the +1 rule.
	if err := journal.Append(workflowID, 2, lifecycle[3]); err == nil {
		t.Fatal("append with non-contiguous sequence succeeded")
	}

	// The normal continuation succeeds.
	if err := journal.Append(workflowID, 2, lifecycle[2]); err != nil {
		t.Fatal(err)
	}
}

func TestABJournalStrictValidation(t *testing.T) {
	workflowID, _ := NewABWorkflowID()
	cases := []struct {
		name     string
		mutate   func(s *ABJournalSnapshot)
		contains string
	}{
		{"bad schema", func(s *ABJournalSnapshot) { s.SchemaVersion = 4 }, "metadata"},
		{"old schema", func(s *ABJournalSnapshot) { s.SchemaVersion = 2 }, "metadata"},
		{"bad workflow id", func(s *ABJournalSnapshot) { s.WorkflowID = "abw-zzz" }, "metadata"},
		{"zero sequence", func(s *ABJournalSnapshot) { s.Sequence = 0 }, "metadata"},
		{"sequence over cap", func(s *ABJournalSnapshot) { s.Sequence = maxABWorkflowSnapshots + 1 }, "metadata"},
		{"zero recorded at", func(s *ABJournalSnapshot) { s.RecordedAt = time.Time{} }, "metadata"},
		{"bad phase", func(s *ABJournalSnapshot) { s.Phase = "nonsense" }, "phase"},
		{"bad outcome", func(s *ABJournalSnapshot) { s.Outcome = "maybe" }, "outcome"},
		{"bad activation", func(s *ABJournalSnapshot) { s.Activation = "effective" }, "activation"},
		{"bad comparison ref", func(s *ABJournalSnapshot) { s.ComparisonID = "abc-zzz" }, "comparison reference"},
		{"missing target binding", func(s *ABJournalSnapshot) { s.TargetID = "" }, "target binding"},
		{"path-escaping target binding", func(s *ABJournalSnapshot) { s.TargetID = "../escape" }, "target binding"},
		{"missing model binding", func(s *ABJournalSnapshot) { s.ModelID = "" }, "model binding"},
		{"oversized model binding", func(s *ABJournalSnapshot) {
			s.ModelID = strings.Repeat("m", identity.MaxModelComponentBytes+1)
		}, "model binding"},
		{"proposed missing proposal", func(s *ABJournalSnapshot) { s.Phase = ABPhaseProposed }, "proposal"},
		{"applied missing outcome", func(s *ABJournalSnapshot) { s.Phase = ABPhaseApplied }, "outcome"},
		{"measured without confirmation", func(s *ABJournalSnapshot) {
			s.Phase = ABPhaseMeasured
			s.BaselineRunID = abRunID()
			s.CandidateRunID = abRunID()
		}, "operator confirmation"},
		{"bad proposal ref", func(s *ABJournalSnapshot) { s.ProposalID = "short" }, "proposal reference"},
		{"bad revision ref", func(s *ABJournalSnapshot) { s.Revision = "nothex" }, "revision reference"},
		{"bad run ref", func(s *ABJournalSnapshot) { s.BaselineRunID = "run-1" }, "run reference"},
		{"confirmed without activation", func(s *ABJournalSnapshot) {
			s.Phase = ABPhaseConfirmed
			s.OperatorConfirmedAt = &s.RecordedAt
		}, "activation"},
		{"confirmed without written outcome", func(s *ABJournalSnapshot) {
			s.Phase = ABPhaseConfirmed
			s.Activation = ABActivationOperatorConfirmed
			s.OperatorConfirmedAt = &s.RecordedAt
		}, "written"},
		{"confirmed without backup", func(s *ABJournalSnapshot) {
			s.Phase = ABPhaseConfirmed
			s.Activation = ABActivationOperatorConfirmed
			s.OperatorConfirmedAt = &s.RecordedAt
			s.Outcome = ABOutcomeWritten
		}, "backup"},
		{"measured without backup", func(s *ABJournalSnapshot) {
			s.Phase = ABPhaseMeasured
			s.Activation = ABActivationOperatorConfirmed
			s.OperatorConfirmedAt = &s.RecordedAt
			s.Outcome = ABOutcomeWritten
			s.BaselineRunID = abRunID()
			s.CandidateRunID = abRunID()
		}, "backup"},
		{"confirmed without timestamp", func(s *ABJournalSnapshot) {
			s.Phase = ABPhaseConfirmed
			s.Activation = ABActivationOperatorConfirmed
		}, "operator confirmation"},
		{"confirmed future timestamp", func(s *ABJournalSnapshot) {
			s.Phase = ABPhaseConfirmed
			s.Activation = ABActivationOperatorConfirmed
			future := s.RecordedAt.Add(time.Hour)
			s.OperatorConfirmedAt = &future
		}, "operator confirmation"},
		{"completed without written restore", func(s *ABJournalSnapshot) {
			s.Phase = ABPhaseCompleted
			s.RestoreOutcome = ABOutcomeUnknown
		}, "restore outcome"},
		{"completed not_written restore", func(s *ABJournalSnapshot) {
			s.Phase = ABPhaseCompleted
			s.RestoreOutcome = ABOutcomeNotWritten
		}, "restore outcome"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := abBaseSnapshot(workflowID, 1, ABPhaseOpen)
			tc.mutate(&snapshot)
			err := snapshot.Validate()
			if err == nil {
				t.Fatalf("Validate() succeeded; want error containing %q", tc.contains)
			}
			if !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("Validate() error = %v, want it to contain %q", err, tc.contains)
			}
		})
	}
}

func TestABJournalVariantDiffAndLimitationsValidation(t *testing.T) {
	workflowID, _ := NewABWorkflowID()
	// Too many changes.
	tooMany := abBaseSnapshot(workflowID, 1, ABPhaseOpen)
	for i := 0; i <= maxABVariantChanges; i++ {
		tooMany.VariantDiff = append(tooMany.VariantDiff, ABSettingChange{
			Setting: strings.Repeat("s", 1) + string(rune('a'+i)), Before: "1", After: "2",
		})
	}
	// Duplicate setting names.
	dup := abBaseSnapshot(workflowID, 1, ABPhaseOpen)
	dup.VariantDiff = []ABSettingChange{
		{Setting: "context", Before: "1", After: "2"},
		{Setting: "context", Before: "2", After: "3"},
	}
	// No-op change (before == after).
	noop := abBaseSnapshot(workflowID, 1, ABPhaseOpen)
	noop.VariantDiff = []ABSettingChange{{Setting: "context", Before: "1", After: "1"}}
	// Empty after.
	empty := abBaseSnapshot(workflowID, 1, ABPhaseOpen)
	empty.VariantDiff = []ABSettingChange{{Setting: "context", Before: "1", After: ""}}
	// Bad setting name (uppercase).
	badName := abBaseSnapshot(workflowID, 1, ABPhaseOpen)
	badName.VariantDiff = []ABSettingChange{{Setting: "Context", Before: "1", After: "2"}}
	// Too many limitations.
	manyLimits := abBaseSnapshot(workflowID, 1, ABPhaseOpen)
	for i := 0; i <= maxABJournalLimitations; i++ {
		manyLimits.Limitations = append(manyLimits.Limitations, "limitation")
	}
	for name, snapshot := range map[string]ABJournalSnapshot{
		"too many changes":  tooMany,
		"duplicate setting": dup,
		"noop change":       noop,
		"empty after":       empty,
		"bad setting name":  badName,
		"too many limits":   manyLimits,
	} {
		t.Run(name, func(t *testing.T) {
			if err := snapshot.Validate(); err == nil {
				t.Fatal("Validate() succeeded; want error")
			}
		})
	}
}

func TestABJournalCrashGapOpenIntent(t *testing.T) {
	dir := t.TempDir()
	journal, err := NewABJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	workflowID, _ := NewABWorkflowID()
	lifecycle := abFullLifecycle(workflowID)
	// Write open + proposed + apply_intent, then "crash" before applied.
	if err := journal.Create(lifecycle[0]); err != nil {
		t.Fatal(err)
	}
	if err := journal.Append(workflowID, 1, lifecycle[1]); err != nil {
		t.Fatal(err)
	}
	if err := journal.Append(workflowID, 2, lifecycle[2]); err != nil {
		t.Fatal(err)
	}
	// A fresh store simulates a restart.
	restarted, err := NewABJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := restarted.Read(workflowID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Review != ABReviewOpenIntent {
		t.Fatalf("review = %q, want open_intent", state.Review)
	}
	if state.Phase != ABPhaseNeedsReview {
		t.Fatalf("phase = %q, want needs_review", state.Phase)
	}
	if state.Outcome != ABOutcomeUnknown {
		t.Fatalf("outcome = %q, want unknown", state.Outcome)
	}
	// The recorded snapshot still reflects the unresolved intent.
	if state.Snapshot.Phase != ABPhaseApplyIntent {
		t.Fatalf("recorded phase = %q, want apply_intent", state.Snapshot.Phase)
	}

	// Resolving the open intent by recording applied is allowed.
	resolved := lifecycle[3]
	if err := restarted.Append(workflowID, 3, resolved); err != nil {
		t.Fatalf("append resolving an open intent: %v", err)
	}
	state, err = restarted.Read(workflowID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Review != ABReviewOK || state.Phase != ABPhaseApplied {
		t.Fatalf("after resolve: review=%q phase=%q, want ok/applied", state.Review, state.Phase)
	}
}

func TestABJournalCrashGapMissingAndCorrupt(t *testing.T) {
	// Missing intermediate sequence.
	t.Run("gap", func(t *testing.T) {
		dir := t.TempDir()
		journal, _ := NewABJournal(dir)
		workflowID, _ := NewABWorkflowID()
		lifecycle := abFullLifecycle(workflowID)
		_ = journal.Create(lifecycle[0])
		_ = journal.Append(workflowID, 1, lifecycle[1])
		_ = journal.Append(workflowID, 2, lifecycle[2])
		_ = journal.Append(workflowID, 3, lifecycle[3])
		// Remove sequence 2 to simulate a lost snapshot.
		missing := filepath.Join(dir, ABJournalDirName, workflowID+"-000002.json")
		if err := os.Remove(missing); err != nil {
			t.Fatal(err)
		}
		state, err := journal.Read(workflowID)
		if err != nil {
			t.Fatal(err)
		}
		if state.Review != ABReviewGap {
			t.Fatalf("review = %q, want gap", state.Review)
		}
		if state.Phase != ABPhaseNeedsReview || state.Outcome != ABOutcomeUnknown {
			t.Fatalf("phase/outcome = %q/%q, want needs_review/unknown", state.Phase, state.Outcome)
		}
		// Append is blocked until review.
		if err := journal.Append(workflowID, 3, lifecycle[4]); err == nil {
			t.Fatal("append over a gap succeeded; want review required")
		}
	})

	// Corrupt snapshot file.
	t.Run("corrupt", func(t *testing.T) {
		dir := t.TempDir()
		journal, _ := NewABJournal(dir)
		workflowID, _ := NewABWorkflowID()
		lifecycle := abFullLifecycle(workflowID)
		_ = journal.Create(lifecycle[0])
		_ = journal.Append(workflowID, 1, lifecycle[1])
		corruptPath := filepath.Join(dir, ABJournalDirName, workflowID+"-000002.json")
		if err := os.WriteFile(corruptPath, []byte("{not json"), 0600); err != nil {
			t.Fatal(err)
		}
		state, err := journal.Read(workflowID)
		if err != nil {
			t.Fatal(err)
		}
		if state.Review != ABReviewCorrupt {
			t.Fatalf("review = %q, want corrupt", state.Review)
		}
		if state.Phase != ABPhaseNeedsReview || state.Outcome != ABOutcomeUnknown {
			t.Fatalf("phase/outcome = %q/%q, want needs_review/unknown", state.Phase, state.Outcome)
		}
	})
}

func TestABJournalTwoVariantComparisonLinkage(t *testing.T) {
	dir := t.TempDir()
	journal, err := NewABJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	comparisonID, err := NewABComparisonID()
	if err != nil {
		t.Fatal(err)
	}
	if !abComparisonPattern.MatchString(comparisonID) {
		t.Fatalf("comparison ID %q does not match pattern", comparisonID)
	}
	// One workflow per comparison variant, linked by the shared comparison ID.
	variantA, _ := NewABWorkflowID()
	variantB, _ := NewABWorkflowID()
	lifecycleA := abFullLifecycle(variantA)
	lifecycleB := abFullLifecycle(variantB)
	abLinkComparison(lifecycleA, comparisonID)
	abLinkComparison(lifecycleB, comparisonID)
	// Give each variant a distinct confirmation timestamp so a carried
	// confirmation from one workflow cannot masquerade as the other's.
	confirmA := lifecycleA[4].RecordedAt
	confirmB := lifecycleB[4].RecordedAt.Add(-time.Minute)
	abSetConfirmation(lifecycleA, confirmA)
	abSetConfirmation(lifecycleB, confirmB)

	for _, lifecycle := range [][]ABJournalSnapshot{lifecycleA, lifecycleB} {
		abRecordLifecycle(t, journal, lifecycle[0].WorkflowID, lifecycle)
	}

	// Each workflow reconstructs independently with its own confirmation.
	for _, lifecycle := range [][]ABJournalSnapshot{lifecycleA, lifecycleB} {
		abVerifyVariantWorkflow(t, journal, lifecycle, comparisonID)
	}
	states, err := journal.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 {
		t.Fatalf("List returned %d workflows, want 2", len(states))
	}
}

func TestABJournalMeasurementRequiresPriorConfirmation(t *testing.T) {
	dir := t.TempDir()
	journal, _ := NewABJournal(dir)
	workflowID, _ := NewABWorkflowID()
	lifecycle := abFullLifecycle(workflowID)
	// open → proposed → apply_intent → applied
	abRecordLifecycle(t, journal, workflowID, lifecycle[:4])
	// Attempting to jump straight from applied to measured (skipping the
	// operator confirmation) must be rejected. Strip the confirmation from
	// the confirmed-phase snapshot to simulate measuring first.
	unconfirmed := stampedAB(lifecycle[4], ABPhaseMeasured)
	unconfirmed.Activation = ""
	unconfirmed.OperatorConfirmedAt = nil
	unconfirmed.BaselineRunID = lifecycle[2].BaselineRunID
	unconfirmed.CandidateRunID = "bench-" + strings.Repeat("b", 32)
	if err := journal.Append(workflowID, 4, unconfirmed); err == nil {
		t.Fatal("measured appended without prior confirmation; want rejection")
	}
	// The legal continuation is the confirmed phase.
	if err := journal.Append(workflowID, 4, lifecycle[4]); err != nil {
		t.Fatalf("confirmed append: %v", err)
	}
	if err := journal.Append(workflowID, 5, lifecycle[5]); err != nil {
		t.Fatalf("measured append after confirmation: %v", err)
	}
	state, err := journal.Read(workflowID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != ABPhaseMeasured || state.Snapshot.Activation != ABActivationOperatorConfirmed {
		t.Fatalf("phase=%q activation=%q, want measured/operator_confirmed", state.Phase, state.Snapshot.Activation)
	}
}

func TestABJournalCompletionRequiresWrittenRestore(t *testing.T) {
	// Unknown restore outcome blocks completion.
	t.Run("unknown restore", func(t *testing.T) {
		dir := t.TempDir()
		journal, _ := NewABJournal(dir)
		workflowID, _ := NewABWorkflowID()
		lifecycle := abFullLifecycle(workflowID)
		lifecycle[7].RestoreOutcome = ABOutcomeUnknown
		abRecordLifecycle(t, journal, workflowID, lifecycle[:8])
		bad := abCarry(lifecycle[7], stampedAB(lifecycle[7], ABPhaseCompleted))
		bad.Sequence = 9
		if err := journal.Append(workflowID, 8, bad); err == nil {
			t.Fatal("completed appended over an unknown restore outcome; want rejection")
		}
	})
	// Not-written restore outcome blocks completion.
	t.Run("not_written restore", func(t *testing.T) {
		dir := t.TempDir()
		journal, _ := NewABJournal(dir)
		workflowID, _ := NewABWorkflowID()
		lifecycle := abFullLifecycle(workflowID)
		lifecycle[7].RestoreOutcome = ABOutcomeNotWritten
		abRecordLifecycle(t, journal, workflowID, lifecycle[:8])
		bad := abCarry(lifecycle[7], stampedAB(lifecycle[7], ABPhaseCompleted))
		bad.Sequence = 9
		if err := journal.Append(workflowID, 8, bad); err == nil {
			t.Fatal("completed appended over a not_written restore outcome; want rejection")
		}
		// Routing to needs_review is the legal resolution instead.
		needsReview := stampedAB(lifecycle[7], ABPhaseNeedsReview)
		needsReview.Sequence = 9
		if err := journal.Append(workflowID, 8, needsReview); err != nil {
			t.Fatalf("needs_review append: %v", err)
		}
	})
}

// stampedAB returns a snapshot with the same identity and timestamp as base
// but the given phase.
func stampedAB(base ABJournalSnapshot, phase ABPhase) ABJournalSnapshot {
	next := base
	next.Phase = phase
	return next
}

func TestABJournalBoundedWorkflowsAndSnapshots(t *testing.T) {
	dir := t.TempDir()
	journal, _ := NewABJournal(dir)
	// Fill the workflow cap.
	for i := 0; i < maxABJournalWorkflows; i++ {
		workflowID, _ := NewABWorkflowID()
		snapshot := abBaseSnapshot(workflowID, 1, ABPhaseOpen)
		if err := journal.Create(snapshot); err != nil {
			t.Fatalf("create workflow %d: %v", i, err)
		}
	}
	overflow, _ := NewABWorkflowID()
	if err := journal.Create(abBaseSnapshot(overflow, 1, ABPhaseOpen)); err == nil {
		t.Fatal("create beyond the workflow cap succeeded; want limit error")
	}

	// The per-workflow snapshot cap rejects sequence numbers beyond the bound.
	workflowID, _ := NewABWorkflowID()
	over := abBaseSnapshot(workflowID, maxABWorkflowSnapshots+1, ABPhaseOpen)
	if err := over.Validate(); err == nil {
		t.Fatal("snapshot beyond the sequence cap validated; want error")
	}
}

func TestABJournalPathAndSizeConstraints(t *testing.T) {
	// Symlinked journal directory is rejected.
	t.Run("symlink directory", func(t *testing.T) {
		base := t.TempDir()
		journalTarget := filepath.Join(base, "real-journal")
		if err := os.MkdirAll(journalTarget, 0700); err != nil {
			t.Fatal(err)
		}
		report := filepath.Join(base, "report")
		if err := os.MkdirAll(report, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(journalTarget, filepath.Join(report, ABJournalDirName)); err != nil {
			t.Fatal(err)
		}
		journal, err := NewABJournal(report)
		if err != nil {
			t.Fatal(err)
		}
		workflowID, _ := NewABWorkflowID()
		if err := journal.Create(abBaseSnapshot(workflowID, 1, ABPhaseOpen)); err == nil {
			t.Fatal("create through a symlinked journal directory succeeded; want rejection")
		}
	})

	// Oversized committed snapshot is rejected on read.
	t.Run("oversized file", func(t *testing.T) {
		dir := t.TempDir()
		journal, _ := NewABJournal(dir)
		workflowID, _ := NewABWorkflowID()
		_ = journal.Create(abBaseSnapshot(workflowID, 1, ABPhaseOpen))
		oversized := filepath.Join(dir, ABJournalDirName, workflowID+"-000001.json")
		blob := make([]byte, maxABJournalBytes+1)
		for i := range blob {
			blob[i] = 'x'
		}
		if err := os.WriteFile(oversized, blob, 0600); err != nil {
			t.Fatal(err)
		}
		state, err := journal.Read(workflowID)
		if err != nil {
			t.Fatal(err)
		}
		if state.Review != ABReviewCorrupt {
			t.Fatalf("review = %q, want corrupt for oversized file", state.Review)
		}
	})

	// Invalid entry in the journal directory is rejected on list.
	t.Run("invalid entry", func(t *testing.T) {
		dir := t.TempDir()
		journal, _ := NewABJournal(dir)
		workflowID, _ := NewABWorkflowID()
		_ = journal.Create(abBaseSnapshot(workflowID, 1, ABPhaseOpen))
		bad := filepath.Join(dir, ABJournalDirName, "stray.json")
		if err := os.WriteFile(bad, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := journal.List(); err == nil {
			t.Fatal("List with an invalid entry succeeded; want error")
		}
	})
}

func TestABJournalDoesNotDisturbListRuns(t *testing.T) {
	dir := t.TempDir()
	journal, _ := NewABJournal(dir)
	workflowID, _ := NewABWorkflowID()
	lifecycle := abFullLifecycle(workflowID)
	_ = journal.Create(lifecycle[0])
	_ = journal.Append(workflowID, 1, lifecycle[1])

	// ListRuns scans the report directory top level; the single ab-journal
	// subdirectory must not be mistaken for a run.
	runs, truncated, err := ListRuns(dir)
	if err != nil {
		t.Fatalf("ListRuns after journal use: %v", err)
	}
	if truncated {
		t.Fatal("ListRuns reported truncation unexpectedly")
	}
	if len(runs) != 0 {
		t.Fatalf("ListRuns returned %d runs, want 0", len(runs))
	}
	entries, err := os.ReadDir(filepath.Join(dir, ABJournalDirName))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("journal directory has %d entries, want 2", len(entries))
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("journal file %q has mode %v, want 0600", entry.Name(), info.Mode().Perm())
		}
	}
	dirInfo, err := os.Lstat(filepath.Join(dir, ABJournalDirName))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0700 {
		t.Fatalf("journal directory mode = %v, want 0700", dirInfo.Mode().Perm())
	}
}

func TestABJournalSnapshotJSONExcludesSecrets(t *testing.T) {
	workflowID, _ := NewABWorkflowID()
	snapshot := abBaseSnapshot(workflowID, 1, ABPhaseOpen)
	snapshot.ProposalID = abProposalID()
	snapshot.Revision = abDigest()
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"config_path", "credentials", "token", "prompt", "yaml", "archive", "needle", "response"} {
		if _, present := fields[key]; present {
			t.Fatalf("snapshot JSON unexpectedly contains %q", key)
		}
	}
}
