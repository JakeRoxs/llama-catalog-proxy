//go:build linux

package proxy

import (
	"encoding/json"
	"net/http"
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
	const base = adminManagementPath + "/ingestion/records/"

	// A record that does not require review is never acknowledged.
	response := adminIngestionRequest(t, r, "operator", http.MethodPost, base+fx.record.Job.ID+"/acknowledge",
		`{"acknowledge_uncertain_outcome":true}`)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "record is not available for acknowledgment") {
		t.Fatalf("non-review acknowledge = %d %s", response.Code, response.Body.String())
	}
	// The review-required record acknowledges exactly once.
	response = adminIngestionRequest(t, r, "operator", http.MethodPost, base+adminTestReviewRecordID+"/acknowledge",
		`{"acknowledge_uncertain_outcome":true}`)
	var record ingestion.Record
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &record) != nil ||
		!record.Acknowledged || record.Job.ID != adminTestReviewRecordID {
		t.Fatalf("review acknowledge = %d %s", response.Code, response.Body.String())
	}
	// A second acknowledge is rejected without retrying anything.
	response = adminIngestionRequest(t, r, "operator", http.MethodPost, base+adminTestReviewRecordID+"/acknowledge",
		`{"acknowledge_uncertain_outcome":true}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("repeat acknowledge = %d %s", response.Code, response.Body.String())
	}
	// Reads reflect the acknowledged state.
	response = adminIngestionRequest(t, r, "operator", http.MethodGet, base+adminTestReviewRecordID, "")
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &record) != nil || !record.Acknowledged {
		t.Fatalf("record read = %d %s", response.Code, response.Body.String())
	}
	response = adminIngestionRequest(t, r, "operator", http.MethodGet, strings.TrimSuffix(base, "/"), "")
	var listed struct {
		Records []ingestion.Record `json:"records"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &listed) != nil || len(listed.Records) != 2 {
		t.Fatalf("records list = %d %s", response.Code, response.Body.String())
	}
	// The audit trail records both the successful and the rejected attempts.
	events, err := r.auditStore.ListRecent(50)
	if err != nil {
		t.Fatal(err)
	}
	succeeded, failed := false, false
	for _, event := range events {
		if event.Action != "ingestion.record.acknowledge" {
			continue
		}
		if event.Outcome == "succeeded" && event.TargetID == adminTestReviewRecordID {
			succeeded = true
		}
		if event.Outcome == "failed" && event.TargetID == fx.record.Job.ID {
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
	const base = adminManagementPath + "/creation"
	previewBody := `{"target_id":"local","model_id":"new","artifact_record_id":"` + fx.record.Job.ID + `","executable":"llama-server"}`

	response := adminIngestionRequest(t, r, "operator", http.MethodPost, base+"/preview", previewBody)
	var preview recordedCreationPreview
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &preview) != nil ||
		preview.Preview.Revision == "" || preview.ReviewRevision == "" || preview.Artifact.Revision == "" {
		t.Fatalf("admin preview = %d %s", response.Code, response.Body.String())
	}
	unchanged, err := os.ReadFile(filepath.Join(fx.targetDir, fx.target.Filename))
	if err != nil || string(unchanged) != fx.source {
		t.Fatalf("preview modified target: %v", err)
	}

	createBody := strings.TrimSuffix(previewBody, "}") + `,"revision":"` + preview.Preview.Revision +
		`","artifact_revision":"` + preview.Artifact.Revision + `","review_revision":"` + preview.ReviewRevision + `"}`
	response = adminIngestionRequest(t, r, "operator", http.MethodPost, base+"/proposal", createBody)
	var proposal modelconfig.CreationProposal
	if response.Code != http.StatusCreated || json.Unmarshal(response.Body.Bytes(), &proposal) != nil ||
		!adminCreationProposalID.MatchString(proposal.ID) || proposal.ModelID != "new" {
		t.Fatalf("admin proposal = %d %s", response.Code, response.Body.String())
	}

	response = adminIngestionRequest(t, r, "operator", http.MethodPost, base+"/proposals/"+proposal.ID+"/verify", "")
	var verified struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		Validation string `json:"validation"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &verified) != nil ||
		verified.ID != proposal.ID || verified.Status != "matched_when_checked" || verified.Validation == "" {
		t.Fatalf("admin verify = %d %s", response.Code, response.Body.String())
	}

	const acks = `{"acknowledge_review":true,"acknowledge_disruption":true,"acknowledge_exclusive_window":true}`
	response = adminIngestionRequest(t, r, "operator", http.MethodPost, base+"/proposals/"+proposal.ID+"/apply", acks)
	var applied mutationResponse
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &applied) != nil ||
		applied.Status != "written" || applied.Durability != "confirmed" || applied.BackupID == "" ||
		applied.Observed != "unknown" || applied.Effective != "unknown" {
		t.Fatalf("admin apply = %d %s", response.Code, response.Body.String())
	}

	response = adminIngestionRequest(t, r, "operator", http.MethodPost, base+"/backups/"+applied.BackupID+"/rollback", acks)
	var rolled mutationResponse
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &rolled) != nil || rolled.Status != "written" {
		t.Fatalf("admin rollback = %d %s", response.Code, response.Body.String())
	}
	restored, err := os.ReadFile(filepath.Join(fx.targetDir, fx.target.Filename))
	if err != nil || string(restored) != fx.source {
		t.Fatalf("rollback did not restore target: %v", err)
	}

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
