package benchmark

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/identity"
)

const (
	// ABJournalSchemaVersion is the on-disk schema version for A/B journal
	// snapshots. Version 3 adds the required workflow target/model binding on
	// every snapshot. Version 2 records predate the binding (they carried the
	// comparison linkage, activation state, and confirmation-before-measurement
	// phase order), and version 1 predates those; neither is migrated or
	// reinterpreted. A snapshot whose schema version does not match fails
	// validation and surfaces as corrupt/needs_review instead of auto-resuming;
	// the binding is never inferred from later records.
	ABJournalSchemaVersion = 3
	// ABJournalDirName is the private subdirectory under the benchmark report
	// directory that holds A/B workflow journal snapshots. Reusing the report
	// directory keeps the journal store-like state out of the run listing
	// without a new configuration field.
	ABJournalDirName = "ab-journal"

	maxABJournalBytes      = 64 << 10
	maxABJournalWorkflows  = 16
	maxABWorkflowSnapshots = 16
	maxABJournalEntries    = 512
	// Keep the journal limit aligned with the largest current curated setting
	// diff accepted by the management preview boundary.
	maxABVariantChanges     = 12
	maxABJournalLimitations = 16
)

var (
	abwIDPattern        = regexp.MustCompile(`^abw-[0-9a-f]{32}$`)
	abwFilePattern      = regexp.MustCompile(`^(abw-[0-9a-f]{32})-(\d{6})$`)
	abComparisonPattern = regexp.MustCompile(`^abc-[0-9a-f]{32}$`)

	// ErrABWorkflowNotFound reports a workflow ID with no journal snapshots.
	ErrABWorkflowNotFound = errors.New("A/B journal workflow not found")
	// ErrABJournalStale reports an append against a stale expected sequence.
	ErrABJournalStale = errors.New("A/B journal workflow state is stale")
)

// ABPhase enumerates the A/B workflow phases. Intent phases (apply_intent,
// restore_intent) record that a configuration action was started; the outcome
// is only known after the resolving snapshot is appended.
type ABPhase string

const (
	ABPhaseOpen          ABPhase = "open"
	ABPhaseProposed      ABPhase = "proposed"
	ABPhaseApplyIntent   ABPhase = "apply_intent"
	ABPhaseApplied       ABPhase = "applied"
	ABPhaseMeasured      ABPhase = "measured"
	ABPhaseRestoreIntent ABPhase = "restore_intent"
	ABPhaseRestored      ABPhase = "restored"
	ABPhaseConfirmed     ABPhase = "confirmed"
	ABPhaseCompleted     ABPhase = "completed"
	ABPhaseCanceled      ABPhase = "canceled"
	ABPhaseNeedsReview   ABPhase = "needs_review"
)

// ABOutcome is the configuration-action outcome vocabulary shared with the
// management mutation layer: not_written | written | unknown. The journal
// never claims an effective or observed runtime configuration.
type ABOutcome string

const (
	ABOutcomeUnknown    ABOutcome = "unknown"
	ABOutcomeNotWritten ABOutcome = "not_written"
	ABOutcomeWritten    ABOutcome = "written"
)

// ABActivation is the activation state of the variant configuration for one
// workflow. The journal records only that an operator confirmed the variant
// became active; it never claims the variant is verified or effective at
// runtime. unknown is distinct from "not yet recorded": it is the explicit
// state when confirmation has not happened or cannot be established.
type ABActivation string

const (
	ABActivationUnknown           ABActivation = "unknown"
	ABActivationOperatorConfirmed ABActivation = "operator_confirmed"
)

// ABJournalReview reports the reconstruction status of one workflow. Anything
// other than ABReviewOK surfaces as needs_review with outcome unknown.
type ABJournalReview string

const (
	ABReviewOK         ABJournalReview = "ok"
	ABReviewOpenIntent ABJournalReview = "open_intent"
	ABReviewCorrupt    ABJournalReview = "corrupt"
	ABReviewGap        ABJournalReview = "gap"
)

