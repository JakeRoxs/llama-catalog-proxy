package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/auditlog"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/identity"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

// abWorkflowAction is one per-workflow POST action driven by the orchestrator.
type abWorkflowAction string

const (
	abActionPropose abWorkflowAction = "propose"
	abActionApply   abWorkflowAction = "apply"
	abActionConfirm abWorkflowAction = "confirm"
	abActionMeasure abWorkflowAction = "measure"
	abActionRestore abWorkflowAction = "restore"
	abActionCancel  abWorkflowAction = "cancel"
)

var abKnownActions = map[abWorkflowAction]bool{
	abActionPropose: true, abActionApply: true, abActionConfirm: true,
	abActionMeasure: true, abActionRestore: true, abActionCancel: true,
}

// abMaxVariantChanges mirrors the journal's maxABVariantChanges cap so the
// orchestrator can pre-validate a diff before saving a proposal.
const abMaxVariantChanges = 12

var abComparisonPattern = regexp.MustCompile(`^abc-[0-9a-f]{32}$`)

// Shared A/B workflow response messages. Each constant is referenced wherever
// the exact response body is written so the message lives in one place.
const (
	abJournalUnavailableMsg    = "A/B journal unavailable"
	abJournalListingFailedMsg  = "A/B journal listing failed"
	abProposalTargetChangedMsg = "proposal target changed"
)

var errABAck = errors.New("acknowledgements required")

// abCreateRequest is the body for POST /ab/workflows.
type abCreateRequest struct {
	TargetID     string `json:"target_id"`
	ModelID      string `json:"model_id"`
	ComparisonID string `json:"comparison_id,omitempty"`
}

// abProposeRequest is the body for the propose action.
type abProposeRequest struct {
	TargetID string                      `json:"target_id"`
	ModelID  string                      `json:"model_id"`
	Settings modelconfig.CommandSettings `json:"settings"`
}

// abAckRequest is the body for apply and restore.
type abAckRequest struct {
	AcknowledgeReview          bool `json:"acknowledge_review"`
	AcknowledgeDisruption      bool `json:"acknowledge_disruption"`
	AcknowledgeExclusiveWindow bool `json:"acknowledge_exclusive_window"`
}

// abConfirmRequest is the body for the confirm action. Activation is only
// recorded when the operator explicitly confirms with confirm_activation:true;
// missing, false, or unknown fields are rejected.
type abConfirmRequest struct {
	ConfirmActivation bool `json:"confirm_activation"`
}

// abMeasureRequest is the body for the measure action.
type abMeasureRequest struct {
	BaselineRunID  string `json:"baseline_run_id"`
	CandidateRunID string `json:"candidate_run_id"`
}

