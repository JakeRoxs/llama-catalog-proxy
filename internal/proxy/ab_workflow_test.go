package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/auditlog"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modeldiagnostics"
)

const abTestAcks = `{"acknowledge_review":true,"acknowledge_disruption":true,"acknowledge_exclusive_window":true}`

// abTestReloader builds a reloader with an operator session, a single management
// slot, an audit store, and a benchmark runtime rooted at an absolute report
// directory so the A/B journal fails closed only on real store errors.
func abTestReloader(t *testing.T) (*Reloader, string) {
	t.Helper()
	auth, _ := setupAdminAuthAndSnapshot(t)
	reportDir := t.TempDir()
	if err := os.Chmod(reportDir, 0o700); err != nil {
		t.Fatal(err)
	}
	reloader := &Reloader{logger: discardLogger(), adminAuth: auth, auditStore: newTestAuditStore(t, "node-a"),
		managementSlots: make(chan struct{}, 1)}
	reloader.benchmark = &benchmarkRuntime{config: config.BenchmarkConfig{ReportDirectory: reportDir}}
	reloader.state.Store(&reloaderState{
		peer:       &config.PeerConfig{NodeID: "node-a", Peers: map[string]config.PeerGrant{}},
		management: &config.ManagementConfig{},
	})
	return reloader, reportDir
}

// abTestReloaderNoAudit builds the same reloader without an audit store so
// mutating A/B actions must fail closed when audit cannot begin.
func abTestReloaderNoAudit(t *testing.T) (*Reloader, string) {
	t.Helper()
	auth, _ := setupAdminAuthAndSnapshot(t)
	reportDir := t.TempDir()
	if err := os.Chmod(reportDir, 0o700); err != nil {
		t.Fatal(err)
	}
	reloader := &Reloader{logger: discardLogger(), adminAuth: auth, managementSlots: make(chan struct{}, 1)}
	reloader.benchmark = &benchmarkRuntime{config: config.BenchmarkConfig{ReportDirectory: reportDir}}
	reloader.state.Store(&reloaderState{
		peer:       &config.PeerConfig{NodeID: "node-a", Peers: map[string]config.PeerGrant{}},
		management: &config.ManagementConfig{},
	})
	return reloader, reportDir
}

// abTestManagementTarget configures one managed target with a real settings
// file plus private proposal and backup stores.
func abTestManagementTarget(t *testing.T, r *Reloader) string {
	t.Helper()
	targetDir := t.TempDir()
	source := []byte("models: {m: {cmd: 'llama-server -m /models/a.gguf -c 8192'}}\n")
	if err := os.WriteFile(filepath.Join(targetDir, "config.yaml"), source, 0o640); err != nil {
		t.Fatal(err)
	}
	management := r.state.Load().management
	management.Targets = map[string]config.ManagementTarget{
		"target-a": {Directory: targetDir, Filename: "config.yaml"},
	}
	proposalDir, backupDir := t.TempDir(), t.TempDir()
	if err := os.Chmod(proposalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	management.ProposalStore = &config.ProposalStoreConfig{Directory: proposalDir}
	management.BackupStore = &config.BackupStoreConfig{Directory: backupDir, MaxBackups: 5}
	return "target-a"
}

func abPost(t *testing.T, r *Reloader, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "https://catalog.example"+path, strings.NewReader(body))
	request.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "operator"})
	request.Header.Set("Origin", "https://catalog.example")
	request.Header.Set(adminCSRFHeader, "operator-csrf")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	r.ServeHTTP(response, request)
	return response
}

func abDecode(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var result map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode response %d %s: %v", response.Code, response.Body.String(), err)
	}
	return result
}

func abWorkflowPath(id, action string) string {
	return "/admin/api/v1/management/ab/workflows/" + id + "/" + action
}

// abTestRunRecord builds a valid canceled run record bound to the workflow's
// model "m"; the measure action requires both references to resolve to
// readable, validated reports that form a compatible pair.
func abTestRunRecord(runID string) benchmark.RunRecord {
	now := time.Now().UTC()
	observedAt := now
	return benchmark.RunRecord{
		SchemaVersion:   benchmark.SchemaVersion,
		RunID:           runID,
		WorkloadVersion: benchmark.WorkloadVersion,
		StartedAt:       now,
		Status:          benchmark.RunCanceled,
		Requested: benchmark.RequestedConfiguration{
			Backend: "default", Model: "m", Temperature: 0, TopP: 1,
			MaxOutput: 64, Reasoning: "per_workload", CacheState: benchmark.CacheUnknown,
			CacheEvidence: "declared_unverified", Repetitions: 1,
			Concurrency: 1, TimeBudget: "1m0s", TokenBudget: 64,
		},
		ModelBefore: &benchmark.ModelObservation{
			State: "ready",
			Identity: modeldiagnostics.ModelIdentity{
				PublicID: "m", BackendID: "default", LocalID: "m",
			},
			Lifecycle: &modeldiagnostics.ModelLifecycleSnapshot{
				CurrentState: "ready", Observed: true, ObservedAt: &observedAt,
			},
			ConfigState: "not_exposed_by_diagnostics_api",
		},
		Limitations: []string{},
	}
}

const (
	abTestBaselineRunID  = "bench-0123456789abcdef0123456789abcdef"
	abTestCandidateRunID = "bench-abcdef0123456789abcdef0123456789"
)

// abTestOpenJournal opens the A/B journal rooted at the reloader's report
// directory.
func abTestOpenJournal(t *testing.T, r *Reloader) *benchmark.ABJournal {
	t.Helper()
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
	return journal
}