// ABSettingChange is one typed, non-secret variant settings diff entry. Values
// are opaque bounded strings; raw YAML, paths, credentials, prompts, archives,
// needles, and responses are never stored.
type ABSettingChange struct {
	Setting string `json:"setting"`
	Before  string `json:"before,omitempty"`
	After   string `json:"after"`
}

// ABJournalSnapshot is one immutable state snapshot of an A/B workflow. Each
// snapshot is committed as a new file; snapshots are never overwritten.
//
// A workflow represents exactly one comparison variant: one proposal, one
// revision, one backup, one variant diff, and one baseline/candidate run pair
// for that variant. An A/B comparison of two variants is therefore two
// workflows linked by a shared ComparisonID; each workflow carries its own
// independent operator confirmation, so one variant's confirmation never
// covers the other.
type ABJournalSnapshot struct {
	SchemaVersion       int               `json:"schema_version"`
	WorkflowID          string            `json:"workflow_id"`
	TargetID            string            `json:"target_id"`
	ModelID             string            `json:"model_id"`
	ComparisonID        string            `json:"comparison_id,omitempty"`
	Sequence            int               `json:"sequence"`
	RecordedAt          time.Time         `json:"recorded_at"`
	Phase               ABPhase           `json:"phase"`
	Outcome             ABOutcome         `json:"outcome,omitempty"`
	Revision            string            `json:"revision,omitempty"`
	ProposalID          string            `json:"proposal_id,omitempty"`
	BackupID            string            `json:"backup_id,omitempty"`
	VariantDiff         []ABSettingChange `json:"variant_diff,omitempty"`
	BaselineRunID       string            `json:"baseline_run_id,omitempty"`
	CandidateRunID      string            `json:"candidate_run_id,omitempty"`
	RestoreOutcome      ABOutcome         `json:"restore_outcome,omitempty"`
	Activation          ABActivation      `json:"activation,omitempty"`
	OperatorConfirmedAt *time.Time        `json:"operator_confirmed_at,omitempty"`
	Limitations         []string          `json:"limitations,omitempty"`
}

// Validate checks the snapshot's schema, identity, phase, outcome, references,
// variant diff, and limitations. Each rule group lives in a named helper so
// the validation order and error vocabulary stay stable while individual rules
// remain independently readable.
func (s ABJournalSnapshot) Validate() error {
	if !validABSnapshotMetadata(s) {
		return errors.New("invalid A/B journal snapshot metadata")
	}
	if !validABTargetBinding(s.TargetID) {
		return errors.New("invalid A/B journal target binding")
	}
	if !validABModelBinding(s.ModelID) {
		return errors.New("invalid A/B journal model binding")
	}
	if !validABPhase(s.Phase) {
		return errors.New("invalid A/B journal phase")
	}
	if !validABOutcomeVocabulary(s.Outcome, s.RestoreOutcome) {
		return errors.New("invalid A/B journal outcome")
	}
	if !validABVariantDiff(s.VariantDiff) {
		return errors.New("invalid A/B variant settings diff")
	}
	if !validABLimitations(s.Limitations) {
		return errors.New("invalid A/B journal limitations")
	}
	if !validABComparisonReference(s.ComparisonID) {
		return errors.New("invalid A/B comparison reference")
	}
	if !validABActivationValue(s.Activation) {
		return errors.New("invalid A/B activation state")
	}
	if err := validABRecordReferences(s); err != nil {
		return err
	}
	return validABPhaseRequirements(s)
}

// validABSnapshotMetadata checks the schema version, workflow identifier,
// sequence bound, and recording timestamp.
func validABSnapshotMetadata(s ABJournalSnapshot) bool {
	return s.SchemaVersion == ABJournalSchemaVersion &&
		abwIDPattern.MatchString(s.WorkflowID) &&
		s.Sequence >= 1 && s.Sequence <= maxABWorkflowSnapshots &&
		!s.RecordedAt.IsZero()
}