// serveABWorkflowList responds to GET /ab/workflows with every journal
// workflow state.
func (r *Reloader) serveABWorkflowList(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	journal, err := abJournalFor(r)
	if err != nil {
		http.Error(w, abJournalUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	states, err := journal.List()
	if err != nil {
		r.logger.Warn(abJournalListingFailedMsg, "error", err)
		http.Error(w, abJournalListingFailedMsg, http.StatusInternalServerError)
		return
	}
	if r.state.Load() != state {
		http.Error(w, managementConfigChangedMsg, http.StatusServiceUnavailable)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, map[string]any{"workflows": states})
}

// abDecodeStrictJSON reads the admin management JSON body and decodes it into
// a value of T, rejecting unknown fields and trailing content. It writes the
// shared invalid-request response and returns false when the body is invalid.
func abDecodeStrictJSON[T any](w http.ResponseWriter, req *http.Request) (T, bool) {
	data, err := readAdminManagementJSON(req)
	if err != nil {
		http.Error(w, invalidRequestMsg, http.StatusBadRequest)
		var zero T
		return zero, false
	}
	var input T
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		http.Error(w, invalidRequestMsg, http.StatusBadRequest)
		return input, false
	}
	return input, true
}

// abCreateBindingError reports the first binding validation failure for a
// workflow create request — the exact message the route writes for a bad
// target, model, or comparison id — or "" when the binding is valid.
func abCreateBindingError(input abCreateRequest) string {
	if !identity.ValidNodeID(input.TargetID) || input.TargetID == "." || input.TargetID == ".." {
		return "invalid target id"
	}
	if input.ModelID == "" || !identity.ValidModelComponent(input.ModelID) {
		return "invalid model id"
	}
	if input.ComparisonID != "" && !abComparisonPattern.MatchString(input.ComparisonID) {
		return "invalid comparison id"
	}
	return ""
}

// abComparisonBinding verifies that every existing workflow of the comparison
// carries the same target/model binding as the requested create. It writes the
// listing-failed or binding-conflict response and returns false when the
// binding cannot be confirmed, so the create fails closed.
func abComparisonBinding(r *Reloader, w http.ResponseWriter, journal *benchmark.ABJournal, input abCreateRequest) bool {
	states, err := journal.List()
	if err != nil {
		r.logger.Warn("A/B journal listing failed during create", "error", err)
		http.Error(w, abJournalListingFailedMsg, http.StatusInternalServerError)
		return false
	}
	for _, existing := range states {
		if existing.Snapshot.ComparisonID != input.ComparisonID {
			continue
		}
		if existing.Snapshot.TargetID != input.TargetID || existing.Snapshot.ModelID != input.ModelID {
			http.Error(w, "comparison is bound to a different target or model", http.StatusConflict)
			return false
		}
	}
	return true
}

// createABWorkflow registers a new workflow in the open phase and validates
// the target/model binding against the current management configuration.
func (r *Reloader) createABWorkflow(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	input, ok := abDecodeStrictJSON[abCreateRequest](w, req)
	if !ok {
		return
	}
	if msg := abCreateBindingError(input); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	if state.management == nil {
		http.Error(w, managementUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	if _, ok := state.management.Targets[input.TargetID]; !ok {
		http.NotFound(w, req)
		return
	}
	journal, err := abJournalFor(r)
	if err != nil {
		http.Error(w, abJournalUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	// A non-empty comparison ID binds every workflow of the comparison to one
	// target/model. Fail closed when the journal cannot be listed or an
	// existing comparison workflow carries a different binding.
	if input.ComparisonID != "" && !abComparisonBinding(r, w, journal, input) {
		return
	}
	workflowID, err := benchmark.NewABWorkflowID()
	if err != nil {
		http.Error(w, "could not create workflow", http.StatusInternalServerError)
		return
	}
	snapshot := benchmark.ABJournalSnapshot{
		SchemaVersion: benchmark.ABJournalSchemaVersion,
		WorkflowID:    workflowID,
		TargetID:      input.TargetID,
		ModelID:       input.ModelID,
		ComparisonID:  input.ComparisonID,
		Sequence:      1,
		RecordedAt:    time.Now().UTC(),
		Phase:         benchmark.ABPhaseOpen,
	}
	if err := journal.Create(snapshot); err != nil {
		http.Error(w, "could not create workflow", http.StatusServiceUnavailable)
		return
	}
	writeJSON(r.logger, w, http.StatusCreated, map[string]any{
		"workflow_id":   workflowID,
		"comparison_id": input.ComparisonID,
		"phase":         snapshot.Phase,
		"sequence":      snapshot.Sequence,
	})
}

// serveABWorkflowAction dispatches a per-workflow POST action. The request
// path must already be stripped of the admin management prefix so it reads
// /workflows/{id}/{action}.
func (r *Reloader) serveABWorkflowAction(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	subPath := strings.TrimPrefix(req.URL.Path, adminManagementPath+"/ab")
	id, actionText, ok := abParseWorkflowPath(subPath)
	if !ok || !abValidWorkflowID(id) || actionText == "" || strings.Contains(actionText, "/") {
		http.NotFound(w, req)
		return
	}
	action := abWorkflowAction(actionText)
	if !abKnownActions[action] {
		http.NotFound(w, req)
		return
	}
	journal, err := abJournalFor(r)
	if err != nil {
		http.Error(w, abJournalUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	workflowState, err := journal.Read(id)
	if err != nil {
		if errors.Is(err, benchmark.ErrABWorkflowNotFound) {
			http.NotFound(w, req)
		} else {
			r.logger.Warn("A/B journal read failed", "error", err)
			http.Error(w, "A/B journal read failed", http.StatusInternalServerError)
		}
		return
	}
	if workflowState.Review != benchmark.ABReviewOK {
		http.Error(w, "workflow requires review", http.StatusConflict)
		return
	}
	switch action {
	case abActionPropose:
		r.abWorkflowPropose(w, req, state, journal, id, workflowState)
	case abActionApply:
		r.abWorkflowApply(w, req, state, journal, id, workflowState)
	case abActionConfirm:
		r.abWorkflowConfirm(w, req, state, journal, id, workflowState)
	case abActionMeasure:
		r.abWorkflowMeasure(w, req, state, journal, id, workflowState)
	case abActionRestore:
		r.abWorkflowRestore(w, req, state, journal, id, workflowState)
	case abActionCancel:
		r.abWorkflowCancel(w, req, state, journal, id, workflowState)
	}
}

// abPhaseAllowed reports whether the workflow is in one of the phases that
// legally reaches the requested action.
func abPhaseAllowed(workflowState benchmark.ABJournalState, phases ...benchmark.ABPhase) bool {
	if workflowState.Review != benchmark.ABReviewOK {
		return false
	}
	for _, phase := range phases {
		if workflowState.Phase == phase {
			return true
		}
	}
	return false
}

// abDecodeAcks decodes and validates the three required acknowledgements.
func abDecodeAcks(w http.ResponseWriter, req *http.Request) (abAckRequest, bool) {
	input, ok := abDecodeStrictJSON[abAckRequest](w, req)
	if !ok {
		return abAckRequest{}, false
	}
	if !input.AcknowledgeReview || !input.AcknowledgeDisruption || !input.AcknowledgeExclusiveWindow {
		http.Error(w, "review, disruption, and exclusive-window acknowledgements are required", http.StatusBadRequest)
		return abAckRequest{}, false
	}
	return input, true
}

// abAuditFinalization carries the audit context for one completed A/B
// mutation so the finalization helper takes a single contextual parameter.
// The transaction reports the actual outcome; the journal remains the durable
// record.
type abAuditFinalization struct {
	tx            *auditlog.Transaction
	phase         string
	outcome       benchmark.ABOutcome
	targetID      string
	modelID       string
	correlationID string
}

// abFinalizeAudit records the audit outcome for a completed A/B mutation and
// writes the shared audit-completion response when finalization fails, so an
// unknown outcome is never reported as success.
func abFinalizeAudit(r *Reloader, w http.ResponseWriter, final abAuditFinalization) bool {
	if err := abFinishAudit(final.tx, final.outcome, final.targetID, final.modelID, final.correlationID); err != nil {
		r.logger.Error("A/B "+final.phase+" audit completion failed", "error", err)
		http.Error(w, "audit completion unavailable; outcome unknown", http.StatusServiceUnavailable)
		return false
	}
	return true
}

// abStoredProposal loads the workflow's stored proposal and confirms its
// target is still configured in the current management configuration. It
// writes the exact not-found, type-changed, and target-changed responses and
// returns false when any check fails.
func abStoredProposal(w http.ResponseWriter, management *config.ManagementConfig, proposalID string) (modelconfig.Proposal, bool) {
	stored, err := modelconfig.LoadStoredProposal(management.ProposalStore.Directory, proposalID)
	if err != nil {
		http.Error(w, "proposal not found", http.StatusNotFound)
		return modelconfig.Proposal{}, false
	}
	proposal, ok := stored.(modelconfig.Proposal)
	if !ok {
		http.Error(w, "proposal type changed", http.StatusConflict)
		return modelconfig.Proposal{}, false
	}
	if _, ok := management.Targets[proposal.TargetID]; !ok {
		http.Error(w, abProposalTargetChangedMsg, http.StatusConflict)
		return modelconfig.Proposal{}, false
	}
	return proposal, true
}

// abFinishAudit finalizes an A/B audit transaction with the actual mutation
// outcome. The journal remains the durable record of the workflow; the audit
// transaction only reports what happened. An unknown outcome is recorded as
// unknown and never as success.
func abFinishAudit(tx *auditlog.Transaction, outcome benchmark.ABOutcome, targetID, modelID, correlationID string) error {
	if tx == nil {
		return nil
	}
	auditOutcome := "failed"
	switch outcome {
	case benchmark.ABOutcomeWritten:
		auditOutcome = "succeeded"
	case benchmark.ABOutcomeUnknown:
		auditOutcome = "unknown"
	}
	return finishAudit(tx, auditOutcome, targetID, modelID, correlationID)
}

// abPreValidDiff rejects a variant diff that the journal would refuse, so a
// bad diff fails before a proposal is saved.
func abPreValidDiff(diff []benchmark.ABSettingChange) bool {
	if len(diff) == 0 || len(diff) > abMaxVariantChanges {
		return false
	}
	seen := make(map[string]bool, len(diff))
	for _, change := range diff {
		if seen[change.Setting] || change.After == "" || change.Before == change.After {
			return false
		}
		seen[change.Setting] = true
	}
	return true
}

// abWorkflowGuard holds the management slot and the lifecycle lock for one A/B
// workflow mutation. releaseLock drops the lifecycle lock once so the handler
// can write its response and finalize its audit without holding it;
// releaseSlot drops the management slot once when the handler returns. Both are
// idempotent, so a handler may release either early and still defer the other.
type abWorkflowGuard struct {
	r        *Reloader
	lockHeld bool
	slotHeld bool
}

func (g *abWorkflowGuard) releaseLock() {
	if g == nil || !g.lockHeld {
		return
	}
	g.lockHeld = false
	g.r.lifecycleMu.Unlock()
}

func (g *abWorkflowGuard) releaseSlot() {
	if g == nil || !g.slotHeld {
		return
	}
	g.slotHeld = false
	<-g.r.managementSlots
}

// abAcquireWorkflowGuard takes the management slot and the lifecycle lock for
// one A/B workflow mutation and re-checks that the reloader state pointer has
// not changed. It returns the guard and false when the action is rejected.
// onBlocked, when set, records the not-written audit outcome before the
// rejection response so the audit is never written after the response.
func (r *Reloader) abAcquireWorkflowGuard(w http.ResponseWriter, state *reloaderState,
	onBlocked func()) (*abWorkflowGuard, bool) {
	select {
	case r.managementSlots <- struct{}{}:
	default:
		if onBlocked != nil {
			onBlocked()
		}
		http.Error(w, managementBusyMsg, http.StatusServiceUnavailable)
		return nil, false
	}
	guard := &abWorkflowGuard{r: r, slotHeld: true}
	r.lifecycleMu.Lock()
	guard.lockHeld = true
	if r.stopped || r.state.Load() != state {
		guard.releaseLock()
		if onBlocked != nil {
			onBlocked()
		}
		http.Error(w, managementConfigChangedMsg, http.StatusServiceUnavailable)
		guard.releaseSlot()
		return nil, false
	}
	return guard, true
}

func (r *Reloader) abWorkflowPropose(w http.ResponseWriter, req *http.Request, state *reloaderState,
	journal *benchmark.ABJournal, id string, workflowState benchmark.ABJournalState) {
	if !abPhaseAllowed(workflowState, benchmark.ABPhaseOpen) {
		http.Error(w, "workflow phase does not allow propose", http.StatusConflict)
		return
	}
	input, ok := abDecodeStrictJSON[abProposeRequest](w, req)
	if !ok {
		return
	}
	// The propose must bind to the workflow's persisted identity; a
	// cross-target or cross-model proposal is rejected before any proposal is
	// saved and before the journal advances.
	if input.TargetID != workflowState.Snapshot.TargetID || input.ModelID != workflowState.Snapshot.ModelID {
		http.Error(w, "proposal target or model does not match the workflow binding", http.StatusConflict)
		return
	}
	if state.management == nil || state.management.ProposalStore == nil {
		http.Error(w, "management store unavailable", http.StatusServiceUnavailable)
		return
	}
	target, ok := state.management.Targets[input.TargetID]
	if !ok {
		http.Error(w, abProposalTargetChangedMsg, http.StatusConflict)
		return
	}
	preview, err := modelconfig.PreviewTarget(target.Directory, target.Filename, input.TargetID, input.ModelID, input.Settings)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	diff := abVariantDiff(preview.Changes)
	if !abPreValidDiff(diff) {
		http.Error(w, "variant diff is invalid", http.StatusBadRequest)
		return
	}
	proposal, err := modelconfig.NewProposal(target.Directory, target.Filename, preview, input.Settings)
	if err != nil {
		http.Error(w, "could not create proposal", http.StatusServiceUnavailable)
		return
	}
	guard, ok := r.abAcquireWorkflowGuard(w, state, nil)
	if !ok {
		return
	}
	defer guard.releaseSlot()
	proposalDir := state.management.ProposalStore.Directory
	if err := modelconfig.SaveProposal(proposalDir, proposal); err != nil {
		guard.releaseLock()
		writeProposalError(w, err)
		return
	}
	next := benchmark.ABJournalSnapshot{
		SchemaVersion: benchmark.ABJournalSchemaVersion,
		WorkflowID:    id,
		Sequence:      workflowState.Sequence + 1,
		RecordedAt:    time.Now().UTC(),
		Phase:         benchmark.ABPhaseProposed,
		ProposalID:    proposal.ID,
		Revision:      preview.Revision,
		VariantDiff:   diff,
	}
	next = abCarryForward(workflowState.Snapshot, next)
	appendErr := journal.Append(id, workflowState.Sequence, next)
	guard.releaseLock()
	if appendErr != nil {
		r.writeABError(w, appendErr)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, map[string]any{
		"workflow_id": id,
		"phase":       next.Phase,
		"proposal_id": proposal.ID,
		"revision":    preview.Revision,
	})
}

func (r *Reloader) abWorkflowApply(w http.ResponseWriter, req *http.Request, state *reloaderState,
	journal *benchmark.ABJournal, id string, workflowState benchmark.ABJournalState) {
	if !abPhaseAllowed(workflowState, benchmark.ABPhaseProposed) {
		http.Error(w, "workflow phase does not allow apply", http.StatusConflict)
		return
	}
	if _, ok := abDecodeAcks(w, req); !ok {
		return
	}
	proposalID := workflowState.Snapshot.ProposalID
	if proposalID == "" {
		http.Error(w, "workflow has no proposal", http.StatusConflict)
		return
	}
	management := state.management
	if management == nil || management.ProposalStore == nil || management.BackupStore == nil {
		http.Error(w, "management store unavailable", http.StatusServiceUnavailable)
		return
	}
	proposalDir := management.ProposalStore.Directory
	backupDir := management.BackupStore.Directory
	proposal, ok := abStoredProposal(w, management, proposalID)
	if !ok {
		return
	}
	target := management.Targets[proposal.TargetID]
	tx, err := r.beginAdminAudit(req, "ab.workflow.apply", proposal.TargetID, proposal.ModelID, proposalID)
	if err != nil {
		http.Error(w, auditStoreUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	guard, ok := r.abAcquireWorkflowGuard(w, state, func() {
		_ = abFinishAudit(tx, benchmark.ABOutcomeNotWritten, proposal.TargetID, proposal.ModelID, proposalID)
	})
	if !ok {
		return
	}
	defer guard.releaseSlot()
	intent := benchmark.ABJournalSnapshot{
		SchemaVersion: benchmark.ABJournalSchemaVersion,
		WorkflowID:    id,
		Sequence:      workflowState.Sequence + 1,
		RecordedAt:    time.Now().UTC(),
		Phase:         benchmark.ABPhaseApplyIntent,
	}
	intent = abCarryForward(workflowState.Snapshot, intent)
	if err := journal.Append(id, workflowState.Sequence, intent); err != nil {
		guard.releaseLock()
		_ = abFinishAudit(tx, benchmark.ABOutcomeNotWritten, proposal.TargetID, proposal.ModelID, proposalID)
		r.writeABError(w, err)
		return
	}
	result, applyErr := modelconfig.ApplyStoredProposal(proposalDir, proposalID,
		target.Directory, target.Filename, proposal.TargetID, backupDir, management.BackupStore.MaxBackups)
	outcome := abOutcomeFromMutation(result, applyErr)
	// The mutation outcome and the durably recorded backup reference decide
	// where the workflow continues. Unknown routes to needs_review with no
	// further automated actions; written without a valid backup reference also
	// routes to needs_review, preserving the written fact in limitations;
	// not_written stays applied so cancel is the only legal continuation.
	route := abApplyRouting(outcome, result.BackupID)
	resolved := benchmark.ABJournalSnapshot{
		SchemaVersion: benchmark.ABJournalSchemaVersion,
		WorkflowID:    id,
		Sequence:      workflowState.Sequence + 2,
		RecordedAt:    time.Now().UTC(),
		Phase:         route.Phase,
		Outcome:       route.Outcome,
		BackupID:      route.BackupID,
		Limitations:   route.Limitations,
	}
	resolved = abCarryForward(intent, resolved)
	appendErr := journal.Append(id, workflowState.Sequence+1, resolved)
	guard.releaseLock()
	if appendErr != nil {
		_ = abFinishAudit(tx, outcome, proposal.TargetID, proposal.ModelID, proposalID)
		r.writeABError(w, appendErr)
		return
	}
	if !abFinalizeAudit(r, w, abAuditFinalization{
		tx:            tx,
		phase:         "apply",
		outcome:       outcome,
		targetID:      proposal.TargetID,
		modelID:       proposal.ModelID,
		correlationID: proposalID,
	}) {
		return
	}
	code := http.StatusOK
	if route.Phase != benchmark.ABPhaseApplied || route.Outcome != benchmark.ABOutcomeWritten {
		code = http.StatusServiceUnavailable
	}
	writeJSON(r.logger, w, code, map[string]any{
		"workflow_id": id,
		"phase":       resolved.Phase,
		"outcome":     route.Outcome,
		"backup_id":   route.BackupID,
	})
}

// abResolveBackupRecord resolves the workflow snapshot's backup reference to
// the exact stored backup bound to this workflow. The record must exist, be
// readable, and carry the same target, model, proposal, and source revision as
// the journal snapshot. It fails closed — 409 when the written-outcome evidence
// is absent or the binding mismatches, 404 when the record is missing, 503 when
// the store is unavailable or the record is corrupt — so confirm, measure, and
// restore never advance the journal over a backup that no longer matches the
// workflow. The written outcome itself is never relabeled; only the action is
// rejected for inspection.
func abResolveBackupRecord(w http.ResponseWriter, state *reloaderState,
	snapshot benchmark.ABJournalSnapshot) (modelconfig.BackupInfo, bool) {
	if !abHasWrittenBackup(snapshot) {
		http.Error(w, "requires a written apply outcome with a recorded backup", http.StatusConflict)
		return modelconfig.BackupInfo{}, false
	}
	management := state.management
	if management == nil || management.BackupStore == nil {
		http.Error(w, "backup store unavailable", http.StatusServiceUnavailable)
		return modelconfig.BackupInfo{}, false
	}
	record, err := modelconfig.ReadBackupInfo(management.BackupStore.Directory, snapshot.BackupID)
	if err != nil {
		if errors.Is(err, modelconfig.ErrBackupNotFound) {
			http.Error(w, "backup record missing", http.StatusNotFound)
		} else {
			http.Error(w, "backup record unreadable or corrupt", http.StatusServiceUnavailable)
		}
		return modelconfig.BackupInfo{}, false
	}
	if record.TargetID != snapshot.TargetID || record.ModelID != snapshot.ModelID ||
		record.ProposalID != snapshot.ProposalID || record.SourceRevision != snapshot.Revision {
		http.Error(w, "backup record does not match the workflow binding", http.StatusConflict)
		return modelconfig.BackupInfo{}, false
	}
	return record, true
}

func (r *Reloader) abWorkflowConfirm(w http.ResponseWriter, req *http.Request, state *reloaderState,
	journal *benchmark.ABJournal, id string, workflowState benchmark.ABJournalState) {
	if !abPhaseAllowed(workflowState, benchmark.ABPhaseApplied) {
		http.Error(w, "workflow phase does not allow confirm", http.StatusConflict)
		return
	}
	input, ok := abDecodeStrictJSON[abConfirmRequest](w, req)
	if !ok {
		return
	}
	// Activation is recorded only on an explicit confirmation. An empty,
	// missing, or false value — and any unknown field — is rejected without
	// advancing the journal.
	if !input.ConfirmActivation {
		http.Error(w, "explicit activation confirmation is required", http.StatusBadRequest)
		return
	}
	// Confirmation is only legal over a written apply outcome whose backup
	// record still resolves to the exact stored backup bound to this workflow;
	// a missing, corrupt, or mismatched record is rejected for inspection
	// without advancing the journal.
	if _, ok := abResolveBackupRecord(w, state, workflowState.Snapshot); !ok {
		return
	}
	guard, ok := r.abAcquireWorkflowGuard(w, state, nil)
	if !ok {
		return
	}
	defer guard.releaseSlot()
	now := time.Now().UTC()
	next := benchmark.ABJournalSnapshot{
		SchemaVersion:       benchmark.ABJournalSchemaVersion,
		WorkflowID:          id,
		Sequence:            workflowState.Sequence + 1,
		RecordedAt:          now,
		Phase:               benchmark.ABPhaseConfirmed,
		Outcome:             benchmark.ABOutcomeWritten,
		Activation:          benchmark.ABActivationOperatorConfirmed,
		OperatorConfirmedAt: &now,
	}
	next = abCarryForward(workflowState.Snapshot, next)
	appendErr := journal.Append(id, workflowState.Sequence, next)
	guard.releaseLock()
	if appendErr != nil {
		r.writeABError(w, appendErr)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, map[string]any{
		"workflow_id":           id,
		"phase":                 next.Phase,
		"activation":            next.Activation,
		"operator_confirmed_at": next.OperatorConfirmedAt,
	})
}

// abMeasurePairCompatible reports whether two pre-existing run reports form a
// compatible baseline/candidate pair for the workflow's bound model. It checks
// the bound model identity, backend, workload version/mode/retrieval settings,
// and the request-shaping settings (temperature, top-p, max output,
// repetitions, cache state) that define comparability. Divergent measured
// cache/timing observations are comparison results, not incompatibilities, so
// they are never checked here.
func abMeasurePairCompatible(boundModel string, baseline, candidate benchmark.RunRecord) error {
	if baseline.Requested.Model != boundModel || candidate.Requested.Model != boundModel {
		return errors.New("run model does not match the workflow binding")
	}
	if baseline.Requested.Backend != candidate.Requested.Backend {
		return errors.New("runs use different backends")
	}
	if baseline.WorkloadVersion != candidate.WorkloadVersion {
		return errors.New("runs use different workload versions")
	}
	baselineMode := abNormalizedWorkloadMode(baseline)
	candidateMode := abNormalizedWorkloadMode(candidate)
	if baselineMode != candidateMode {
		return errors.New("runs use different workload modes")
	}
	baselineRetrieval := baseline.Requested.Retrieval
	candidateRetrieval := candidate.Requested.Retrieval
	if baselineMode == benchmark.WorkloadRetrieval {
		if baselineRetrieval == nil || candidateRetrieval == nil || *baselineRetrieval != *candidateRetrieval {
			return errors.New("runs use different retrieval settings")
		}
	} else if baselineRetrieval != nil || candidateRetrieval != nil {
		return errors.New("runs use different retrieval settings")
	}
	if baseline.Requested.Temperature != candidate.Requested.Temperature ||
		baseline.Requested.TopP != candidate.Requested.TopP ||
		baseline.Requested.MaxOutput != candidate.Requested.MaxOutput ||
		baseline.Requested.Repetitions != candidate.Requested.Repetitions ||
		baseline.Requested.CacheState != candidate.Requested.CacheState ||
		baseline.Requested.CacheEvidence != candidate.Requested.CacheEvidence {
		return errors.New("runs use different request settings")
	}
	return nil
}

// abNormalizedWorkloadMode maps the omitted mode to the standard default so
// "" and "standard" compare equal, mirroring the benchmark validator.
func abNormalizedWorkloadMode(record benchmark.RunRecord) benchmark.WorkloadMode {
	if record.Requested.WorkloadMode == "" {
		return benchmark.WorkloadStandard
	}
	return record.Requested.WorkloadMode
}

func (r *Reloader) abWorkflowMeasure(w http.ResponseWriter, req *http.Request, state *reloaderState,
	journal *benchmark.ABJournal, id string, workflowState benchmark.ABJournalState) {
	if !abPhaseAllowed(workflowState, benchmark.ABPhaseConfirmed) {
		http.Error(w, "workflow phase does not allow measure", http.StatusConflict)
		return
	}
	input, ok := abDecodeStrictJSON[abMeasureRequest](w, req)
	if !ok {
		return
	}
	// A baseline and candidate that are the same run record are not a
	// meaningful two-run comparison; reject before any journal advance.
	if input.BaselineRunID == "" || input.CandidateRunID == "" ||
		input.BaselineRunID == input.CandidateRunID {
		http.Error(w, "baseline and candidate run IDs must differ", http.StatusBadRequest)
		return
	}
	reportDir := r.benchmark.config.ReportDirectory
	baseline, err := benchmark.ReadRun(reportDir, input.BaselineRunID)
	if err != nil {
		http.Error(w, "baseline run not found", http.StatusBadRequest)
		return
	}
	candidate, err := benchmark.ReadRun(reportDir, input.CandidateRunID)
	if err != nil {
		http.Error(w, "candidate run not found", http.StatusBadRequest)
		return
	}
	// The linked runs must be a compatible pair for the bound model before
	// the journal records the measurement. Invalid pairs leave the journal
	// untouched; the exact caller-supplied run IDs are only preserved when
	// the pair is valid.
	if err := abMeasurePairCompatible(workflowState.Snapshot.ModelID, baseline, candidate); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := benchmark.Compare(baseline, candidate); err != nil {
		http.Error(w, "run pair is not comparable", http.StatusBadRequest)
		return
	}
	// Measurement is only legal over a written apply outcome whose backup
	// record still resolves to the exact stored backup bound to this workflow;
	// the handler enforces that regardless of the client.
	if _, ok := abResolveBackupRecord(w, state, workflowState.Snapshot); !ok {
		return
	}
	guard, ok := r.abAcquireWorkflowGuard(w, state, nil)
	if !ok {
		return
	}
	defer guard.releaseSlot()
	next := benchmark.ABJournalSnapshot{
		SchemaVersion:  benchmark.ABJournalSchemaVersion,
		WorkflowID:     id,
		Sequence:       workflowState.Sequence + 1,
		RecordedAt:     time.Now().UTC(),
		Phase:          benchmark.ABPhaseMeasured,
		Outcome:        benchmark.ABOutcomeWritten,
		BaselineRunID:  input.BaselineRunID,
		CandidateRunID: input.CandidateRunID,
	}
	next = abCarryForward(workflowState.Snapshot, next)
	err = journal.Append(id, workflowState.Sequence, next)
	guard.releaseLock()
	if err != nil {
		r.writeABError(w, err)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, map[string]any{
		"workflow_id":      id,
		"phase":            next.Phase,
		"baseline_run_id":  input.BaselineRunID,
		"candidate_run_id": input.CandidateRunID,
	})
}

func (r *Reloader) abWorkflowRestore(w http.ResponseWriter, req *http.Request, state *reloaderState,
	journal *benchmark.ABJournal, id string, workflowState benchmark.ABJournalState) {
	if !abPhaseAllowed(workflowState, benchmark.ABPhaseApplied, benchmark.ABPhaseConfirmed, benchmark.ABPhaseMeasured) {
		http.Error(w, "workflow phase does not allow restore", http.StatusConflict)
		return
	}
	if _, ok := abDecodeAcks(w, req); !ok {
		return
	}
	// Restore is only legal over a written apply outcome whose backup record
	// still resolves to the exact stored backup bound to this workflow; an
	// unknown, not_written, missing, corrupt, or mismatched record cannot
	// restore.
	backup, ok := abResolveBackupRecord(w, state, workflowState.Snapshot)
	if !ok {
		return
	}
	backupID := workflowState.Snapshot.BackupID
	management := state.management
	backupDir := management.BackupStore.Directory
	// The binding check guarantees the record's target equals the workflow's
	// bound target; select the target from the snapshot binding.
	target, ok := management.Targets[workflowState.Snapshot.TargetID]
	if !ok {
		http.Error(w, abProposalTargetChangedMsg, http.StatusConflict)
		return
	}
	tx, err := r.beginAdminAudit(req, "ab.workflow.restore", backup.TargetID, "", backupID)
	if err != nil {
		http.Error(w, auditStoreUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	guard, ok := r.abAcquireWorkflowGuard(w, state, func() {
		_ = abFinishAudit(tx, benchmark.ABOutcomeNotWritten, backup.TargetID, "", backupID)
	})
	if !ok {
		return
	}
	defer guard.releaseSlot()
	intent := benchmark.ABJournalSnapshot{
		SchemaVersion: benchmark.ABJournalSchemaVersion,
		WorkflowID:    id,
		Sequence:      workflowState.Sequence + 1,
		RecordedAt:    time.Now().UTC(),
		Phase:         benchmark.ABPhaseRestoreIntent,
	}
	intent = abCarryForward(workflowState.Snapshot, intent)
	if err := journal.Append(id, workflowState.Sequence, intent); err != nil {
		guard.releaseLock()
		_ = abFinishAudit(tx, benchmark.ABOutcomeNotWritten, backup.TargetID, "", backupID)
		r.writeABError(w, err)
		return
	}
	result, rollbackErr := modelconfig.RollbackStoredBackup(target.Directory, target.Filename,
		backup.TargetID, backupDir, backupID, management.BackupStore.MaxBackups)
	outcome := abOutcomeFromMutation(result, rollbackErr)
	restored := benchmark.ABJournalSnapshot{
		SchemaVersion:  benchmark.ABJournalSchemaVersion,
		WorkflowID:     id,
		Sequence:       workflowState.Sequence + 2,
		RecordedAt:     time.Now().UTC(),
		Phase:          benchmark.ABPhaseRestored,
		RestoreOutcome: outcome,
	}
	restored = abCarryForward(intent, restored)
	if err := journal.Append(id, workflowState.Sequence+1, restored); err != nil {
		guard.releaseLock()
		_ = abFinishAudit(tx, outcome, backup.TargetID, "", backupID)
		r.writeABError(w, err)
		return
	}
	completion := benchmark.ABPhaseNeedsReview
	if outcome == benchmark.ABOutcomeWritten {
		completion = benchmark.ABPhaseCompleted
	}
	completed := benchmark.ABJournalSnapshot{
		SchemaVersion:  benchmark.ABJournalSchemaVersion,
		WorkflowID:     id,
		Sequence:       workflowState.Sequence + 3,
		RecordedAt:     time.Now().UTC(),
		Phase:          completion,
		RestoreOutcome: outcome,
	}
	completed = abCarryForward(restored, completed)
	appendErr := journal.Append(id, workflowState.Sequence+2, completed)
	guard.releaseLock()
	if appendErr != nil {
		_ = abFinishAudit(tx, outcome, backup.TargetID, "", backupID)
		r.writeABError(w, appendErr)
		return
	}
	if !abFinalizeAudit(r, w, abAuditFinalization{
		tx:            tx,
		phase:         "restore",
		outcome:       outcome,
		targetID:      backup.TargetID,
		correlationID: backupID,
	}) {
		return
	}
	code := http.StatusOK
	if outcome != benchmark.ABOutcomeWritten {
		code = http.StatusServiceUnavailable
	}
	writeJSON(r.logger, w, code, map[string]any{
		"workflow_id":     id,
		"phase":           completed.Phase,
		"restore_outcome": outcome,
	})
}

func (r *Reloader) abWorkflowCancel(w http.ResponseWriter, req *http.Request, state *reloaderState,
	journal *benchmark.ABJournal, id string, workflowState benchmark.ABJournalState) {
	if !abPhaseAllowed(workflowState,
		benchmark.ABPhaseOpen, benchmark.ABPhaseProposed,
		benchmark.ABPhaseApplied, benchmark.ABPhaseConfirmed, benchmark.ABPhaseMeasured) {
		http.Error(w, "workflow phase does not allow cancel", http.StatusConflict)
		return
	}
	guard, ok := r.abAcquireWorkflowGuard(w, state, nil)
	if !ok {
		return
	}
	defer guard.releaseSlot()
	next := benchmark.ABJournalSnapshot{
		SchemaVersion: benchmark.ABJournalSchemaVersion,
		WorkflowID:    id,
		Sequence:      workflowState.Sequence + 1,
		RecordedAt:    time.Now().UTC(),
		Phase:         benchmark.ABPhaseCanceled,
	}
	next = abCarryForward(workflowState.Snapshot, next)
	err := journal.Append(id, workflowState.Sequence, next)
	guard.releaseLock()
	if err != nil {
		r.writeABError(w, err)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, map[string]any{
		"workflow_id": id,
		"phase":       next.Phase,
	})
}

// writeABError maps an A/B workflow error to an HTTP response.
func (r *Reloader) writeABError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, benchmark.ErrABWorkflowNotFound):
		http.Error(w, "workflow not found", http.StatusNotFound)
	case errors.Is(err, benchmark.ErrABJournalStale):
		http.Error(w, "workflow state is stale", http.StatusConflict)
	case errors.Is(err, modelconfig.ErrProposalNotFound):
		http.Error(w, "proposal not found", http.StatusNotFound)
	case errors.Is(err, modelconfig.ErrProposalTarget), errors.Is(err, modelconfig.ErrProposalStale),
		errors.Is(err, modelconfig.ErrProposalReview):
		http.Error(w, "proposal no longer matches", http.StatusConflict)
	case errors.Is(err, errABAck):
		http.Error(w, "acknowledgements required", http.StatusBadRequest)
	default:
		http.Error(w, "A/B workflow action failed", http.StatusServiceUnavailable)
	}
}