// abTestExpectCode asserts an A/B action response carries the expected status.
func abTestExpectCode(t *testing.T, label string, response *httptest.ResponseRecorder, want int) {
	t.Helper()
	if response.Code != want {
		t.Fatalf("%s = %d %s", label, response.Code, response.Body.String())
	}
}

// abTestExpectAction posts a workflow action and asserts the response status.
func abTestExpectAction(t *testing.T, r *Reloader, id, action, body string, want int, label string) {
	t.Helper()
	response := abPost(t, r, abWorkflowPath(id, action), body)
	abTestExpectCode(t, label, response, want)
}

// abTestProposeSettings posts a proposal with explicit settings JSON and
// expects success.
func abTestProposeSettings(t *testing.T, r *Reloader, id, settings string) {
	t.Helper()
	response := abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":`+settings+`}`)
	abTestExpectCode(t, "propose", response, http.StatusOK)
}

// abTestPropose posts the standard context-size proposal and expects success.
func abTestPropose(t *testing.T, r *Reloader, id string) {
	t.Helper()
	abTestProposeSettings(t, r, id, `{"context_size":4096}`)
}

// abTestApply posts the apply action with all acknowledgements and expects
// success.
func abTestApply(t *testing.T, r *Reloader, id string) {
	t.Helper()
	response := abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	abTestExpectCode(t, "apply", response, http.StatusOK)
}

// abTestConfirm posts the explicit-activation confirm and expects success.
func abTestConfirm(t *testing.T, r *Reloader, id string) {
	t.Helper()
	response := abPost(t, r, abWorkflowPath(id, "confirm"), `{"confirm_activation":true}`)
	abTestExpectCode(t, "confirm", response, http.StatusOK)
}

// abTestWriteRun persists a single benchmark run record.
func abTestWriteRun(t *testing.T, reportDir string, record benchmark.RunRecord) {
	t.Helper()
	if _, err := benchmark.WriteRun(reportDir, record); err != nil {
		t.Fatal(err)
	}
}

// abTestWriteRunPair records the compatible baseline/candidate run pair that a
// successful measure action requires.
func abTestWriteRunPair(t *testing.T, reportDir string) {
	t.Helper()
	abTestWriteRun(t, reportDir, abTestRunRecord(abTestBaselineRunID))
	abTestWriteRun(t, reportDir, abTestRunRecord(abTestCandidateRunID))
}

// abTestMeasureBody builds the measure request body for a run pair.
func abTestMeasureBody(baselineID, candidateID string) string {
	return fmt.Sprintf(`{"baseline_run_id":%q,"candidate_run_id":%q}`, baselineID, candidateID)
}

// abTestMeasureWorkflow records a compatible run pair, measures it, and
// expects success.
func abTestMeasureWorkflow(t *testing.T, r *Reloader, reportDir, id string) {
	t.Helper()
	abTestWriteRunPair(t, reportDir)
	abTestExpectAction(t, r, id, "measure", abTestMeasureBody(abTestBaselineRunID, abTestCandidateRunID), http.StatusOK, "measure")
}

// abTestCreateWorkflow creates a workflow bound to target-a and model m and
// returns its ID.
func abTestCreateWorkflow(t *testing.T, r *Reloader) string {
	t.Helper()
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	abTestExpectCode(t, "create", response, http.StatusCreated)
	return abDecode(t, response)["workflow_id"].(string)
}

// abTestExpectPhase asserts the journal's latest phase for a workflow, failing
// with the given label when it diverges.
func abTestExpectPhase(t *testing.T, journal *benchmark.ABJournal, id, label string, want benchmark.ABPhase) {
	t.Helper()
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != want {
		t.Fatalf("%s phase = %q", label, state.Phase)
	}
}

// abTestExpectJournalOutcome asserts the journal's latest phase and recorded
// outcome for a workflow.
func abTestExpectJournalOutcome(t *testing.T, journal *benchmark.ABJournal, id string, phase benchmark.ABPhase, outcome benchmark.ABOutcome) {
	t.Helper()
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != phase || state.Snapshot.Outcome != outcome {
		t.Fatalf("state = %q/%q", state.Phase, state.Snapshot.Outcome)
	}
}

// abTestExpectJournalState asserts the journal's latest phase and sequence,
// failing with the given label when a rejected action advanced the journal.
func abTestExpectJournalState(t *testing.T, journal *benchmark.ABJournal, id, label string, phase benchmark.ABPhase, sequence int) {
	t.Helper()
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != phase || state.Sequence != sequence {
		t.Fatalf("%s advanced the journal: %+v", label, state)
	}
}

// abTestExpectMeasureRejected asserts a rejected measure leaves the journal at
// confirmed with sequence 5 and no recorded run IDs.
func abTestExpectMeasureRejected(t *testing.T, journal *benchmark.ABJournal, id string) {
	t.Helper()
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseConfirmed || state.Sequence != 5 {
		t.Fatalf("rejected measure advanced the journal: %+v", state)
	}
	if state.Snapshot.BaselineRunID != "" || state.Snapshot.CandidateRunID != "" {
		t.Fatalf("rejected measure recorded run IDs: %+v", state.Snapshot)
	}
}