// validABTargetBinding checks the workflow target binding. It is required on
// every snapshot and is never inferred from later records: a snapshot without
// a valid binding is invalid and surfaces as corrupt/needs_review.
func validABTargetBinding(targetID string) bool {
	return identity.ValidNodeID(targetID) && targetID != "." && targetID != ".."
}

// validABModelBinding checks the workflow model binding, required on every
// snapshot.
func validABModelBinding(modelID string) bool {
	return modelID != "" && identity.ValidModelComponent(modelID)
}

// validABOutcomeVocabulary reports whether both the apply outcome and the
// restore outcome are empty or a known outcome value.
func validABOutcomeVocabulary(outcome, restoreOutcome ABOutcome) bool {
	return validABOutcomeValue(outcome) && validABOutcomeValue(restoreOutcome)
}

// validABComparisonReference reports whether the comparison linkage is empty
// or a valid comparison identifier.
func validABComparisonReference(comparisonID string) bool {
	return comparisonID == "" || abComparisonPattern.MatchString(comparisonID)
}

// validABRecordReferences checks the optional proposal, backup, revision, and
// run references. Each reference must be empty or match its identifier
// vocabulary; the check order and error messages are part of the journal
// contract.
func validABRecordReferences(s ABJournalSnapshot) error {
	if s.ProposalID != "" && !validABHexID(s.ProposalID) {
		return errors.New("invalid A/B proposal reference")
	}
	if s.BackupID != "" && !validABHexID(s.BackupID) {
		return errors.New("invalid A/B backup reference")
	}
	if s.Revision != "" && !validABDigest(s.Revision) {
		return errors.New("invalid A/B revision reference")
	}
	if s.BaselineRunID != "" && !runIDPattern.MatchString(s.BaselineRunID) {
		return errors.New("invalid A/B baseline run reference")
	}
	if s.CandidateRunID != "" && !runIDPattern.MatchString(s.CandidateRunID) {
		return errors.New("invalid A/B candidate run reference")
	}
	return nil
}

// validABPhaseRequirements enforces the phase-specific requirements. Each
// phase rule lives in its own helper; phases without requirements return nil.
func validABPhaseRequirements(s ABJournalSnapshot) error {
	switch s.Phase {
	case ABPhaseProposed:
		return validABProposedPhase(s)
	case ABPhaseApplyIntent:
		return validABApplyIntentPhase(s)
	case ABPhaseApplied:
		return validABAppliedPhase(s)
	case ABPhaseConfirmed:
		return validABConfirmedPhase(s)
	case ABPhaseMeasured:
		return validABMeasuredPhase(s)
	case ABPhaseRestoreIntent:
		return validABRestoreIntentPhase(s)
	case ABPhaseRestored:
		return validABRestoredPhase(s)
	case ABPhaseCompleted:
		return validABCompletedPhase(s)
	}
	return nil
}

// validABRecordedOutcome reports whether an outcome is one of the three
// recorded configuration-action results. The applied and restored phases share
// this vocabulary.
func validABRecordedOutcome(outcome ABOutcome) bool {
	return outcome == ABOutcomeWritten || outcome == ABOutcomeNotWritten || outcome == ABOutcomeUnknown
}

func validABProposedPhase(s ABJournalSnapshot) error {
	if !validABHexID(s.ProposalID) || !validABDigest(s.Revision) {
		return errors.New("proposed A/B phase requires a proposal ID and revision")
	}
	return nil
}

func validABApplyIntentPhase(s ABJournalSnapshot) error {
	if s.RestoreOutcome != "" {
		return errors.New("apply intent phase cannot record a restore outcome")
	}
	return nil
}

func validABAppliedPhase(s ABJournalSnapshot) error {
	if !validABRecordedOutcome(s.Outcome) {
		return errors.New("applied A/B phase requires a recorded outcome")
	}
	return nil
}

