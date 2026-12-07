package proxy

import (
	"net/http"
	"strings"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

// adminOwnerReviewPath is the OIDC-admin BFF prefix for owner-side delegated
// review operations. These handlers call the local delegated stores in-process;
// they never forward to the management listener and never surface the backup
// token. There is deliberately no retry route: review only records that an
// unknown outcome was reviewed.
const adminOwnerReviewPath = adminManagementPath + "/owner"

const delegatedStoresUnavailableMsg = "delegated stores unavailable"

func (r *Reloader) serveAdminOwnerReview(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	subject, ok := r.adminAuth.RequireRole(req, "administer_federation")
	if !ok {
		r.auditDeniedAdminRole(req)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	req = withAdminAuditPrincipal(req, subject, "administer_federation")
	if req.Method != http.MethodGet && !r.adminAuth.RequireCSRF(req) {
		r.auditDeniedAdminRole(req)
		http.Error(w, "invalid CSRF token or origin", http.StatusForbidden)
		return
	}
	state := r.state.Load()
	if state == nil {
		http.Error(w, managementUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	r.dispatchAdminOwnerReview(w, req, state)
}

func (r *Reloader) dispatchAdminOwnerReview(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	switch {
	case req.URL.Path == adminOwnerReviewPath+"/proposals" && req.Method == http.MethodGet:
		r.adminOwnerListCleanupCandidates(w, req, state)
	case req.URL.Path == adminOwnerReviewPath+"/proposals/cleanup" && req.Method == http.MethodPost:
		r.adminOwnerCleanup(w, req, state)
	case strings.HasPrefix(req.URL.Path, adminOwnerReviewPath+"/operations/"):
		r.adminOwnerOperation(w, req, state)
	default:
		http.NotFound(w, req)
	}
}

// adminOwnerDelegatedStores resolves the configured delegated stores for
// owner-side in-process access. It requires a non-empty local owner identity
// and store directories that pass the same separation checks used by the
// management listener. It writes nothing.
func (r *Reloader) adminOwnerDelegatedStores(state *reloaderState) (*config.DelegatedStoreConfig, bool) {
	if state == nil || r.peerNodeID == "" || state.management == nil || state.management.DelegatedStore == nil {
		return nil, false
	}
	stores := state.management.DelegatedStore
	if !r.separateDelegatedStores(state, stores.ProposalDirectory, stores.OperationDirectory) {
		return nil, false
	}
	return stores, true
}

// adminOwnerListCleanupCandidates lists expired orphaned delegated reviews.
// It is a read-only store query; cleanup remains an explicit separate action.
func (r *Reloader) adminOwnerListCleanupCandidates(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	if req.URL.RawQuery != "" || req.URL.RawPath != "" || req.URL.ForceQuery ||
		req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
		http.Error(w, "invalid cleanup listing request", http.StatusBadRequest)
		return
	}
	stores, ok := r.adminOwnerDelegatedStores(state)
	if !ok {
		http.Error(w, delegatedStoresUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.stopped || r.state.Load() != state {
		http.Error(w, managementConfigChangedMsg, http.StatusServiceUnavailable)
		return
	}
	tx, err := r.beginAdminAudit(req, "delegated.cleanup.list", "", "", "")
	if err != nil {
		http.Error(w, auditStoreUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	candidates, err := modelconfig.ListExpiredOrphanedDelegatedProposals(stores.ProposalDirectory, stores.OperationDirectory, time.Now())
	if !r.finishAdminMutation(w, tx, err, "", "", "") {
		return
	}
	if err != nil {
		writeDelegatedOperationError(w, err)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, struct {
		Eligible []modelconfig.DelegatedProposalCleanupCandidate `json:"eligible"`
	}{Eligible: candidates})
}

// adminOwnerCleanup removes only the explicitly named expired orphaned
// reviews. The store call rechecks expiry and operation-ledger absence under
// both store locks; missing IDs are treated as already cleaned.
func (r *Reloader) adminOwnerCleanup(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	var input struct {
		ProposalIDs []string `json:"proposal_ids"`
	}
	if err := decodeAdminManagementRequest(w, req, &input); err != nil || len(input.ProposalIDs) == 0 ||
		len(input.ProposalIDs) > modelconfig.MaxProposals {
		http.Error(w, "invalid cleanup request", http.StatusBadRequest)
		return
	}
	for _, id := range input.ProposalIDs {
		if !modelconfig.ValidDelegatedOperationID(id) {
			http.Error(w, "invalid cleanup request", http.StatusBadRequest)
			return
		}
	}
	stores, ok := r.adminOwnerDelegatedStores(state)
	if !ok {
		http.Error(w, delegatedStoresUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.stopped || r.state.Load() != state {
		http.Error(w, managementConfigChangedMsg, http.StatusServiceUnavailable)
		return
	}
	tx, err := r.beginAdminAudit(req, "delegated.cleanup", "", "", "")
	if err != nil {
		http.Error(w, auditStoreUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	removed, err := modelconfig.CleanupExpiredOrphanedDelegatedProposals(stores.ProposalDirectory, stores.OperationDirectory, input.ProposalIDs, time.Now())
	if !r.finishAdminMutation(w, tx, err, "", "", "") {
		return
	}
	if err != nil {
		writeDelegatedOperationError(w, err)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, struct {
		Removed []string `json:"removed"`
	}{Removed: removed})
}

// adminOwnerReviewInput validates the review request body: both acknowledgements
// must be present. It writes the error response and returns false when invalid.
func adminOwnerReviewInput(w http.ResponseWriter, req *http.Request) bool {
	var input struct {
		AcknowledgeReview  bool `json:"acknowledge_review"`
		AcknowledgeNoRetry bool `json:"acknowledge_no_retry"`
	}
	if err := decodeAdminManagementRequest(w, req, &input); err != nil ||
		!input.AcknowledgeReview || !input.AcknowledgeNoRetry {
		http.Error(w, "review and no-retry acknowledgements required", http.StatusBadRequest)
		return false
	}
	return true
}

// adminOwnerOperationRequestOK enforces the method, body, and review-input
// rules for the owner-side operation routes. It writes the failure response
// and returns false when the request must be rejected.
func adminOwnerOperationRequestOK(w http.ResponseWriter, req *http.Request, review bool) bool {
	method := http.MethodGet
	if review {
		method = http.MethodPost
	}
	if req.Method != method {
		w.Header().Set("Allow", method)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if !review && (req.ContentLength != 0 || len(req.TransferEncoding) != 0) {
		http.Error(w, "request body not allowed", http.StatusBadRequest)
		return false
	}
	if review && !adminOwnerReviewInput(w, req) {
		return false
	}
	return true
}

// adminOwnerLoadOrReviewOperation reads the exact operation for inspection or
// records the review. For inspection it additionally requires the recorded
// owner and operation IDs to match the request, mapping mismatches to
// ErrProposalNotFound.
func (r *Reloader) adminOwnerLoadOrReviewOperation(stores *config.DelegatedStoreConfig, review bool, proposalID, operationID string) (modelconfig.DelegatedOperation, error) {
	if review {
		return modelconfig.ReviewUnknownDelegatedOperation(stores.OperationDirectory, proposalID, operationID, r.peerNodeID, time.Now())
	}
	record, err := modelconfig.LoadDelegatedOperation(stores.OperationDirectory, proposalID)
	if err == nil && (record.Owner.NodeID != r.peerNodeID || record.OperationID != operationID) {
		err = modelconfig.ErrProposalNotFound
	}
	return record, err
}

// adminOwnerOperation serves the owner-side operation inspection and review.
// GET inspects the exact operation; POST /review records the review only after
// both acknowledgements. Neither path authorizes a retry, and an owner or
// operation mismatch returns 404.
func (r *Reloader) adminOwnerOperation(w http.ResponseWriter, req *http.Request, state *reloaderState) {
	pathRequest := *req
	pathURL := *req.URL
	pathRequest.URL = &pathURL
	review := strings.HasSuffix(pathURL.Path, "/review")
	if review {
		pathURL.Path = strings.TrimSuffix(pathURL.Path, "/review")
	}
	_, proposalID, operationID, ok := delegatedOperationPath(&pathRequest, adminOwnerReviewPath+"/operations/", false)
	if !ok {
		http.NotFound(w, req)
		return
	}
	if !adminOwnerOperationRequestOK(w, req, review) {
		return
	}
	stores, ok := r.adminOwnerDelegatedStores(state)
	if !ok {
		http.Error(w, delegatedStoresUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.stopped || r.state.Load() != state {
		http.Error(w, managementConfigChangedMsg, http.StatusServiceUnavailable)
		return
	}
	action := "settings.operation.read"
	if review {
		action = "settings.operation.review"
	}
	tx, err := r.beginAdminAudit(req, action, "", "", operationID)
	if err != nil {
		http.Error(w, auditStoreUnavailableMsg, http.StatusServiceUnavailable)
		return
	}
	record, err := r.adminOwnerLoadOrReviewOperation(stores, review, proposalID, operationID)
	if !r.finishAdminMutation(w, tx, err, record.TargetID, record.ModelID, operationID) {
		return
	}
	if err != nil {
		writeDelegatedOperationError(w, err)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, record)
}