// abTestWorkflowAtPhase drives a fresh workflow to the named phase (applied,
// confirmed, or measured) and returns the reloader, report directory, workflow
// ID, and journal store.
func abTestWorkflowAtPhase(t *testing.T, phase string) (*Reloader, string, string, *benchmark.ABJournal) {
	t.Helper()
	r, reportDir := abTestReloader(t)
	abTestManagementTarget(t, r)
	journal := abTestOpenJournal(t, r)
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	abTestExpectCode(t, "create", response, http.StatusCreated)
	id := abDecode(t, response)["workflow_id"].(string)
	abTestPropose(t, r, id)
	abTestApply(t, r, id)
	if phase == "applied" {
		return r, reportDir, id, journal
	}
	abTestConfirm(t, r, id)
	if phase == "confirmed" {
		return r, reportDir, id, journal
	}
	abTestMeasureWorkflow(t, r, reportDir, id)
	return r, reportDir, id, journal
}

// abTestExpectAuditEvent asserts a succeeded audit event with the given action
// exists among the most recent events.
func abTestExpectAuditEvent(t *testing.T, r *Reloader, action string) {
	t.Helper()
	events, err := r.auditStore.ListRecent(20)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, event := range events {
		if event.Action == action && event.Phase == "completed" && event.Outcome == "succeeded" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no succeeded %s audit event: %+v", action, events)
	}
}

// abTestRemoveBackupRecord deletes the stored backup record for a workflow.
func abTestRemoveBackupRecord(t *testing.T, r *Reloader, journal *benchmark.ABJournal, id string) {
	t.Helper()
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	backupDir := r.state.Load().management.BackupStore.Directory
	if err := os.Remove(abTestBackupRecordPath(backupDir, state.Snapshot.BackupID)); err != nil {
		t.Fatal(err)
	}
}

// abTestRegisterSecondTarget adds target-b to the management configuration so
// a misbound backup record could otherwise redirect the rollback to it. It
// returns the target directory and its original settings bytes.
func abTestRegisterSecondTarget(t *testing.T, r *Reloader) (string, []byte) {
	t.Helper()
	targetBDir := t.TempDir()
	sourceB := []byte("models: {m: {cmd: 'llama-server -m /models/b.gguf -c 8192'}}\n")
	if err := os.WriteFile(filepath.Join(targetBDir, "config.yaml"), sourceB, 0o640); err != nil {
		t.Fatal(err)
	}
	management := r.state.Load().management
	management.Targets["target-b"] = config.ManagementTarget{Directory: targetBDir, Filename: "config.yaml"}
	return targetBDir, sourceB
}

// abTestExpectIncompatiblePair drives a confirmed workflow with a mutated run
// pair and asserts measure rejects it without advancing the journal.
func abTestExpectIncompatiblePair(t *testing.T, mutate func(baseline, candidate *benchmark.RunRecord)) {
	t.Helper()
	r, reportDir, id, journal := abTestConfirmedWorkflow(t)
	baseline := abTestRunRecord(abTestBaselineRunID)
	candidate := abTestRunRecord(abTestCandidateRunID)
	mutate(&baseline, &candidate)
	abTestWriteRun(t, reportDir, baseline)
	abTestWriteRun(t, reportDir, candidate)
	abTestExpectAction(t, r, id, "measure", abTestMeasureBody(abTestBaselineRunID, abTestCandidateRunID), http.StatusBadRequest, "measure")
	abTestExpectMeasureRejected(t, journal, id)
}