// validABConfirmedPhase checks the operator confirmation requirements. The
// confirmed phase records that an operator confirmed the variant configuration
// became active; it never claims the variant is verified or effective at
// runtime. Confirmation is only legal over a written apply outcome with a
// durably recorded backup reference.
func validABConfirmedPhase(s ABJournalSnapshot) error {
	if s.Activation != ABActivationOperatorConfirmed {
		return errors.New("confirmed A/B phase requires operator_confirmed activation")
	}
	if s.OperatorConfirmedAt == nil || s.OperatorConfirmedAt.IsZero() || s.OperatorConfirmedAt.After(s.RecordedAt) {
		return errors.New("confirmed A/B phase requires a non-future operator confirmation")
	}
	if s.Outcome != ABOutcomeWritten {
		return errors.New("confirmed A/B phase requires a written apply outcome")
	}
	if !validABHexID(s.BackupID) {
		return errors.New("confirmed A/B phase requires a recorded backup reference")
	}
	return nil
}

// validABMeasuredPhase checks the measurement requirements. Candidate
// measurement requires the operator-confirmed activation to have been recorded
// before measuring; an unconfirmed or unknown activation must not reach the
// measured phase. Both runs of the variant comparison must be referenced.
func validABMeasuredPhase(s ABJournalSnapshot) error {
	if s.Activation != ABActivationOperatorConfirmed || s.OperatorConfirmedAt == nil || s.OperatorConfirmedAt.IsZero() {
		return errors.New("measured A/B phase requires a prior operator confirmation")
	}
	if !validABRunReference(s.BaselineRunID) || !validABRunReference(s.CandidateRunID) {
		return errors.New("measured A/B phase requires baseline and candidate run references")
	}
	if s.Outcome != ABOutcomeWritten || !validABHexID(s.BackupID) {
		return errors.New("measured A/B phase requires a written apply outcome and backup reference")
	}
	return nil
}

func validABRestoreIntentPhase(s ABJournalSnapshot) error {
	if s.Outcome != "" && s.Outcome != ABOutcomeUnknown {
		return errors.New("restore intent phase cannot record an apply outcome")
	}
	return nil
}

func validABRestoredPhase(s ABJournalSnapshot) error {
	if !validABRecordedOutcome(s.RestoreOutcome) {
		return errors.New("restored A/B phase requires a recorded restore outcome")
	}
	return nil
}

// validABCompletedPhase checks the completion requirement. Completion is only
// valid when the restore demonstrably wrote the original configuration back;
// an unknown or not_written restore must route to needs_review instead.
func validABCompletedPhase(s ABJournalSnapshot) error {
	if s.RestoreOutcome != ABOutcomeWritten {
		return errors.New("completed A/B phase requires a written restore outcome")
	}
	return nil
}

func validABPhase(phase ABPhase) bool {
	switch phase {
	case ABPhaseOpen, ABPhaseProposed, ABPhaseApplyIntent, ABPhaseApplied, ABPhaseMeasured,
		ABPhaseRestoreIntent, ABPhaseRestored, ABPhaseConfirmed, ABPhaseCompleted,
		ABPhaseCanceled, ABPhaseNeedsReview:
		return true
	default:
		return false
	}
}

func validABOutcomeValue(outcome ABOutcome) bool {
	return outcome == "" || outcome == ABOutcomeUnknown ||
		outcome == ABOutcomeNotWritten || outcome == ABOutcomeWritten
}

func validABActivationValue(activation ABActivation) bool {
	return activation == "" || activation == ABActivationUnknown ||
		activation == ABActivationOperatorConfirmed
}

