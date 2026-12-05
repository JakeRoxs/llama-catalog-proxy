//go:build linux

package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/ingestion"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

const adminTestReviewRecordID = "ingest-00000000000000000000000000000002"

// newAdminCreationReloader builds a reloader for the admin creation adapters
// around the shared creation fixture: OIDC admin sessions, an audit store,
// peer state, and a management config that matches the ingestion runtime.
func newAdminCreationReloader(t *testing.T, fx creationFixture) *Reloader {
	t.Helper()
	auth, _ := setupAdminAuthAndSnapshot(t)
	audit := newTestAuditStore(t, "node-a")
	ingestionConfig := config.IngestionConfig{Directory: fx.models, RecordDirectory: fx.records}
	r := &Reloader{logger: discardLogger(), adminAuth: auth, auditStore: audit, managementSlots: make(chan struct{}, 1),
		ingestion: &ingestionRuntime{config: ingestionConfig, mode: 0o600, duration: time.Minute, jobs: fx.manager}}
	r.state.Store(&reloaderState{
		peer: &config.PeerConfig{NodeID: "node-a", Peers: map[string]config.PeerGrant{}},
		management: &config.ManagementConfig{
			Ingestion:     &ingestionConfig,
			ProposalStore: &config.ProposalStoreConfig{Directory: fx.proposals, Token: strings.Repeat("p", 32)},
			BackupStore:   &config.BackupStoreConfig{Directory: fx.backups, MaxBackups: 4},
			Targets:       map[string]config.ManagementTarget{"local": fx.target},
		},
	})
	t.Cleanup(func() { _ = fx.manager.Stop() })
	return r
}

// writeAdminReviewRecord stores a valid review-required record in the fixture
// record directory so the acknowledge flow can be exercised end to end.
func writeAdminReviewRecord(t *testing.T, records string) {
	t.Helper()
	now := time.Now().UTC()
	record := ingestion.Record{Version: 1, Job: ingestion.JobStatus{
		ID: adminTestReviewRecordID, State: "interrupted",
		Source:    ingestion.Source{Repository: "owner/repo", Filename: "model.gguf", Revision: "main"},
		StartedAt: now,
		Result:    ingestion.StageResult{Publication: ingestion.PublicationUnknown, Durability: "unknown"},
	}, ReviewRequired: true}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(records, record.Job.ID+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAdminIngestionRecordAcknowledgeWorkflow(t *testing.T) {
	fx := newCreationFixture(t)
	writeAdminReviewRecord(t, fx.records)
	r := newAdminCreationReloader(t, fx)

	// A record that does not require review is never acknowledged.
	adminAssertAcknowledgeUnavailable(t, r, fx.record.Job.ID)
	// The review-required record acknowledges exactly once.
	adminAcknowledgeRecord(t, r, adminTestReviewRecordID)
	// A second acknowledge is rejected without retrying anything.
	adminAssertAcknowledgeConflict(t, r, adminTestReviewRecordID)
	// Reads reflect the acknowledged state.
	adminAssertRecordRead(t, r, adminTestReviewRecordID)
	adminAssertRecordsListed(t, r, 2)
	// The audit trail records both the successful and the rejected attempts.
	adminAssertAcknowledgeAudit(t, r, adminTestReviewRecordID, fx.record.Job.ID)
}

// adminAcknowledgeBody is the mutation body for every acknowledge request.
const adminAcknowledgeBody = `{"acknowledge_uncertain_outcome":true}`

// adminPostAcknowledge issues the acknowledge mutation for recordID.
func adminPostAcknowledge(t *testing.T, r *Reloader, recordID string) *httptest.ResponseRecorder {
	t.Helper()
	return adminIngestionRequest(t, r, "operator", http.MethodPost,
		adminManagementPath+"/ingestion/records/"+recordID+"/acknowledge", adminAcknowledgeBody)
}

// adminAssertAcknowledgeUnavailable requires the conflict response for a
// record that does not require review.
func adminAssertAcknowledgeUnavailable(t *testing.T, r *Reloader, recordID string) {
	t.Helper()
	response := adminPostAcknowledge(t, r, recordID)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "record is not available for acknowledgment") {
		t.Fatalf("non-review acknowledge = %d %s", response.Code, response.Body.String())
	}
}

// adminAcknowledgeRecord requires the successful acknowledge of the
// review-required record.
func adminAcknowledgeRecord(t *testing.T, r *Reloader, recordID string) {
	t.Helper()
	response := adminPostAcknowledge(t, r, recordID)
	var record ingestion.Record
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &record) != nil ||
		!record.Acknowledged || record.Job.ID != recordID {
		t.Fatalf("review acknowledge = %d %s", response.Code, response.Body.String())
	}
}

