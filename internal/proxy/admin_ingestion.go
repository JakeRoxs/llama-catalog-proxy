package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/identity"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/ingestion"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

// Admin management ingestion and creation adapters expose the same-origin
// management workflows under /admin/api/v1/management without re-entering the
// management listener: the outer handler already enforced the OIDC role and
// CSRF/origin checks, and no management bearer token is synthesized or
// forwarded. Each adapter mirrors the management listener's exact validation,
// locking, and error dispositions in-process, and audits high-impact mutations
// fail-closed through beginAdminAudit/finishAdminMutation.

var (
	adminIngestionJobID         = regexp.MustCompile(`^ingest-[0-9a-f]{32}$`)
	adminCreationProposalID     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	errAdminCreationUnavailable = errors.New("management configuration changed or ingestion unavailable")
	errAdminConfigChanged       = errors.New(managementConfigChangedMsg)
)

// adminIngestionRequestGuard rejects query strings, forced queries, and raw
// paths on the admin management surface. It returns true when the request was
// rejected and a response was already written.
func adminIngestionRequestGuard(w http.ResponseWriter, req *http.Request) bool {
	if req.URL.RawQuery != "" || req.URL.ForceQuery || req.URL.RawPath != "" {
		http.Error(w, invalidRequestMsg, http.StatusBadRequest)
		return true
	}
	return false
}

// adminManagementReady reports whether the management configuration is
// available for an admin management request, writing the shared unavailable
// response when it is not.
func adminManagementReady(w http.ResponseWriter, state *reloaderState) bool {
	if state.management == nil {
		http.Error(w, managementUnavailableMsg, http.StatusServiceUnavailable)
		return false
	}
	return true
}

// adminAuditTargetFields normalizes audit target/model fields so the audit
// store never rejects an event: invalid or oversized values are omitted.
func adminAuditTargetFields(targetID, modelID string) (string, string) {
	if !identity.ValidNodeID(targetID) || targetID == "." || targetID == ".." {
		targetID = ""
	}
	if !identity.ValidModelComponent(modelID) {
		modelID = ""
	}
	return targetID, modelID
}

func (r *Reloader) adminServeIngestion(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	if adminIngestionRequestGuard(w, req) {
		return
	}
	if !adminManagementReady(w, state) {
		return
	}
	if r.ingestion == nil || r.ingestion.jobs == nil {
		http.NotFound(w, req)
		return
	}
	const base = adminManagementPath + "/ingestion/"
	if !strings.HasPrefix(req.URL.Path, base) {
		http.NotFound(w, req)
		return
	}
	segs := strings.Split(strings.TrimPrefix(req.URL.Path, base), "/")
	switch segs[0] {
	case "jobs":
		r.adminIngestionJobs(w, req, state, segs)
	case "records":
		r.adminServeIngestionRecords(w, req, state)
	default:
		http.NotFound(w, req)
	}
}

// adminIngestionJobs dispatches the admin ingestion job routes. segs always
// starts with "jobs"; the remaining segments select start, status, or cancel
// and every malformed shape receives the management listener's 404.
func (r *Reloader) adminIngestionJobs(w http.ResponseWriter, req *http.Request, state *reloaderState, segs []string) {
	switch len(segs) {
	case 1:
		if req.Method != http.MethodPost {
			http.NotFound(w, req)
			return
		}
		r.adminIngestionJobStart(w, req, state)
	case 2:
		r.adminIngestionJobStatusRoute(w, req, state, segs)
	case 3:
		r.adminIngestionJobCancelRoute(w, req, state, segs)
	default:
		http.NotFound(w, req)
	}
}

// adminIngestionJobStatusRoute validates the job status route shape — a GET
// with the literal "current" id or a valid job id — and delegates to the
// locked status lookup.
func (r *Reloader) adminIngestionJobStatusRoute(w http.ResponseWriter, req *http.Request, state *reloaderState, segs []string) {
	if req.Method != http.MethodGet {
		http.NotFound(w, req)
		return
	}
	id := segs[1]
	if id != "current" && !adminIngestionJobID.MatchString(id) {
		http.NotFound(w, req)
		return
	}
	r.adminIngestionJobStatus(w, req, state, id)
}