// validABHexID checks a 32-character lowercase-hex identifier, matching the
// management proposal and backup identifier vocabulary.
func validABHexID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, c := range value {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// validABDigest checks a 64-character lowercase-hex digest, matching the
// management source-revision vocabulary.
func validABDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, c := range value {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func validABSettingName(name string) bool {
	if len(name) < 1 || len(name) > 64 {
		return false
	}
	for i, c := range name {
		switch {
		case c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9' && i > 0:
		case c == '_' && i > 0:
		default:
			return false
		}
	}
	return true
}

func validABSettingValue(value string) bool {
	if len(value) > 256 || !utf8.ValidString(value) {
		return false
	}
	for _, c := range value {
		if unicode.IsControl(c) {
			return false
		}
	}
	return true
}

func validABVariantDiff(changes []ABSettingChange) bool {
	if len(changes) > maxABVariantChanges {
		return false
	}
	seen := make(map[string]bool, len(changes))
	for _, change := range changes {
		if seen[change.Setting] || !validABSettingName(change.Setting) ||
			!validABSettingValue(change.Before) || !validABSettingValue(change.After) ||
			change.After == "" || change.Before == change.After {
			return false
		}
		seen[change.Setting] = true
	}
	return true
}

func validABLimitations(limitations []string) bool {
	if len(limitations) > maxABJournalLimitations {
		return false
	}
	for _, limitation := range limitations {
		if limitation == "" || len(limitation) > 256 || !utf8.ValidString(limitation) {
			return false
		}
	}
	return true
}

// abPhaseSuccessors lists the legal phases reachable from each phase. The
// variant lifecycle order is: baseline capture (recorded before the proposal)
// → proposal → apply intent → applied → operator confirmation → candidate
// measurement → restore intent → restored → completed. Intent phases resolve
// only through their recording phase or needs_review; terminal phases have no
// successors. Each variant runs its own workflow, so its confirmation is
// independent of any other variant's.
var abPhaseSuccessors = map[ABPhase][]ABPhase{
	ABPhaseOpen:          {ABPhaseProposed, ABPhaseApplyIntent, ABPhaseCanceled, ABPhaseNeedsReview},
	ABPhaseProposed:      {ABPhaseApplyIntent, ABPhaseCanceled, ABPhaseNeedsReview},
	ABPhaseApplyIntent:   {ABPhaseApplied, ABPhaseNeedsReview},
	ABPhaseApplied:       {ABPhaseConfirmed, ABPhaseRestoreIntent, ABPhaseCanceled, ABPhaseNeedsReview},
	ABPhaseConfirmed:     {ABPhaseMeasured, ABPhaseRestoreIntent, ABPhaseCanceled, ABPhaseNeedsReview},
	ABPhaseMeasured:      {ABPhaseRestoreIntent, ABPhaseCanceled, ABPhaseNeedsReview},
	ABPhaseRestoreIntent: {ABPhaseRestored, ABPhaseNeedsReview},
	ABPhaseRestored:      {ABPhaseCompleted, ABPhaseNeedsReview},
	ABPhaseCompleted:     nil,
	ABPhaseCanceled:      nil,
	ABPhaseNeedsReview:   {ABPhaseNeedsReview},
}

func validABInitialPhase(phase ABPhase) bool {
	return phase == ABPhaseOpen || phase == ABPhaseProposed
}

func validABTransition(previous, next ABPhase) bool {
	for _, phase := range abPhaseSuccessors[previous] {
		if phase == next {
			return true
		}
	}
	return false
}

// ABJournalState is the reconstructed view of one workflow. When Review is not
// ok, Phase is needs_review and Outcome is unknown regardless of the recorded
// snapshot; the raw record remains in Snapshot.
type ABJournalState struct {
	WorkflowID string            `json:"workflow_id"`
	Phase      ABPhase           `json:"phase"`
	Outcome    ABOutcome         `json:"outcome"`
	Sequence   int               `json:"sequence"`
	Review     ABJournalReview   `json:"review"`
	Snapshot   ABJournalSnapshot `json:"snapshot"`
}

// ABJournal is an append-only durable store of A/B workflow state snapshots
// rooted at a private ab-journal subdirectory under the benchmark report
// directory. The store creates and appends snapshots; it never mutates config
// and never claims an effective runtime configuration.
type ABJournal struct {
	directory string
	mu        sync.Mutex
}

// NewABJournal validates the report directory and returns a journal store.
func NewABJournal(reportDirectory string) (*ABJournal, error) {
	if !filepath.IsAbs(reportDirectory) {
		return nil, errors.New("A/B journal requires an absolute report directory")
	}
	return &ABJournal{directory: reportDirectory}, nil
}

// NewABWorkflowID returns a new random workflow identifier.
func NewABWorkflowID() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", errors.New("could not create A/B workflow ID")
	}
	return "abw-" + hex.EncodeToString(random[:]), nil
}