// abTestExpectBindingMismatch drives a workflow to applied, tampers with its
// backup record, and asserts confirm and restore are rejected without journal
// movement or rollback redirection.
func abTestExpectBindingMismatch(t *testing.T, mutate func(info map[string]any)) {
	t.Helper()
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	targetBDir, sourceB := abTestRegisterSecondTarget(t, r)
	journal := abTestOpenJournal(t, r)
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	abTestExpectCode(t, "create", response, http.StatusCreated)
	id := abDecode(t, response)["workflow_id"].(string)
	abTestPropose(t, r, id)
	abTestApply(t, r, id)
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	abTestTamperBackupRecord(t, r.state.Load().management.BackupStore.Directory, state.Snapshot.BackupID, mutate)
	abTestExpectAction(t, r, id, "confirm", `{"confirm_activation":true}`, http.StatusConflict, "mismatch confirm")
	abTestExpectAction(t, r, id, "restore", abTestAcks, http.StatusConflict, "mismatch restore")
	abTestExpectJournalOutcome(t, journal, id, benchmark.ABPhaseApplied, benchmark.ABOutcomeWritten)
	// Neither target's configuration may have changed.
	restoredB, err := os.ReadFile(filepath.Join(targetBDir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(restoredB) != string(sourceB) {
		t.Fatalf("misbound record redirected rollback: %s", restoredB)
	}
}

func TestABWorkflowFullLifecycleReachesCompleted(t *testing.T) {
	r, reportDir := abTestReloader(t)
	abTestManagementTarget(t, r)
	journal := abTestOpenJournal(t, r)

	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	abTestExpectCode(t, "create", response, http.StatusCreated)
	id := abDecode(t, response)["workflow_id"].(string)
	abTestExpectPhase(t, journal, id, "created", benchmark.ABPhaseOpen)

	abTestPropose(t, r, id)
	abTestExpectPhase(t, journal, id, "proposed", benchmark.ABPhaseProposed)

	response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	abTestExpectCode(t, "apply", response, http.StatusOK)
	if outcome := abDecode(t, response)["outcome"]; outcome != string(benchmark.ABOutcomeWritten) {
		t.Fatalf("apply outcome = %v", outcome)
	}
	abTestExpectPhase(t, journal, id, "applied", benchmark.ABPhaseApplied)

	abTestConfirm(t, r, id)
	abTestExpectPhase(t, journal, id, "confirmed", benchmark.ABPhaseConfirmed)

	abTestMeasureWorkflow(t, r, reportDir, id)
	abTestExpectPhase(t, journal, id, "measured", benchmark.ABPhaseMeasured)

	response = abPost(t, r, abWorkflowPath(id, "restore"), abTestAcks)
	abTestExpectCode(t, "restore", response, http.StatusOK)
	abTestExpectPhase(t, journal, id, "completed", benchmark.ABPhaseCompleted)

	restored, err := os.ReadFile(filepath.Join(r.state.Load().management.Targets["target-a"].Directory, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(restored), "-c 8192") {
		t.Fatalf("restore did not restore baseline settings: %s", restored)
	}
}

func TestABWorkflowCreateRejectsInvalidInput(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	tests := []struct {
		name string
		body string
		code int
	}{
		{"invalid target id", `{"target_id":"../escape","model_id":"m"}`, http.StatusBadRequest},
		{"unknown target", `{"target_id":"target-z","model_id":"m"}`, http.StatusNotFound},
		{"empty model id", `{"target_id":"target-a","model_id":""}`, http.StatusBadRequest},
		{"invalid comparison id", `{"target_id":"target-a","model_id":"m","comparison_id":"abc-zz"}`, http.StatusBadRequest},
		{"unknown field", `{"target_id":"target-a","model_id":"m","extra":1}`, http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := abPost(t, r, "/admin/api/v1/management/ab/workflows", test.body)
			if response.Code != test.code {
				t.Fatalf("create = %d %s, want %d", response.Code, response.Body.String(), test.code)
			}
		})
	}
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m","comparison_id":"abc-0123456789abcdef0123456789abcdef"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("valid comparison id = %d %s", response.Code, response.Body.String())
	}
}

func TestABWorkflowProposeRejectsNoOpDiff(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	id := abTestCreateWorkflow(t, r)
	// The target command already declares -c 8192; requesting the same value
	// produces an empty variant diff that the journal would refuse.
	abTestExpectAction(t, r, id, "propose",
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":8192}}`, http.StatusBadRequest, "no-op propose")
	journal := abTestOpenJournal(t, r)
	abTestExpectJournalState(t, journal, id, "rejected propose", benchmark.ABPhaseOpen, 1)
}

func TestABWorkflowProposeRejectsCrossBinding(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	id := abTestCreateWorkflow(t, r)
	// A cross-model proposal is rejected before the proposal is saved and
	// before the journal advances.
	abTestExpectAction(t, r, id, "propose",
		`{"target_id":"target-a","model_id":"other","settings":{"context_size":4096}}`, http.StatusConflict, "cross-model propose")
	// A cross-target proposal is rejected the same way even when the target
	// is unknown to the current management configuration.
	abTestExpectAction(t, r, id, "propose",
		`{"target_id":"target-b","model_id":"m","settings":{"context_size":4096}}`, http.StatusConflict, "cross-target propose")
	proposalDir := r.state.Load().management.ProposalStore.Directory
	entries, err := os.ReadDir(proposalDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("rejected propose saved %d proposals", len(entries))
	}
	journal := abTestOpenJournal(t, r)
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseOpen || state.Sequence != 1 {
		t.Fatalf("rejected propose advanced the journal: %+v", state)
	}
	// The bound identity is persisted from creation.
	if state.Snapshot.TargetID != "target-a" || state.Snapshot.ModelID != "m" {
		t.Fatalf("persisted binding = %q/%q", state.Snapshot.TargetID, state.Snapshot.ModelID)
	}
	// The correctly bound propose still succeeds.
	abTestPropose(t, r, id)
}

func TestABWorkflowConfirmRequiresExplicitActivation(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	id := abTestCreateWorkflow(t, r)
	abTestPropose(t, r, id)
	abTestApply(t, r, id)
	journal := abTestOpenJournal(t, r)
	for name, body := range map[string]string{
		"empty object":   `{}`,
		"false":          `{"confirm_activation":false}`,
		"unknown field":  `{"confirm_activation":true,"extra":1}`,
		"wrong key":      `{"confirm":true}`,
		"empty body":     ``,
		"string value":   `{"confirm_activation":"true"}`,
		"trailing value": `{"confirm_activation":true} {"confirm_activation":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			response := abPost(t, r, abWorkflowPath(id, "confirm"), body)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("confirm %s = %d %s", name, response.Code, response.Body.String())
			}
		})
	}
	abTestExpectJournalState(t, journal, id, "rejected confirm", benchmark.ABPhaseApplied, 4)
	abTestConfirm(t, r, id)
	abTestExpectPhase(t, journal, id, "confirmed phase", benchmark.ABPhaseConfirmed)
}

func TestABWorkflowComparisonBindingIsConsistent(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	comparison := "abc-0123456789abcdef0123456789abcdef"
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows",
		`{"target_id":"target-a","model_id":"m","comparison_id":"`+comparison+`"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", response.Code, response.Body.String())
	}
	// A second workflow of the same comparison with a different model is
	// rejected before the journal is touched.
	response = abPost(t, r, "/admin/api/v1/management/ab/workflows",
		`{"target_id":"target-a","model_id":"other","comparison_id":"`+comparison+`"}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("cross-model comparison create = %d %s", response.Code, response.Body.String())
	}
	// The same binding is accepted for the second variant.
	response = abPost(t, r, "/admin/api/v1/management/ab/workflows",
		`{"target_id":"target-a","model_id":"m","comparison_id":"`+comparison+`"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("second variant create = %d %s", response.Code, response.Body.String())
	}
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
	states, err := journal.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 {
		t.Fatalf("journal holds %d workflows, want 2", len(states))
	}
	for _, state := range states {
		if state.Snapshot.ComparisonID != comparison || state.Snapshot.TargetID != "target-a" ||
			state.Snapshot.ModelID != "m" {
			t.Fatalf("comparison workflow binding = %+v", state.Snapshot)
		}
	}
}

func TestABWorkflowApplyRequiresAllAcks(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	id := abTestCreateWorkflow(t, r)
	abTestPropose(t, r, id)
	abTestExpectAction(t, r, id, "apply",
		`{"acknowledge_review":true,"acknowledge_disruption":true}`, http.StatusBadRequest, "partial acks")
	journal := abTestOpenJournal(t, r)
	abTestExpectJournalState(t, journal, id, "rejected apply", benchmark.ABPhaseProposed, 2)
}

func TestABWorkflowPhaseRejections(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	id := abTestCreateWorkflow(t, r)

	// From open: confirm, measure, and apply are rejected; cancel is allowed.
	for _, action := range []string{"confirm", "measure", "apply"} {
		abTestExpectAction(t, r, id, action, abTestAcks, http.StatusConflict, "open "+action)
	}
	abTestExpectAction(t, r, id, "cancel", `{}`, http.StatusOK, "cancel")
	abTestExpectAction(t, r, id, "cancel", `{}`, http.StatusConflict, "second cancel")
}

func TestABWorkflowUnknownActionAndWorkflow(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	id := abTestCreateWorkflow(t, r)

	abTestExpectAction(t, r, id, "bogus", `{}`, http.StatusNotFound, "unknown action")
	abTestExpectAction(t, r, id, "confirm/extra", `{}`, http.StatusNotFound, "segmented action")
	unknown := "abw-0123456789abcdef0123456789abcdef"
	abTestExpectAction(t, r, unknown, "cancel", `{}`, http.StatusNotFound, "unknown workflow")
}

func TestABWorkflowRestoreRoutesToNeedsReview(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	journal := abTestOpenJournal(t, r)
	id := abTestCreateWorkflow(t, r)
	abTestPropose(t, r, id)
	abTestApply(t, r, id)
	// Externally change the target so the rollback recheck fails closed.
	target := r.state.Load().management.Targets["target-a"]
	if err := os.WriteFile(filepath.Join(target.Directory, target.Filename),
		[]byte("models: {m: {cmd: 'llama-server -m /models/a.gguf -c 8192'}}\n# external\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	abTestExpectAction(t, r, id, "restore", abTestAcks, http.StatusServiceUnavailable, "restore")
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseNeedsReview {
		t.Fatalf("failed restore phase = %q", state.Phase)
	}
	if state.Snapshot.RestoreOutcome != benchmark.ABOutcomeNotWritten {
		t.Fatalf("failed restore outcome = %q", state.Snapshot.RestoreOutcome)
	}
}

func TestABWorkflowAuditFailClosedWithoutStore(t *testing.T) {
	r, _ := abTestReloaderNoAudit(t)
	abTestManagementTarget(t, r)
	journal := abTestOpenJournal(t, r)
	id := abTestCreateWorkflow(t, r)
	abTestPropose(t, r, id)
	// Apply mutates the target, so it must fail closed when the audit store
	// cannot record the transaction; the journal must not advance.
	response := abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	abTestExpectCode(t, "apply without audit store", response, http.StatusServiceUnavailable)
	if !strings.Contains(response.Body.String(), "audit store unavailable") {
		t.Fatalf("apply error = %q", response.Body.String())
	}
	abTestExpectJournalState(t, journal, id, "failed-closed apply", benchmark.ABPhaseProposed, 2)
	// Restore from the proposed phase is phase-gated before any audit
	// transaction begins, so it must be rejected without journal movement.
	abTestExpectAction(t, r, id, "restore", abTestAcks, http.StatusConflict, "restore from proposed")
}

func TestABWorkflowApplyRecordsSucceededAudit(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	id := abDecode(t, response)["workflow_id"].(string)
	abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
	response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	if response.Code != http.StatusOK {
		t.Fatalf("apply = %d %s", response.Code, response.Body.String())
	}
	events, err := r.auditStore.ListRecent(20)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, event := range events {
		if event.Action == "ab.workflow.apply" && event.Phase == "completed" && event.Outcome == "succeeded" &&
			event.TargetID == "target-a" && event.ModelID == "m" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no succeeded ab.workflow.apply audit event: %+v", events)
	}
}

func TestABWorkflowRestoreFromConfirmedAndMeasured(t *testing.T) {
	for _, phase := range []string{"confirmed", "measured"} {
		t.Run(phase, func(t *testing.T) {
			r, _, id, journal := abTestWorkflowAtPhase(t, phase)
			response := abPost(t, r, abWorkflowPath(id, "restore"), abTestAcks)
			abTestExpectCode(t, "restore", response, http.StatusOK)
			state, err := journal.Read(id)
			if err != nil {
				t.Fatal(err)
			}
			if state.Phase != benchmark.ABPhaseCompleted || state.Snapshot.RestoreOutcome != benchmark.ABOutcomeWritten {
				t.Fatalf("restore phase = %q outcome = %q", state.Phase, state.Snapshot.RestoreOutcome)
			}
			abTestExpectAuditEvent(t, r, "ab.workflow.restore")
		})
	}
}

// abTestConfirmedWorkflow drives a workflow through propose, apply, and an
// explicit confirm so the measure action is phase-legal, and returns the
// reloader, report directory, workflow ID, and journal store.
func abTestConfirmedWorkflow(t *testing.T) (*Reloader, string, string, *benchmark.ABJournal) {
	t.Helper()
	return abTestWorkflowAtPhase(t, "confirmed")
}

func TestABWorkflowMeasureRejectsIncompatiblePair(t *testing.T) {
	retrieval := func() *benchmark.RetrievalOptions {
		return &benchmark.RetrievalOptions{Seed: 42, Corpus: "repetitive", TargetTokens: 256, Position: 0.5}
	}
	tests := []struct {
		name   string
		mutate func(baseline, candidate *benchmark.RunRecord)
	}{
		{"different model", func(_, candidate *benchmark.RunRecord) {
			candidate.Requested.Model = "other"
			candidate.ModelBefore.Identity.PublicID = "other"
			candidate.ModelBefore.Identity.LocalID = "other"
		}},
		{"different backend", func(_, candidate *benchmark.RunRecord) {
			candidate.Requested.Backend = "other"
			candidate.ModelBefore.Identity.BackendID = "other"
		}},
		{"different workload mode", func(_, candidate *benchmark.RunRecord) {
			candidate.Requested.WorkloadMode = benchmark.WorkloadRetrieval
			candidate.Requested.Retrieval = retrieval()
		}},
		{"different retrieval settings", func(baseline, candidate *benchmark.RunRecord) {
			for _, record := range []*benchmark.RunRecord{baseline, candidate} {
				record.Requested.WorkloadMode = benchmark.WorkloadRetrieval
				record.Requested.Retrieval = retrieval()
			}
			candidate.Requested.Retrieval.Seed = 43
		}},
		{"different temperature", func(_, candidate *benchmark.RunRecord) {
			candidate.Requested.Temperature = 0.5
		}},
		{"different repetitions", func(_, candidate *benchmark.RunRecord) {
			candidate.Requested.Repetitions = 2
		}},
		{"different cache state", func(_, candidate *benchmark.RunRecord) {
			candidate.Requested.CacheState = benchmark.CacheWarm
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			abTestExpectIncompatiblePair(t, test.mutate)
		})
	}
}

func TestABWorkflowCancelFromAppliedConfirmedMeasured(t *testing.T) {
	for _, phase := range []string{"applied", "confirmed", "measured"} {
		t.Run(phase, func(t *testing.T) {
			r, _, id, journal := abTestWorkflowAtPhase(t, phase)
			abTestExpectAction(t, r, id, "cancel", `{}`, http.StatusOK, "cancel from "+phase)
			abTestExpectPhase(t, journal, id, "cancel phase", benchmark.ABPhaseCanceled)
		})
	}
}

func TestABFinishAuditNeverClaimsSuccessForUncertainOutcome(t *testing.T) {
	store := newTestAuditStore(t, "node-a")
	tx, err := store.Begin(auditEventForTest("ab.workflow.apply", "target-a", "m", strings.Repeat("a", 32)))
	if err != nil {
		t.Fatal(err)
	}
	// An unknown mutation outcome must be recorded as unknown, never succeeded.
	if err := abFinishAudit(tx, benchmark.ABOutcomeUnknown, "target-a", "m", strings.Repeat("a", 32)); err != nil {
		t.Fatal(err)
	}
	events, err := store.ListRecent(10)
	if err != nil {
		t.Fatal(err)
	}
	var completed bool
	for _, event := range events {
		if event.Phase == "completed" {
			completed = true
			if event.Outcome != "unknown" {
				t.Fatalf("uncertain outcome recorded as %q", event.Outcome)
			}
		}
	}
	if !completed {
		t.Fatal("no completed audit event")
	}
}

// auditEventForTest builds a valid audit event envelope for direct transaction tests.
func auditEventForTest(action, targetID, modelID, correlationID string) auditlog.Event {
	return auditlog.Event{
		LocalNodeID: "node-a", PrincipalType: "oidc", UserIdentityState: "verified_local",
		IdentityIssuer: "https://identity.example", VerifiedUserSubject: "operator", Role: "configure_models",
		Action: action, TargetID: targetID, ModelID: modelID, CorrelationID: correlationID,
	}
}

func TestABApplyRoutingRoutesOutcomes(t *testing.T) {
	valid := strings.Repeat("a", 32)
	tests := []struct {
		name        string
		outcome     benchmark.ABOutcome
		backupID    string
		wantPhase   benchmark.ABPhase
		wantOutcome benchmark.ABOutcome
		wantBackup  string
	}{
		{"written with backup", benchmark.ABOutcomeWritten, valid, benchmark.ABPhaseApplied, benchmark.ABOutcomeWritten, valid},
		{"written without backup", benchmark.ABOutcomeWritten, "", benchmark.ABPhaseNeedsReview, benchmark.ABOutcomeUnknown, ""},
		{"written with invalid backup", benchmark.ABOutcomeWritten, "zz", benchmark.ABPhaseNeedsReview, benchmark.ABOutcomeUnknown, ""},
		{"not written", benchmark.ABOutcomeNotWritten, valid, benchmark.ABPhaseApplied, benchmark.ABOutcomeNotWritten, ""},
		{"unknown", benchmark.ABOutcomeUnknown, valid, benchmark.ABPhaseNeedsReview, benchmark.ABOutcomeUnknown, valid},
		{"unknown without backup", benchmark.ABOutcomeUnknown, "", benchmark.ABPhaseNeedsReview, benchmark.ABOutcomeUnknown, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			route := abApplyRouting(test.outcome, test.backupID)
			if route.Phase != test.wantPhase || route.Outcome != test.wantOutcome || route.BackupID != test.wantBackup {
				t.Fatalf("routing = %+v, want %q/%q/%q", route, test.wantPhase, test.wantOutcome, test.wantBackup)
			}
		})
	}
}

func TestABWorkflowNotWrittenApplyAllowsOnlyCancel(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	// Violate the private-store permission contract so the backup write fails
	// closed; the apply records not_written with no backup reference.
	management := r.state.Load().management
	if err := os.Chmod(management.BackupStore.Directory, 0o750); err != nil {
		t.Fatal(err)
	}
	journal := abTestOpenJournal(t, r)
	id := abTestCreateWorkflow(t, r)
	abTestPropose(t, r, id)
	response := abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	abTestExpectCode(t, "apply", response, http.StatusServiceUnavailable)
	body := abDecode(t, response)
	if body["outcome"] != string(benchmark.ABOutcomeNotWritten) {
		t.Fatalf("apply outcome = %v", body["outcome"])
	}
	if body["phase"] != string(benchmark.ABPhaseApplied) || body["backup_id"] != "" {
		t.Fatalf("apply routing = %v", body)
	}
	abTestExpectJournalOutcome(t, journal, id, benchmark.ABPhaseApplied, benchmark.ABOutcomeNotWritten)
	// Confirm and restore are rejected; cancel is the only continuation.
	abTestExpectAction(t, r, id, "confirm", `{"confirm_activation":true}`, http.StatusConflict, "not_written confirm")
	abTestExpectAction(t, r, id, "restore", abTestAcks, http.StatusConflict, "not_written restore")
	abTestExpectAction(t, r, id, "measure", abTestAcks, http.StatusConflict, "not_written measure")
	abTestExpectAction(t, r, id, "cancel", `{}`, http.StatusOK, "cancel")
	abTestExpectPhase(t, journal, id, "cancel phase", benchmark.ABPhaseCanceled)
}

// abTestAppliedWithoutBackup appends apply_intent and applied (written outcome,
// no backup reference) snapshots directly to the journal, simulating a
// recorded apply whose backup reference was not durably recorded.
func abTestAppliedWithoutBackup(t *testing.T, id string, journal *benchmark.ABJournal) {
	t.Helper()
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	intent := benchmark.ABJournalSnapshot{
		SchemaVersion: benchmark.ABJournalSchemaVersion,
		WorkflowID:    id,
		Sequence:      state.Sequence + 1,
		RecordedAt:    time.Now().UTC(),
		Phase:         benchmark.ABPhaseApplyIntent,
	}
	intent = abCarryForward(state.Snapshot, intent)
	if err := journal.Append(id, state.Sequence, intent); err != nil {
		t.Fatal(err)
	}
	applied := benchmark.ABJournalSnapshot{
		SchemaVersion: benchmark.ABJournalSchemaVersion,
		WorkflowID:    id,
		Sequence:      state.Sequence + 2,
		RecordedAt:    time.Now().UTC(),
		Phase:         benchmark.ABPhaseApplied,
		Outcome:       benchmark.ABOutcomeWritten,
	}
	applied = abCarryForward(intent, applied)
	if err := journal.Append(id, state.Sequence+1, applied); err != nil {
		t.Fatal(err)
	}
}

func TestABWorkflowWrittenWithoutBackupRequiresReview(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	journal := abTestOpenJournal(t, r)
	id := abTestCreateWorkflow(t, r)
	abTestPropose(t, r, id)
	abTestAppliedWithoutBackup(t, id, journal)
	// Confirm and restore are rejected; the workflow stays applied.
	abTestExpectAction(t, r, id, "confirm", `{"confirm_activation":true}`, http.StatusConflict, "confirm without backup")
	abTestExpectAction(t, r, id, "restore", abTestAcks, http.StatusConflict, "restore without backup")
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseApplied || state.Snapshot.BackupID != "" {
		t.Fatalf("state = %q/%q", state.Phase, state.Snapshot.BackupID)
	}
}

// abTestBackupRecordPath returns the stored backup record path for a backup ID.
func abTestBackupRecordPath(backupDir, backupID string) string {
	return filepath.Join(backupDir, "backup-"+backupID+".json")
}

// abTestTamperBackupRecord rewrites the stored backup record's JSON info
// fields in place, keeping the record structurally valid so the binding check
// — not record validation — decides the outcome.
func abTestTamperBackupRecord(t *testing.T, backupDir, backupID string, mutate func(info map[string]any)) {
	t.Helper()
	data, err := os.ReadFile(abTestBackupRecordPath(backupDir, backupID))
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	info, ok := record["info"].(map[string]any)
	if !ok {
		t.Fatal("backup record has no info object")
	}
	mutate(info)
	updated, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abTestBackupRecordPath(backupDir, backupID), updated, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestABWorkflowBackupRecordMissingRejectsProgression verifies that a deleted
// backup record stops confirm, measure, and restore with 404 and never advances
// the journal; the written outcome stays recorded.
func TestABWorkflowBackupRecordMissingRejectsProgression(t *testing.T) {
	r, reportDir := abTestReloader(t)
	abTestManagementTarget(t, r)
	journal := abTestOpenJournal(t, r)
	id := abTestCreateWorkflow(t, r)
	abTestPropose(t, r, id)
	abTestApply(t, r, id)
	abTestRemoveBackupRecord(t, r, journal, id)
	abTestExpectAction(t, r, id, "confirm", `{"confirm_activation":true}`, http.StatusNotFound, "missing-record confirm")
	abTestExpectAction(t, r, id, "restore", abTestAcks, http.StatusNotFound, "missing-record restore")
	abTestExpectJournalOutcome(t, journal, id, benchmark.ABPhaseApplied, benchmark.ABOutcomeWritten)
	// Confirm succeeded only when the record is present, so reach confirmed
	// through a second workflow to prove measure also fails closed on a
	// missing record. The first apply rewrote the target settings, so the
	// second proposal must request a different value to remain a real diff.
	id2 := abTestCreateWorkflow(t, r)
	abTestProposeSettings(t, r, id2, `{"context_size":2048}`)
	abTestApply(t, r, id2)
	abTestConfirm(t, r, id2)
	abTestRemoveBackupRecord(t, r, journal, id2)
	abTestWriteRunPair(t, reportDir)
	abTestExpectAction(t, r, id2, "measure", abTestMeasureBody(abTestBaselineRunID, abTestCandidateRunID), http.StatusNotFound, "missing-record measure")
	abTestExpectJournalOutcome(t, journal, id2, benchmark.ABPhaseConfirmed, benchmark.ABOutcomeWritten)
}

// TestABWorkflowBackupBindingMismatchRejected verifies that a stored backup
// record bound to a different target, model, or proposal stops confirm and
// restore with 409, leaves the journal untouched, and cannot redirect the
// rollback to another configured target.
func TestABWorkflowBackupBindingMismatchRejected(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(info map[string]any)
	}{
		{"target", func(info map[string]any) { info["target_id"] = "target-b" }},
		{"model", func(info map[string]any) { info["model_id"] = "other" }},
		{"proposal", func(info map[string]any) { info["proposal_id"] = strings.Repeat("b", 32) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			abTestExpectBindingMismatch(t, test.mutate)
		})
	}
}

// TestABWorkflowBackupRecordCorruptRejectsProgression verifies that a corrupt
// backup record (internally inconsistent revision) stops confirm with 503 and
// leaves the journal untouched.
func TestABWorkflowBackupRecordCorruptRejectsProgression(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	journal := abTestOpenJournal(t, r)
	id := abTestCreateWorkflow(t, r)
	abTestPropose(t, r, id)
	abTestApply(t, r, id)
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	// Break the record's internal consistency: the source revision digest no
	// longer matches the stored source bytes.
	abTestTamperBackupRecord(t, r.state.Load().management.BackupStore.Directory,
		state.Snapshot.BackupID, func(info map[string]any) {
			info["source_revision"] = strings.Repeat("c", 64)
		})
	abTestExpectAction(t, r, id, "confirm", `{"confirm_activation":true}`, http.StatusServiceUnavailable, "corrupt confirm")
	abTestExpectJournalOutcome(t, journal, id, benchmark.ABPhaseApplied, benchmark.ABOutcomeWritten)
}

// TestABWorkflowMeasureRejectsIdenticalRunIDs verifies that a measure request
// whose baseline and candidate IDs are the same run is rejected before any
// journal advance, even when that run exists and is otherwise valid.
func TestABWorkflowMeasureRejectsIdenticalRunIDs(t *testing.T) {
	r, reportDir, id, journal := abTestConfirmedWorkflow(t)
	runID := "bench-0123456789abcdef0123456789abcdef"
	abTestWriteRun(t, reportDir, abTestRunRecord(runID))
	abTestExpectAction(t, r, id, "measure", abTestMeasureBody(runID, runID), http.StatusBadRequest, "identical-ID measure")
	abTestExpectMeasureRejected(t, journal, id)
}

func TestABWorkflowNeedsReviewTakesNoActions(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	journal := abTestOpenJournal(t, r)
	id := abTestCreateWorkflow(t, r)
	abTestPropose(t, r, id)
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	needsReview := benchmark.ABJournalSnapshot{
		SchemaVersion: benchmark.ABJournalSchemaVersion,
		WorkflowID:    id,
		Sequence:      state.Sequence + 1,
		RecordedAt:    time.Now().UTC(),
		Phase:         benchmark.ABPhaseNeedsReview,
		Outcome:       benchmark.ABOutcomeUnknown,
	}
	needsReview = abCarryForward(state.Snapshot, needsReview)
	if err := journal.Append(id, state.Sequence, needsReview); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"confirm", "measure", "restore", "cancel"} {
		abTestExpectAction(t, r, id, action, abTestAcks, http.StatusConflict, "needs_review "+action)
	}
	abTestExpectJournalOutcome(t, journal, id, benchmark.ABPhaseNeedsReview, benchmark.ABOutcomeUnknown)
}

func TestABWorkflowStaleSequenceMapsToConflict(t *testing.T) {
	r := &Reloader{logger: discardLogger()}
	response := httptest.NewRecorder()
	r.writeABError(response, benchmark.ErrABJournalStale)
	if response.Code != http.StatusConflict {
		t.Fatalf("stale = %d %s", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	r.writeABError(response, benchmark.ErrABWorkflowNotFound)
	if response.Code != http.StatusNotFound {
		t.Fatalf("not found = %d %s", response.Code, response.Body.String())
	}
}

func TestABWorkflowListShowsWorkflowStates(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	id := abTestCreateWorkflow(t, r)
	request := httptest.NewRequest(http.MethodGet, "https://catalog.example/admin/api/v1/management/ab/workflows", nil)
	request.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "operator"})
	listResponse := httptest.NewRecorder()
	r.ServeHTTP(listResponse, request)
	if listResponse.Code != http.StatusOK {
		t.Fatalf("list = %d %s", listResponse.Code, listResponse.Body.String())
	}
	var result struct {
		Workflows []benchmark.ABJournalState `json:"workflows"`
	}
	if err := json.Unmarshal(listResponse.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Workflows) != 1 || result.Workflows[0].WorkflowID != id ||
		result.Workflows[0].Phase != benchmark.ABPhaseOpen {
		t.Fatalf("list = %+v", result.Workflows)
	}
}