// adminIngestionJobCancelRoute validates the cancel route shape — POST, no
// request body, valid job id — and delegates to the locked cancel.
func (r *Reloader) adminIngestionJobCancelRoute(w http.ResponseWriter, req *http.Request, state *reloaderState, segs []string) {
	if segs[2] != "cancel" || req.Method != http.MethodPost {
		http.NotFound(w, req)
		return
	}
	if req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
		http.Error(w, "request body not allowed", http.StatusBadRequest)
		return
	}
	id := segs[1]
	if !adminIngestionJobID.MatchString(id) {
		http.NotFound(w, req)
		return
	}
	r.adminIngestionJobCancel(w, req, state, id)
}

// adminIngestionJobStart audits and starts an ingestion job. The policy and
// source validation run before the audit so invalid bodies never open a
// transaction; the audit transaction is closed before the job outcome is
// mapped, and a failed audit completion suppresses the job response.
func (r *Reloader) adminIngestionJobStart(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	input, message := decodeIngestionJobStart(req)
	if message != "" {
		http.Error(w, message, http.StatusBadRequest)
		return
	}
	tx, err := r.beginAdminAudit(req, "ingestion.job.start", "", "", "")
	if err != nil {
		http.Error(w, auditStoreUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	job, err := r.beginIngestionJob(state, input)
	if !r.finishAdminMutation(w, tx, err, "", "", "") {
		return
	}
	if err != nil {
		writeIngestionJobStartError(w, r.logger, err)
		return
	}
	writeJSON(r.logger, w, http.StatusAccepted, job)
}

// adminIngestionJobStatus mirrors the management listener's locked status
// lookup: a changed or stopped configuration is reported as unavailable and
// any unknown job id is a 404.
func (r *Reloader) adminIngestionJobStatus(w http.ResponseWriter, req *http.Request, state *reloaderState, id string) {
	r.lifecycleMu.Lock()
	if r.stopped || r.state.Load() != state {
		r.lifecycleMu.Unlock()
		http.Error(w, ingestionManagementConfigChangedOrServiceStoppedMsg, http.StatusServiceUnavailable)
		return
	}
	job, err := r.statusIngestionJob(id)
	r.lifecycleMu.Unlock()
	if err != nil {
		http.NotFound(w, req)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, job)
}

// adminIngestionJobCancel mirrors the management listener's locked cancel:
// unknown job 404, finished job 409, and acceptance 202. The mutation is
// audited fail-closed.
func (r *Reloader) adminIngestionJobCancel(w http.ResponseWriter, req *http.Request, state *reloaderState, id string) {
	tx, err := r.beginAdminAudit(req, "ingestion.job.cancel", id, "", "")
	if err != nil {
		http.Error(w, auditStoreUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	r.lifecycleMu.Lock()
	if r.stopped || r.state.Load() != state {
		r.lifecycleMu.Unlock()
		if r.finishAdminMutation(w, tx, errIngestionJobStateUnavailable, id, "", "") {
			http.Error(w, ingestionManagementConfigChangedOrServiceStoppedMsg, http.StatusServiceUnavailable)
		}
		return
	}
	err = r.cancelIngestionJob(id)
	r.lifecycleMu.Unlock()
	if !r.finishAdminMutation(w, tx, err, id, "", "") {
		return
	}
	if err != nil {
		if errors.Is(err, ingestion.ErrJobNotFound) {
			http.NotFound(w, req)
		} else {
			http.Error(w, "ingestion job already finished", http.StatusConflict)
		}
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// adminServeIngestionRecords serves the admin records routes. The parser
// consumes and validates the acknowledge body exactly once; list and read
// requests are delegated to the shared records handler, while acknowledge runs
// under the lifecycle lock with a fail-closed audit transaction.
func (r *Reloader) adminServeIngestionRecords(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	const path = adminManagementPath + "/ingestion/records"
	parsed, err := parseIngestionRecordRequest(w, req, path)
	if err != nil {
		return
	}
	if parsed.action != ingestionRecordAcknowledge {
		r.serveIngestionRecords(w, req, state, path)
		return
	}
	tx, err := r.beginAdminAudit(req, "ingestion.record.acknowledge", parsed.id, "", "")
	if err != nil {
		http.Error(w, auditStoreUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	r.lifecycleMu.Lock()
	if r.stopped || r.state.Load() != state {
		r.lifecycleMu.Unlock()
		if r.finishAdminMutation(w, tx, errIngestionJobStateUnavailable, parsed.id, "", "") {
			http.Error(w, ingestionManagementConfigChangedOrServiceStoppedMsg, http.StatusServiceUnavailable)
		}
		return
	}
	result := r.performIngestionRecordOperation(parsed.action, parsed.id)
	r.lifecycleMu.Unlock()
	if !r.finishAdminMutation(w, tx, result.err, parsed.id, "", "") {
		return
	}
	if result.err != nil {
		mapIngestionRecordError(w, req, r.logger, result.err, false)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, result.record)
}

// adminServeCreationPreview serves the admin creation preview. It mirrors the
// management listener's preview route: the management slot serializes it and
// serveCreation applies the exact origin, method, body, and JSON guards.
func (r *Reloader) adminServeCreationPreview(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	if adminIngestionRequestGuard(w, req) {
		return
	}
	if !adminManagementReady(w, state) {
		return
	}
	select {
	case r.managementSlots <- struct{}{}:
		defer func() { <-r.managementSlots }()
	default:
		http.Error(w, managementBusyMsg, http.StatusServiceUnavailable)
		return
	}
	r.serveCreation(w, req, state, false, r.adminAuth.config.AllowHTTPOrigin)
}

// adminServeCreationProposal stores a creation proposal from an exact preview
// plus its three review digests. The audit transaction records the target and
// model when they satisfy the audit identity rules and is closed before the
// proposal outcome is written.
func (r *Reloader) adminServeCreationProposal(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	if adminIngestionRequestGuard(w, req) {
		return
	}
	if !adminManagementReady(w, state) {
		return
	}
	select {
	case r.managementSlots <- struct{}{}:
		defer func() { <-r.managementSlots }()
	default:
		http.Error(w, managementBusyMsg, http.StatusServiceUnavailable)
		return
	}
	data, handled := serveCreationGuards(w, req, r.adminAuth.config.AllowHTTPOrigin)
	if handled {
		return
	}
	input, sourceRevision, artifactRevision, reviewRevision, err := decodeCreationBody(data, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	target, ok := state.management.Targets[input.TargetID]
	if !ok {
		http.NotFound(w, req)
		return
	}
	targetID, modelID := adminAuditTargetFields(input.TargetID, input.ModelID)
	tx, err := r.beginAdminAudit(req, "creation.proposal.create", targetID, modelID, "")
	if err != nil {
		http.Error(w, auditStoreUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	result, ready, err := r.runCreationOperation(state, input, target, true, sourceRevision, artifactRevision, reviewRevision)
	if !ready {
		if r.finishAdminMutation(w, tx, errAdminCreationUnavailable, targetID, modelID, "") {
			http.Error(w, errAdminCreationUnavailable.Error(), http.StatusServiceUnavailable)
		}
		return
	}
	if !r.finishAdminMutation(w, tx, err, targetID, modelID, "") {
		return
	}
	if err != nil {
		writeCreationError(w, err)
		return
	}
	writeJSON(r.logger, w, http.StatusCreated, result)
}

// adminServeCreationProposalAction dispatches the verify, catalog, and apply
// actions on a creation proposal. The proposal id must be exactly 32 lowercase
// hex characters and the action suffix must be exact; anything else is a 404.
func (r *Reloader) adminServeCreationProposalAction(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	if adminIngestionRequestGuard(w, req) {
		return
	}
	const base = adminManagementPath + "/creation/proposals/"
	if !strings.HasPrefix(req.URL.Path, base) {
		http.NotFound(w, req)
		return
	}
	segs := strings.Split(strings.TrimPrefix(req.URL.Path, base), "/")
	if len(segs) != 2 || segs[0] == "" || segs[1] == "" || !adminCreationProposalID.MatchString(segs[0]) {
		http.NotFound(w, req)
		return
	}
	id := segs[0]
	switch segs[1] {
	case "verify":
		if req.Method != http.MethodPost {
			http.NotFound(w, req)
			return
		}
		if req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
			http.Error(w, "verification does not accept a request body", http.StatusBadRequest)
			return
		}
		directory, ok := r.adminProposalStoreDirectory(w, state)
		if !ok {
			return
		}
		select {
		case r.managementSlots <- struct{}{}:
			defer func() { <-r.managementSlots }()
		default:
			http.Error(w, managementBusyMsg, http.StatusServiceUnavailable)
			return
		}
		r.verifyProposal(w, state, directory, id)
	case "catalog":
		directory, ok := r.adminProposalStoreDirectory(w, state)
		if !ok {
			return
		}
		select {
		case r.managementSlots <- struct{}{}:
			defer func() { <-r.managementSlots }()
		default:
			http.Error(w, managementBusyMsg, http.StatusServiceUnavailable)
			return
		}
		r.serveCreationCatalog(w, req, state, directory, id, r.adminAuth.config.AllowHTTPOrigin)
	case "apply":
		r.adminCreationMutation(w, req, state, "apply", id)
	default:
		http.NotFound(w, req)
	}
}

// adminServeCreationRollback dispatches the backup rollback route. The backup
// id must be exactly 32 lowercase hex characters and the suffix must be
// exactly "rollback"; anything else is a 404.
func (r *Reloader) adminServeCreationRollback(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	if adminIngestionRequestGuard(w, req) {
		return
	}
	const base = adminManagementPath + "/creation/backups/"
	if !strings.HasPrefix(req.URL.Path, base) {
		http.NotFound(w, req)
		return
	}
	segs := strings.Split(strings.TrimPrefix(req.URL.Path, base), "/")
	if len(segs) != 2 || segs[1] != "rollback" || !adminCreationProposalID.MatchString(segs[0]) {
		http.NotFound(w, req)
		return
	}
	r.adminCreationMutation(w, req, state, "rollback", segs[0])
}

// adminProposalStoreDirectory resolves the proposal store directory for the
// read-only proposal actions. It writes the shared store-unavailable error and
// returns false when the store is not configured.
func (r *Reloader) adminProposalStoreDirectory(w http.ResponseWriter, state *reloaderState) (string, bool) {
	if state.management == nil || state.management.ProposalStore == nil {
		writeProposalError(w, modelconfig.ErrProposalStore)
		return "", false
	}
	return state.management.ProposalStore.Directory, true
}

// adminCreationMutation serves the admin apply and rollback mutations. It
// mirrors serveMutation exactly — method, content type, slot, body limits,
// JSON validation, the three acknowledgements, the lifecycle recheck, and the
// mutation outcome mapping — and adds a fail-closed audit transaction keyed by
// the proposal or backup id as the correlation id.
func (r *Reloader) adminCreationMutation(w http.ResponseWriter, req *http.Request, state *reloaderState, operation, id string) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	contentType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" || req.Header.Get("Content-Encoding") != "" {
		http.Error(w, "JSON request required", http.StatusUnsupportedMediaType)
		return
	}
	select {
	case r.managementSlots <- struct{}{}:
		defer func() { <-r.managementSlots }()
	default:
		http.Error(w, managementBusyMsg, http.StatusServiceUnavailable)
		return
	}
	if req.Body == nil {
		http.Error(w, "request body required", http.StatusBadRequest)
		return
	}
	data, err := io.ReadAll(io.LimitReader(req.Body, maxManagementRequest+1))
	if err != nil {
		http.Error(w, "request could not be read", http.StatusBadRequest)
		return
	}
	if len(data) > maxManagementRequest {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	var input struct {
		AcknowledgeReview          bool `json:"acknowledge_review"`
		AcknowledgeDisruption      bool `json:"acknowledge_disruption"`
		AcknowledgeExclusiveWindow bool `json:"acknowledge_exclusive_window"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if validateManagementJSON(data) != nil || decoder.Decode(&input) != nil ||
		!input.AcknowledgeReview || !input.AcknowledgeDisruption || !input.AcknowledgeExclusiveWindow {
		http.Error(w, "review, disruption, and exclusive-window acknowledgements are required", http.StatusBadRequest)
		return
	}
	action := "creation.proposal.apply"
	if operation != "apply" {
		action = "creation.backup.rollback"
	}
	tx, err := r.beginAdminAudit(req, action, "", "", id)
	if err != nil {
		http.Error(w, auditStoreUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	r.lifecycleMu.Lock()
	if r.stopped || r.state.Load() != state {
		r.lifecycleMu.Unlock()
		if r.finishAdminMutation(w, tx, errAdminConfigChanged, "", "", id) {
			http.Error(w, managementConfigChangedMsg, http.StatusServiceUnavailable)
		}
		return
	}
	result, err := r.runMutation(state, operation, id)
	r.lifecycleMu.Unlock()
	if !r.finishAdminMutation(w, tx, err, "", "", id) {
		return
	}
	response, code := mutationOutcome(result, err)
	r.logger.Info("management mutation", "operation", operation, "status", response.Status,
		"durability", response.Durability, "error", response.Error)
	writeJSON(r.logger, w, code, response)
}