// NewABComparisonID returns a new random comparison identifier. One A/B
// comparison of two variants is represented by two workflows that share this
// identifier; the confirmation of one variant workflow never carries into the
// other.
func NewABComparisonID() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", errors.New("could not create A/B comparison ID")
	}
	return "abc-" + hex.EncodeToString(random[:]), nil
}

func validABRunReference(runID string) bool {
	return runID != "" && runIDPattern.MatchString(runID)
}

// Create writes the first snapshot of a new workflow.
func (j *ABJournal) Create(snapshot ABJournalSnapshot) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := snapshot.Validate(); err != nil {
		return err
	}
	if snapshot.Sequence != 1 || !validABInitialPhase(snapshot.Phase) {
		return errors.New("A/B journal creation requires sequence 1 and an initial phase")
	}
	byWorkflow, err := j.collectABJournalEntries()
	if err != nil {
		return err
	}
	if _, exists := byWorkflow[snapshot.WorkflowID]; exists {
		return errors.New("A/B journal workflow already exists")
	}
	if len(byWorkflow) >= maxABJournalWorkflows {
		return errors.New("A/B journal workflow limit exceeded")
	}
	return j.writeABSnapshot(snapshot)
}

// Append records the next snapshot of an existing workflow. expectedSequence
// must equal the workflow's current latest sequence; the transition from the
// on-disk latest phase to next.Phase must be legal.
func (j *ABJournal) Append(workflowID string, expectedSequence int, next ABJournalSnapshot) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := next.Validate(); err != nil {
		return err
	}
	if next.WorkflowID != workflowID {
		return errors.New("A/B journal workflow ID mismatch")
	}
	if next.Sequence != expectedSequence+1 {
		return errors.New("A/B journal sequence must increase by exactly one")
	}
	byWorkflow, err := j.collectABJournalEntries()
	if err != nil {
		return err
	}
	paths, exists := byWorkflow[workflowID]
	if !exists {
		return ErrABWorkflowNotFound
	}
	state := rebuildABWorkflow(workflowID, paths)
	if state.Review == ABReviewCorrupt || state.Review == ABReviewGap {
		return errors.New("A/B journal chain requires review before appending")
	}
	latest := state.Snapshot
	if latest.Sequence != expectedSequence {
		return ErrABJournalStale
	}
	if !validABTransition(latest.Phase, next.Phase) {
		return errors.New("invalid A/B phase transition")
	}
	return j.writeABSnapshot(next)
}

// Read reconstructs one workflow's state.
func (j *ABJournal) Read(workflowID string) (ABJournalState, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	byWorkflow, err := j.collectABJournalEntries()
	if err != nil {
		return ABJournalState{}, err
	}
	paths, exists := byWorkflow[workflowID]
	if !exists {
		return ABJournalState{}, ErrABWorkflowNotFound
	}
	return rebuildABWorkflow(workflowID, paths), nil
}

// List reconstructs every workflow, sorted by workflow ID.
func (j *ABJournal) List() ([]ABJournalState, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	byWorkflow, err := j.collectABJournalEntries()
	if err != nil {
		return nil, err
	}
	states := make([]ABJournalState, 0, len(byWorkflow))
	for id, paths := range byWorkflow {
		states = append(states, rebuildABWorkflow(id, paths))
	}
	sort.Slice(states, func(i, j int) bool { return states[i].WorkflowID < states[j].WorkflowID })
	return states, nil
}