// adminAssertAcknowledgeConflict requires a repeat acknowledge to be rejected
// without retrying anything.
func adminAssertAcknowledgeConflict(t *testing.T, r *Reloader, recordID string) {
	t.Helper()
	response := adminPostAcknowledge(t, r, recordID)
	if response.Code != http.StatusConflict {
		t.Fatalf("repeat acknowledge = %d %s", response.Code, response.Body.String())
	}
}

// adminAssertRecordRead requires a 200 record read whose body reflects the
// acknowledged state.
func adminAssertRecordRead(t *testing.T, r *Reloader, recordID string) {
	t.Helper()
	response := adminIngestionRequest(t, r, "operator", http.MethodGet,
		adminManagementPath+"/ingestion/records/"+recordID, "")
	var record ingestion.Record
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &record) != nil || !record.Acknowledged {
		t.Fatalf("record read = %d %s", response.Code, response.Body.String())
	}
}

// adminAssertRecordsListed requires a 200 records list with exactly count
// entries.
func adminAssertRecordsListed(t *testing.T, r *Reloader, count int) {
	t.Helper()
	response := adminIngestionRequest(t, r, "operator", http.MethodGet,
		adminManagementPath+"/ingestion/records", "")
	var listed struct {
		Records []ingestion.Record `json:"records"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &listed) != nil || len(listed.Records) != count {
		t.Fatalf("records list = %d %s", response.Code, response.Body.String())
	}
}

// adminAssertAcknowledgeAudit requires audit events showing one successful
// acknowledge for succeededID and one failed attempt for failedID.
func adminAssertAcknowledgeAudit(t *testing.T, r *Reloader, succeededID, failedID string) {
	t.Helper()
	events, err := r.auditStore.ListRecent(50)
	if err != nil {
		t.Fatal(err)
	}
	succeeded, failed := false, false
	for _, event := range events {
		if event.Action != "ingestion.record.acknowledge" {
			continue
		}
		if event.Outcome == "succeeded" && event.TargetID == succeededID {
			succeeded = true
		}
		if event.Outcome == "failed" && event.TargetID == failedID {
			failed = true
		}
	}
	if !succeeded || !failed {
		t.Fatalf("acknowledge audit events missing: %+v", events)
	}
}

func TestAdminCreationWorkflow(t *testing.T) {
	fx := newCreationFixture(t)
	r := newAdminCreationReloader(t, fx)
	preview := adminCreationPreviewStep(t, r, fx)
	proposal := adminCreationProposalStep(t, r, fx, preview)
	adminCreationVerifyStep(t, r, proposal)
	applied := adminCreationApplyStep(t, r, proposal)
	adminCreationRollbackStep(t, r, fx, applied.BackupID)
	adminAssertCreationAudit(t, r)
}

// adminCreationPreviewRequest builds the preview body for the fixture record.
func adminCreationPreviewRequest(fx creationFixture) string {
	return `{"target_id":"local","model_id":"new","artifact_record_id":"` + fx.record.Job.ID + `","executable":"llama-server"}`
}

// adminCreationPreviewStep calls the admin preview and requires a 200 with
// fresh revisions and an untouched target file.
func adminCreationPreviewStep(t *testing.T, r *Reloader, fx creationFixture) recordedCreationPreview {
	t.Helper()
	response := adminIngestionRequest(t, r, "operator", http.MethodPost,
		adminManagementPath+"/creation/preview", adminCreationPreviewRequest(fx))
	var preview recordedCreationPreview
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &preview) != nil ||
		preview.Preview.Revision == "" || preview.ReviewRevision == "" || preview.Artifact.Revision == "" {
		t.Fatalf("admin preview = %d %s", response.Code, response.Body.String())
	}
	unchanged, err := os.ReadFile(filepath.Join(fx.targetDir, fx.target.Filename))
	if err != nil || string(unchanged) != fx.source {
		t.Fatalf("preview modified target: %v", err)
	}
	return preview
}

// adminCreationProposalStep stores a proposal from the preview revisions and
// requires the 201 proposal response.
func adminCreationProposalStep(t *testing.T, r *Reloader, fx creationFixture, preview recordedCreationPreview) modelconfig.CreationProposal {
	t.Helper()
	body := strings.TrimSuffix(adminCreationPreviewRequest(fx), "}") + `,"revision":"` + preview.Preview.Revision +
		`","artifact_revision":"` + preview.Artifact.Revision + `","review_revision":"` + preview.ReviewRevision + `"}`
	response := adminIngestionRequest(t, r, "operator", http.MethodPost, adminManagementPath+"/creation/proposal", body)
	var proposal modelconfig.CreationProposal
	if response.Code != http.StatusCreated || json.Unmarshal(response.Body.Bytes(), &proposal) != nil ||
		!adminCreationProposalID.MatchString(proposal.ID) || proposal.ModelID != "new" {
		t.Fatalf("admin proposal = %d %s", response.Code, response.Body.String())
	}
	return proposal
}

// adminCreationVerifyStep requires the matched-when-checked verification
// response for the created proposal.
func adminCreationVerifyStep(t *testing.T, r *Reloader, proposal modelconfig.CreationProposal) {
	t.Helper()
	response := adminIngestionRequest(t, r, "operator", http.MethodPost,
		adminManagementPath+"/creation/proposals/"+proposal.ID+"/verify", "")
	var verified struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		Validation string `json:"validation"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &verified) != nil ||
		verified.ID != proposal.ID || verified.Status != "matched_when_checked" || verified.Validation == "" {
		t.Fatalf("admin verify = %d %s", response.Code, response.Body.String())
	}
}

// adminCreationApplyStep applies the proposal with full acknowledgements and
// requires the confirmed written mutation response.
func adminCreationApplyStep(t *testing.T, r *Reloader, proposal modelconfig.CreationProposal) mutationResponse {
	t.Helper()
	response := adminIngestionRequest(t, r, "operator", http.MethodPost,
		adminManagementPath+"/creation/proposals/"+proposal.ID+"/apply", adminCreationAcks)
	var applied mutationResponse
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &applied) != nil ||
		applied.Status != "written" || applied.Durability != "confirmed" || applied.BackupID == "" ||
		applied.Observed != "unknown" || applied.Effective != "unknown" {
		t.Fatalf("admin apply = %d %s", response.Code, response.Body.String())
	}
	return applied
}

// adminCreationAcks is the full acknowledgement body required by apply and
// rollback mutations.
const adminCreationAcks = `{"acknowledge_review":true,"acknowledge_disruption":true,"acknowledge_exclusive_window":true}`

// adminCreationRollbackStep rolls the backup back and requires the target
// config to be restored to the fixture source.
func adminCreationRollbackStep(t *testing.T, r *Reloader, fx creationFixture, backupID string) {
	t.Helper()
	response := adminIngestionRequest(t, r, "operator", http.MethodPost,
		adminManagementPath+"/creation/backups/"+backupID+"/rollback", adminCreationAcks)
	var rolled mutationResponse
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &rolled) != nil || rolled.Status != "written" {
		t.Fatalf("admin rollback = %d %s", response.Code, response.Body.String())
	}
	restored, err := os.ReadFile(filepath.Join(fx.targetDir, fx.target.Filename))
	if err != nil || string(restored) != fx.source {
		t.Fatalf("rollback did not restore target: %v", err)
	}
}

// adminAssertCreationAudit requires succeeded audit events for the proposal,
// apply, and rollback actions.
func adminAssertCreationAudit(t *testing.T, r *Reloader) {
	t.Helper()
	events, err := r.auditStore.ListRecent(50)
	if err != nil {
		t.Fatal(err)
	}
	actions := map[string]bool{}
	for _, event := range events {
		if event.Outcome == "succeeded" {
			actions[event.Action] = true
		}
	}
	for _, action := range []string{"creation.proposal.create", "creation.proposal.apply", "creation.backup.rollback"} {
		if !actions[action] {
			t.Fatalf("audit action %q missing: %+v", action, events)
		}
	}
}