// collectABJournalEntries maps workflow ID to sequence-numbered snapshot paths.
func (j *ABJournal) collectABJournalEntries() (map[string]map[int]string, error) {
	directory := j.journalDirectory()
	entries, missing, err := listABJournalDirectory(directory)
	if err != nil {
		return nil, err
	}
	if missing {
		return nil, nil
	}
	byWorkflow := make(map[string]map[int]string)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		workflowID, sequence, err := parseABJournalEntry(name)
		if err != nil {
			return nil, err
		}
		paths, exists := byWorkflow[workflowID]
		if !exists {
			paths = make(map[int]string)
			byWorkflow[workflowID] = paths
		}
		paths[sequence] = filepath.Join(directory, name)
	}
	return byWorkflow, nil
}

// listABJournalDirectory lists the journal directory contents, rejecting
// non-real directories and listing overflows. A missing directory reports
// missing=true so callers can distinguish "no journal yet" from "empty journal"
// while preserving the same error vocabulary.
func listABJournalDirectory(directory string) (entries []os.DirEntry, missing bool, err error) {
	info, err := os.Lstat(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false, errors.New("A/B journal directory must be a real directory")
	}
	file, err := os.Open(directory)
	if err != nil {
		return nil, false, errors.New("A/B journal directory could not be opened")
	}
	defer file.Close()
	entries, err = file.ReadDir(maxABJournalEntries + 1)
	if err != nil && err != io.EOF {
		return nil, false, errors.New("A/B journal directory could not be listed")
	}
	if len(entries) > maxABJournalEntries {
		return nil, false, errors.New("A/B journal directory exceeds the listing limit")
	}
	return entries, false, nil
}

// parseABJournalEntry validates one journal entry name and extracts its
// workflow ID and sequence number. The sequence must be a positive integer
// carried in the file name; anything else is an invalid entry.
func parseABJournalEntry(name string) (workflowID string, sequence int, err error) {
	base := strings.TrimSuffix(name, ".json")
	if base == name || !abwFilePattern.MatchString(base) {
		return "", 0, errors.New("A/B journal directory contains an invalid entry")
	}
	match := abwFilePattern.FindStringSubmatch(base)
	sequence, err = strconv.Atoi(match[2])
	if err != nil || sequence < 1 {
		return "", 0, errors.New("A/B journal directory contains an invalid entry")
	}
	return match[1], sequence, nil
}

// rebuildABWorkflow reconstructs one workflow's state from its
// sequence-numbered snapshot paths: it replays the chain and classifies the
// review status.
func rebuildABWorkflow(id string, paths map[int]string) ABJournalState {
	snapshot, sequence, corrupt, gap := replayABChain(id, paths)
	state := ABJournalState{WorkflowID: id, Review: ABReviewOK, Snapshot: snapshot, Sequence: sequence}
	return rebuildABReview(state, corrupt, gap)
}

// replayABChain reads the snapshot chain in sequence order, stopping at the
// first missing or invalid record. It returns the latest valid snapshot and
// sequence and reports whether the chain is corrupt (an unreadable,
// misbound, or over-cap record) or gapped (entries present beyond a missing
// sequence).
func replayABChain(id string, paths map[int]string) (snapshot ABJournalSnapshot, sequence int, corrupt, gap bool) {
	for expected := 1; ; expected++ {
		path, exists := paths[expected]
		if !exists {
			gap = len(paths) > expected-1
			break
		}
		record, err := readABSnapshotFile(path)
		if err != nil || record.WorkflowID != id || record.Sequence != expected {
			corrupt = true
			break
		}
		snapshot = record
		sequence = expected
	}
	if abChainOverCap(paths) {
		corrupt = true
	}
	return snapshot, sequence, corrupt, gap
}

// abChainOverCap reports whether any snapshot sequence in the chain exceeds
// the per-workflow cap.
func abChainOverCap(paths map[int]string) bool {
	for sequence := range paths {
		if sequence > maxABWorkflowSnapshots {
			return true
		}
	}
	return false
}

// rebuildABReview classifies one reconstructed state. A corrupt or gapped
// chain, or an unresolved intent phase, routes to needs_review with an
// unknown outcome; otherwise the recorded phase and outcome are surfaced,
// normalizing an empty outcome to unknown.
func rebuildABReview(state ABJournalState, corrupt, gap bool) ABJournalState {
	switch {
	case corrupt:
		return abNeedsReviewState(state, ABReviewCorrupt)
	case gap:
		return abNeedsReviewState(state, ABReviewGap)
	case state.Sequence > 0 && latestIsABIntent(state.Snapshot.Phase):
		return abNeedsReviewState(state, ABReviewOpenIntent)
	}
	state.Phase = state.Snapshot.Phase
	state.Outcome = state.Snapshot.Outcome
	if state.Outcome == "" {
		state.Outcome = ABOutcomeUnknown
	}
	return state
}

// abNeedsReviewState routes one reconstructed state to needs_review with the
// given review status and an unknown outcome.
func abNeedsReviewState(state ABJournalState, review ABJournalReview) ABJournalState {
	state.Review = review
	state.Phase = ABPhaseNeedsReview
	state.Outcome = ABOutcomeUnknown
	return state
}

func latestIsABIntent(phase ABPhase) bool {
	return phase == ABPhaseApplyIntent || phase == ABPhaseRestoreIntent
}

func readABSnapshotFile(path string) (ABJournalSnapshot, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return ABJournalSnapshot{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxABJournalBytes {
		return ABJournalSnapshot{}, errors.New("invalid A/B journal snapshot file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ABJournalSnapshot{}, err
	}
	var snapshot ABJournalSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return ABJournalSnapshot{}, err
	}
	if err := snapshot.Validate(); err != nil {
		return ABJournalSnapshot{}, err
	}
	return snapshot, nil
}

func (j *ABJournal) writeABSnapshot(snapshot ABJournalSnapshot) error {
	if err := j.ensureABJournalDirectory(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return errors.New("could not encode A/B journal snapshot")
	}
	if len(data) > maxABJournalBytes {
		return errors.New("A/B journal snapshot exceeds the size limit")
	}
	name := fmt.Sprintf("%s-%06d.json", snapshot.WorkflowID, snapshot.Sequence)
	target := filepath.Join(j.journalDirectory(), name)
	temp, err := os.CreateTemp(j.journalDirectory(), ".ab-journal-*")
	if err != nil {
		return errors.New("temporary A/B journal file could not be created")
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0600); err != nil {
		_ = temp.Close()
		return errors.New("A/B journal permissions could not be restricted")
	}
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return errors.New("A/B journal snapshot could not be written")
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return errors.New("A/B journal snapshot could not be synchronized")
	}
	if err := temp.Close(); err != nil {
		return errors.New("A/B journal snapshot could not be closed")
	}
	if err := os.Link(tempName, target); err != nil {
		return errors.New("A/B journal snapshot could not be committed without overwriting an existing file")
	}
	if err := os.Remove(tempName); err != nil {
		return errors.New("temporary A/B journal file could not be removed")
	}
	dir, err := os.Open(j.journalDirectory())
	if err != nil {
		return errors.New("A/B journal directory could not be opened")
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return errors.New("A/B journal directory could not be synchronized")
	}
	return nil
}

func (j *ABJournal) ensureABJournalDirectory() (err error) {
	directory := j.journalDirectory()
	if err := os.MkdirAll(directory, 0700); err != nil {
		return errors.New("A/B journal directory could not be created")
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("A/B journal directory must be a real directory")
	}
	if err := os.Chmod(directory, 0700); err != nil {
		return errors.New("A/B journal directory permissions could not be restricted")
	}
	return nil
}

func (j *ABJournal) journalDirectory() string {
	return filepath.Join(j.directory, ABJournalDirName)
}
