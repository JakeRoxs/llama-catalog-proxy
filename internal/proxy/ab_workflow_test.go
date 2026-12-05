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

func TestABWorkflowFullLifecycleReachesCompleted(t *testing.T) {
	r, reportDir := abTestReloader(t)
	abTestManagementTarget(t, r)
	journal, err := benchmark.NewABJournal(reportDir)
	if err != nil {
		t.Fatal(err)
	}
	phase := func(t *testing.T, id string) benchmark.ABPhase {
		t.Helper()
		state, err := journal.Read(id)
		if err != nil {
			t.Fatal(err)
		}
		return state.Phase
	}

	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", response.Code, response.Body.String())
	}
	id := abDecode(t, response)["workflow_id"].(string)
	if got := phase(t, id); got != benchmark.ABPhaseOpen {
		t.Fatalf("created phase = %q", got)
	}

	response = abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
	if response.Code != http.StatusOK {
		t.Fatalf("propose = %d %s", response.Code, response.Body.String())
	}
	if got := phase(t, id); got != benchmark.ABPhaseProposed {
		t.Fatalf("proposed phase = %q", got)
	}

	response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	if response.Code != http.StatusOK {
		t.Fatalf("apply = %d %s", response.Code, response.Body.String())
	}
	if outcome := abDecode(t, response)["outcome"]; outcome != string(benchmark.ABOutcomeWritten) {
		t.Fatalf("apply outcome = %v", outcome)
	}
	if got := phase(t, id); got != benchmark.ABPhaseApplied {
		t.Fatalf("applied phase = %q", got)
	}

	response = abPost(t, r, abWorkflowPath(id, "confirm"), `{"confirm_activation":true}`)
	if response.Code != http.StatusOK {
		t.Fatalf("confirm = %d %s", response.Code, response.Body.String())
	}
	if got := phase(t, id); got != benchmark.ABPhaseConfirmed {
		t.Fatalf("confirmed phase = %q", got)
	}

	baselineID := "bench-0123456789abcdef0123456789abcdef"
	candidateID := "bench-abcdef0123456789abcdef0123456789"
	for _, runID := range []string{baselineID, candidateID} {
		if _, err := benchmark.WriteRun(reportDir, abTestRunRecord(runID)); err != nil {
			t.Fatal(err)
		}
	}
	response = abPost(t, r, abWorkflowPath(id, "measure"),
		fmt.Sprintf(`{"baseline_run_id":%q,"candidate_run_id":%q}`, baselineID, candidateID))
	if response.Code != http.StatusOK {
		t.Fatalf("measure = %d %s", response.Code, response.Body.String())
	}
	if got := phase(t, id); got != benchmark.ABPhaseMeasured {
		t.Fatalf("measured phase = %q", got)
	}

	response = abPost(t, r, abWorkflowPath(id, "restore"), abTestAcks)
	if response.Code != http.StatusOK {
		t.Fatalf("restore = %d %s", response.Code, response.Body.String())
	}
	if got := phase(t, id); got != benchmark.ABPhaseCompleted {
		t.Fatalf("completed phase = %q", got)
	}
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
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", response.Code, response.Body.String())
	}
	id := abDecode(t, response)["workflow_id"].(string)
	// The target command already declares -c 8192; requesting the same value
	// produces an empty variant diff that the journal would refuse.
	response = abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":8192}}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("no-op propose = %d %s", response.Code, response.Body.String())
	}
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseOpen || state.Sequence != 1 {
		t.Fatalf("rejected propose advanced the journal: %+v", state)
	}
}

func TestABWorkflowProposeRejectsCrossBinding(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", response.Code, response.Body.String())
	}
	id := abDecode(t, response)["workflow_id"].(string)
	// A cross-model proposal is rejected before the proposal is saved and
	// before the journal advances.
	response = abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"other","settings":{"context_size":4096}}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("cross-model propose = %d %s", response.Code, response.Body.String())
	}
	// A cross-target proposal is rejected the same way even when the target
	// is unknown to the current management configuration.
	response = abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-b","model_id":"m","settings":{"context_size":4096}}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("cross-target propose = %d %s", response.Code, response.Body.String())
	}
	proposalDir := r.state.Load().management.ProposalStore.Directory
	entries, err := os.ReadDir(proposalDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("rejected propose saved %d proposals", len(entries))
	}
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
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
	response = abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
	if response.Code != http.StatusOK {
		t.Fatalf("bound propose = %d %s", response.Code, response.Body.String())
	}
}

func TestABWorkflowConfirmRequiresExplicitActivation(t *testing.T) {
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
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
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
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseApplied || state.Sequence != 4 {
		t.Fatalf("rejected confirm advanced the journal: %+v", state)
	}
	response = abPost(t, r, abWorkflowPath(id, "confirm"), `{"confirm_activation":true}`)
	if response.Code != http.StatusOK {
		t.Fatalf("explicit confirm = %d %s", response.Code, response.Body.String())
	}
	state, err = journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseConfirmed {
		t.Fatalf("confirmed phase = %q", state.Phase)
	}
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
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	id := abDecode(t, response)["workflow_id"].(string)
	abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)

	response = abPost(t, r, abWorkflowPath(id, "apply"),
		`{"acknowledge_review":true,"acknowledge_disruption":true}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("partial acks = %d %s", response.Code, response.Body.String())
	}
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseProposed || state.Sequence != 2 {
		t.Fatalf("rejected apply advanced the journal: %+v", state)
	}
}

func TestABWorkflowPhaseRejections(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	id := abDecode(t, response)["workflow_id"].(string)

	// From open: confirm, measure, and apply are rejected; cancel is allowed.
	for _, action := range []string{"confirm", "measure", "apply"} {
		response := abPost(t, r, abWorkflowPath(id, action), abTestAcks)
		if response.Code != http.StatusConflict {
			t.Fatalf("open %s = %d %s", action, response.Code, response.Body.String())
		}
	}
	response = abPost(t, r, abWorkflowPath(id, "cancel"), `{}`)
	if response.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", response.Code, response.Body.String())
	}
	response = abPost(t, r, abWorkflowPath(id, "cancel"), `{}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("second cancel = %d %s", response.Code, response.Body.String())
	}
}

func TestABWorkflowUnknownActionAndWorkflow(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	id := abDecode(t, response)["workflow_id"].(string)

	response = abPost(t, r, abWorkflowPath(id, "bogus"), `{}`)
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown action = %d %s", response.Code, response.Body.String())
	}
	response = abPost(t, r, abWorkflowPath(id, "confirm/extra"), `{}`)
	if response.Code != http.StatusNotFound {
		t.Fatalf("segmented action = %d %s", response.Code, response.Body.String())
	}
	unknown := "abw-0123456789abcdef0123456789abcdef"
	response = abPost(t, r, abWorkflowPath(unknown, "cancel"), `{}`)
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown workflow = %d %s", response.Code, response.Body.String())
	}
}

func TestABWorkflowRestoreRoutesToNeedsReview(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	id := abDecode(t, response)["workflow_id"].(string)
	abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
	response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	if response.Code != http.StatusOK {
		t.Fatalf("apply = %d %s", response.Code, response.Body.String())
	}
	// Externally change the target so the rollback recheck fails closed.
	target := r.state.Load().management.Targets["target-a"]
	if err := os.WriteFile(filepath.Join(target.Directory, target.Filename),
		[]byte("models: {m: {cmd: 'llama-server -m /models/a.gguf -c 8192'}}\n# external\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	response = abPost(t, r, abWorkflowPath(id, "restore"), abTestAcks)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("restore = %d %s", response.Code, response.Body.String())
	}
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
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", response.Code, response.Body.String())
	}
	id := abDecode(t, response)["workflow_id"].(string)
	response = abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
	if response.Code != http.StatusOK {
		t.Fatalf("propose = %d %s", response.Code, response.Body.String())
	}
	// Apply mutates the target, so it must fail closed when the audit store
	// cannot record the transaction; the journal must not advance.
	response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("apply without audit store = %d %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "audit store unavailable") {
		t.Fatalf("apply error = %q", response.Body.String())
	}
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseProposed || state.Sequence != 2 {
		t.Fatalf("failed-closed apply advanced the journal: %+v", state)
	}
	// Restore from the proposed phase is phase-gated before any audit
	// transaction begins, so it must be rejected without journal movement.
	response = abPost(t, r, abWorkflowPath(id, "restore"), abTestAcks)
	if response.Code != http.StatusConflict {
		t.Fatalf("restore from proposed = %d %s", response.Code, response.Body.String())
	}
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
	for _, throughMeasure := range []bool{false, true} {
		name := "confirmed"
		if throughMeasure {
			name = "measured"
		}
		t.Run(name, func(t *testing.T) {
			r, reportDir := abTestReloader(t)
			abTestManagementTarget(t, r)
			journal, err := benchmark.NewABJournal(reportDir)
			if err != nil {
				t.Fatal(err)
			}
			response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
			id := abDecode(t, response)["workflow_id"].(string)
			abPost(t, r, abWorkflowPath(id, "propose"),
				`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
			response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
			if response.Code != http.StatusOK {
				t.Fatalf("apply = %d %s", response.Code, response.Body.String())
			}
			response = abPost(t, r, abWorkflowPath(id, "confirm"), `{"confirm_activation":true}`)
			if response.Code != http.StatusOK {
				t.Fatalf("confirm = %d %s", response.Code, response.Body.String())
			}
			if throughMeasure {
				baselineID := "bench-0123456789abcdef0123456789abcdef"
				candidateID := "bench-abcdef0123456789abcdef0123456789"
				for _, runID := range []string{baselineID, candidateID} {
					if _, err := benchmark.WriteRun(reportDir, abTestRunRecord(runID)); err != nil {
						t.Fatal(err)
					}
				}
				response = abPost(t, r, abWorkflowPath(id, "measure"),
					fmt.Sprintf(`{"baseline_run_id":%q,"candidate_run_id":%q}`, baselineID, candidateID))
				if response.Code != http.StatusOK {
					t.Fatalf("measure = %d %s", response.Code, response.Body.String())
				}
			}
			response = abPost(t, r, abWorkflowPath(id, "restore"), abTestAcks)
			if response.Code != http.StatusOK {
				t.Fatalf("restore = %d %s", response.Code, response.Body.String())
			}
			state, err := journal.Read(id)
			if err != nil {
				t.Fatal(err)
			}
			if state.Phase != benchmark.ABPhaseCompleted || state.Snapshot.RestoreOutcome != benchmark.ABOutcomeWritten {
				t.Fatalf("restore phase = %q outcome = %q", state.Phase, state.Snapshot.RestoreOutcome)
			}
			events, err := r.auditStore.ListRecent(20)
			if err != nil {
				t.Fatal(err)
			}
			var found bool
			for _, event := range events {
				if event.Action == "ab.workflow.restore" && event.Phase == "completed" && event.Outcome == "succeeded" {
					found = true
				}
			}
			if !found {
				t.Fatalf("no succeeded ab.workflow.restore audit event: %+v", events)
			}
		})
	}
}

// abTestConfirmedWorkflow drives a workflow through propose, apply, and an
// explicit confirm so the measure action is phase-legal, and returns the
// reloader, report directory, workflow ID, and journal store.
func abTestConfirmedWorkflow(t *testing.T) (*Reloader, string, string, *benchmark.ABJournal) {
	t.Helper()
	r, reportDir := abTestReloader(t)
	abTestManagementTarget(t, r)
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", response.Code, response.Body.String())
	}
	id := abDecode(t, response)["workflow_id"].(string)
	abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
	response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	if response.Code != http.StatusOK {
		t.Fatalf("apply = %d %s", response.Code, response.Body.String())
	}
	response = abPost(t, r, abWorkflowPath(id, "confirm"), `{"confirm_activation":true}`)
	if response.Code != http.StatusOK {
		t.Fatalf("confirm = %d %s", response.Code, response.Body.String())
	}
	journal, err := benchmark.NewABJournal(reportDir)
	if err != nil {
		t.Fatal(err)
	}
	return r, reportDir, id, journal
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
			r, reportDir, id, journal := abTestConfirmedWorkflow(t)
			baselineID := "bench-0123456789abcdef0123456789abcdef"
			candidateID := "bench-abcdef0123456789abcdef0123456789"
			baseline := abTestRunRecord(baselineID)
			candidate := abTestRunRecord(candidateID)
			test.mutate(&baseline, &candidate)
			if _, err := benchmark.WriteRun(reportDir, baseline); err != nil {
				t.Fatal(err)
			}
			if _, err := benchmark.WriteRun(reportDir, candidate); err != nil {
				t.Fatal(err)
			}
			response := abPost(t, r, abWorkflowPath(id, "measure"),
				fmt.Sprintf(`{"baseline_run_id":%q,"candidate_run_id":%q}`, baselineID, candidateID))
			if response.Code != http.StatusBadRequest {
				t.Fatalf("measure = %d %s", response.Code, response.Body.String())
			}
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
		})
	}
}

func TestABWorkflowCancelFromAppliedConfirmedMeasured(t *testing.T) {
	for _, phase := range []string{"applied", "confirmed", "measured"} {
		t.Run(phase, func(t *testing.T) {
			r, reportDir := abTestReloader(t)
			abTestManagementTarget(t, r)
			journal, err := benchmark.NewABJournal(reportDir)
			if err != nil {
				t.Fatal(err)
			}
			response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
			id := abDecode(t, response)["workflow_id"].(string)
			abPost(t, r, abWorkflowPath(id, "propose"),
				`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
			response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
			if response.Code != http.StatusOK {
				t.Fatalf("apply = %d %s", response.Code, response.Body.String())
			}
			if phase != "applied" {
				response = abPost(t, r, abWorkflowPath(id, "confirm"), `{"confirm_activation":true}`)
				if response.Code != http.StatusOK {
					t.Fatalf("confirm = %d %s", response.Code, response.Body.String())
				}
			}
			if phase == "measured" {
				baselineID := "bench-0123456789abcdef0123456789abcdef"
				candidateID := "bench-abcdef0123456789abcdef0123456789"
				for _, runID := range []string{baselineID, candidateID} {
					if _, err := benchmark.WriteRun(reportDir, abTestRunRecord(runID)); err != nil {
						t.Fatal(err)
					}
				}
				response = abPost(t, r, abWorkflowPath(id, "measure"),
					fmt.Sprintf(`{"baseline_run_id":%q,"candidate_run_id":%q}`, baselineID, candidateID))
				if response.Code != http.StatusOK {
					t.Fatalf("measure = %d %s", response.Code, response.Body.String())
				}
			}
			response = abPost(t, r, abWorkflowPath(id, "cancel"), `{}`)
			if response.Code != http.StatusOK {
				t.Fatalf("cancel from %s = %d %s", phase, response.Code, response.Body.String())
			}
			state, err := journal.Read(id)
			if err != nil {
				t.Fatal(err)
			}
			if state.Phase != benchmark.ABPhaseCanceled {
				t.Fatalf("cancel phase = %q", state.Phase)
			}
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
		name     string
		outcome  benchmark.ABOutcome
		backupID string
		want     benchmark.ABPhase
	}{
		{"written with backup", benchmark.ABOutcomeWritten, valid, benchmark.ABPhaseApplied},
		{"written without backup", benchmark.ABOutcomeWritten, "", benchmark.ABPhaseNeedsReview},
		{"written with invalid backup", benchmark.ABOutcomeWritten, "zz", benchmark.ABPhaseNeedsReview},
		{"not written", benchmark.ABOutcomeNotWritten, valid, benchmark.ABPhaseApplied},
		{"unknown", benchmark.ABOutcomeUnknown, valid, benchmark.ABPhaseNeedsReview},
		{"unknown without backup", benchmark.ABOutcomeUnknown, "", benchmark.ABPhaseNeedsReview},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			route := abApplyRouting(test.outcome, test.backupID)
			if route.Phase != test.want {
				t.Fatalf("phase = %q, want %q", route.Phase, test.want)
			}
			if test.outcome == benchmark.ABOutcomeNotWritten {
				if route.Outcome != benchmark.ABOutcomeNotWritten {
					t.Fatalf("outcome = %q", route.Outcome)
				}
				if route.BackupID != "" {
					t.Fatalf("not_written must drop the backup reference, got %q", route.BackupID)
				}
			}
			if test.want == benchmark.ABPhaseNeedsReview {
				if route.Outcome != benchmark.ABOutcomeUnknown {
					t.Fatalf("needs_review outcome = %q, want unknown", route.Outcome)
				}
			} else if test.outcome == benchmark.ABOutcomeWritten {
				if route.Outcome != benchmark.ABOutcomeWritten || route.BackupID != valid {
					t.Fatalf("applied routing = %+v", route)
				}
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
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	id := abDecode(t, response)["workflow_id"].(string)
	abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
	response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("apply = %d %s", response.Code, response.Body.String())
	}
	body := abDecode(t, response)
	if body["outcome"] != string(benchmark.ABOutcomeNotWritten) {
		t.Fatalf("apply outcome = %v", body["outcome"])
	}
	if body["phase"] != string(benchmark.ABPhaseApplied) || body["backup_id"] != "" {
		t.Fatalf("apply routing = %v", body)
	}
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseApplied || state.Snapshot.Outcome != benchmark.ABOutcomeNotWritten {
		t.Fatalf("state = %q/%q", state.Phase, state.Snapshot.Outcome)
	}
	// Confirm and restore are rejected; cancel is the only continuation.
	response = abPost(t, r, abWorkflowPath(id, "confirm"), `{"confirm_activation":true}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("not_written confirm = %d %s", response.Code, response.Body.String())
	}
	response = abPost(t, r, abWorkflowPath(id, "restore"), abTestAcks)
	if response.Code != http.StatusConflict {
		t.Fatalf("not_written restore = %d %s", response.Code, response.Body.String())
	}
	response = abPost(t, r, abWorkflowPath(id, "measure"), abTestAcks)
	if response.Code != http.StatusConflict {
		t.Fatalf("not_written measure = %d %s", response.Code, response.Body.String())
	}
	response = abPost(t, r, abWorkflowPath(id, "cancel"), `{}`)
	if response.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", response.Code, response.Body.String())
	}
	state, err = journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseCanceled {
		t.Fatalf("cancel phase = %q", state.Phase)
	}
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
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	id := abDecode(t, response)["workflow_id"].(string)
	abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
	abTestAppliedWithoutBackup(t, id, journal)
	// Confirm and restore are rejected; the workflow stays applied.
	response = abPost(t, r, abWorkflowPath(id, "confirm"), `{"confirm_activation":true}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("confirm without backup = %d %s", response.Code, response.Body.String())
	}
	response = abPost(t, r, abWorkflowPath(id, "restore"), abTestAcks)
	if response.Code != http.StatusConflict {
		t.Fatalf("restore without backup = %d %s", response.Code, response.Body.String())
	}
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
	journal, err := benchmark.NewABJournal(reportDir)
	if err != nil {
		t.Fatal(err)
	}
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	id := abDecode(t, response)["workflow_id"].(string)
	abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
	response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	if response.Code != http.StatusOK {
		t.Fatalf("apply = %d %s", response.Code, response.Body.String())
	}
	state, err := journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	backupDir := r.state.Load().management.BackupStore.Directory
	if err := os.Remove(abTestBackupRecordPath(backupDir, state.Snapshot.BackupID)); err != nil {
		t.Fatal(err)
	}
	response = abPost(t, r, abWorkflowPath(id, "confirm"), `{"confirm_activation":true}`)
	if response.Code != http.StatusNotFound {
		t.Fatalf("missing-record confirm = %d %s", response.Code, response.Body.String())
	}
	response = abPost(t, r, abWorkflowPath(id, "restore"), abTestAcks)
	if response.Code != http.StatusNotFound {
		t.Fatalf("missing-record restore = %d %s", response.Code, response.Body.String())
	}
	state, err = journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseApplied || state.Snapshot.Outcome != benchmark.ABOutcomeWritten {
		t.Fatalf("state = %q/%q", state.Phase, state.Snapshot.Outcome)
	}
	// Confirm succeeded only when the record is present, so reach confirmed
	// through a second workflow to prove measure also fails closed on a
	// missing record. The first apply rewrote the target settings, so the
	// second proposal must request a different value to remain a real diff.
	response = abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	id2 := abDecode(t, response)["workflow_id"].(string)
	response = abPost(t, r, abWorkflowPath(id2, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":2048}}`)
	if response.Code != http.StatusOK {
		t.Fatalf("propose = %d %s", response.Code, response.Body.String())
	}
	response = abPost(t, r, abWorkflowPath(id2, "apply"), abTestAcks)
	if response.Code != http.StatusOK {
		t.Fatalf("apply = %d %s", response.Code, response.Body.String())
	}
	response = abPost(t, r, abWorkflowPath(id2, "confirm"), `{"confirm_activation":true}`)
	if response.Code != http.StatusOK {
		t.Fatalf("confirm = %d %s", response.Code, response.Body.String())
	}
	state2, err := journal.Read(id2)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(abTestBackupRecordPath(backupDir, state2.Snapshot.BackupID)); err != nil {
		t.Fatal(err)
	}
	baselineID := "bench-0123456789abcdef0123456789abcdef"
	candidateID := "bench-abcdef0123456789abcdef0123456789"
	for _, runID := range []string{baselineID, candidateID} {
		if _, err := benchmark.WriteRun(reportDir, abTestRunRecord(runID)); err != nil {
			t.Fatal(err)
		}
	}
	response = abPost(t, r, abWorkflowPath(id2, "measure"),
		fmt.Sprintf(`{"baseline_run_id":%q,"candidate_run_id":%q}`, baselineID, candidateID))
	if response.Code != http.StatusNotFound {
		t.Fatalf("missing-record measure = %d %s", response.Code, response.Body.String())
	}
	state2, err = journal.Read(id2)
	if err != nil {
		t.Fatal(err)
	}
	if state2.Phase != benchmark.ABPhaseConfirmed || state2.Snapshot.Outcome != benchmark.ABOutcomeWritten {
		t.Fatalf("state = %q/%q", state2.Phase, state2.Snapshot.Outcome)
	}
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
			r, _ := abTestReloader(t)
			abTestManagementTarget(t, r)
			// Register a second target so a misbound record could otherwise
			// redirect the rollback to it.
			targetBDir := t.TempDir()
			sourceB := []byte("models: {m: {cmd: 'llama-server -m /models/b.gguf -c 8192'}}\n")
			if err := os.WriteFile(filepath.Join(targetBDir, "config.yaml"), sourceB, 0o640); err != nil {
				t.Fatal(err)
			}
			management := r.state.Load().management
			management.Targets["target-b"] = config.ManagementTarget{Directory: targetBDir, Filename: "config.yaml"}
			journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
			if err != nil {
				t.Fatal(err)
			}
			response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
			id := abDecode(t, response)["workflow_id"].(string)
			abPost(t, r, abWorkflowPath(id, "propose"),
				`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
			response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
			if response.Code != http.StatusOK {
				t.Fatalf("apply = %d %s", response.Code, response.Body.String())
			}
			state, err := journal.Read(id)
			if err != nil {
				t.Fatal(err)
			}
			backupDir := management.BackupStore.Directory
			abTestTamperBackupRecord(t, backupDir, state.Snapshot.BackupID, test.mutate)
			response = abPost(t, r, abWorkflowPath(id, "confirm"), `{"confirm_activation":true}`)
			if response.Code != http.StatusConflict {
				t.Fatalf("mismatch confirm = %d %s", response.Code, response.Body.String())
			}
			response = abPost(t, r, abWorkflowPath(id, "restore"), abTestAcks)
			if response.Code != http.StatusConflict {
				t.Fatalf("mismatch restore = %d %s", response.Code, response.Body.String())
			}
			state, err = journal.Read(id)
			if err != nil {
				t.Fatal(err)
			}
			if state.Phase != benchmark.ABPhaseApplied || state.Snapshot.Outcome != benchmark.ABOutcomeWritten {
				t.Fatalf("state = %q/%q", state.Phase, state.Snapshot.Outcome)
			}
			// Neither target's configuration may have changed.
			restoredB, err := os.ReadFile(filepath.Join(targetBDir, "config.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if string(restoredB) != string(sourceB) {
				t.Fatalf("misbound record redirected rollback: %s", restoredB)
			}
		})
	}
}

// TestABWorkflowBackupRecordCorruptRejectsProgression verifies that a corrupt
// backup record (internally inconsistent revision) stops confirm with 503 and
// leaves the journal untouched.
func TestABWorkflowBackupRecordCorruptRejectsProgression(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	id := abDecode(t, response)["workflow_id"].(string)
	abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
	response = abPost(t, r, abWorkflowPath(id, "apply"), abTestAcks)
	if response.Code != http.StatusOK {
		t.Fatalf("apply = %d %s", response.Code, response.Body.String())
	}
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
	response = abPost(t, r, abWorkflowPath(id, "confirm"), `{"confirm_activation":true}`)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("corrupt confirm = %d %s", response.Code, response.Body.String())
	}
	state, err = journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseApplied || state.Snapshot.Outcome != benchmark.ABOutcomeWritten {
		t.Fatalf("state = %q/%q", state.Phase, state.Snapshot.Outcome)
	}
}

// TestABWorkflowMeasureRejectsIdenticalRunIDs verifies that a measure request
// whose baseline and candidate IDs are the same run is rejected before any
// journal advance, even when that run exists and is otherwise valid.
func TestABWorkflowMeasureRejectsIdenticalRunIDs(t *testing.T) {
	r, reportDir, id, journal := abTestConfirmedWorkflow(t)
	runID := "bench-0123456789abcdef0123456789abcdef"
	if _, err := benchmark.WriteRun(reportDir, abTestRunRecord(runID)); err != nil {
		t.Fatal(err)
	}
	response := abPost(t, r, abWorkflowPath(id, "measure"),
		fmt.Sprintf(`{"baseline_run_id":%q,"candidate_run_id":%q}`, runID, runID))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("identical-ID measure = %d %s", response.Code, response.Body.String())
	}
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

func TestABWorkflowNeedsReviewTakesNoActions(t *testing.T) {
	r, _ := abTestReloader(t)
	abTestManagementTarget(t, r)
	journal, err := benchmark.NewABJournal(r.benchmark.config.ReportDirectory)
	if err != nil {
		t.Fatal(err)
	}
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	id := abDecode(t, response)["workflow_id"].(string)
	abPost(t, r, abWorkflowPath(id, "propose"),
		`{"target_id":"target-a","model_id":"m","settings":{"context_size":4096}}`)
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
		response = abPost(t, r, abWorkflowPath(id, action), abTestAcks)
		if response.Code != http.StatusConflict {
			t.Fatalf("needs_review %s = %d %s", action, response.Code, response.Body.String())
		}
	}
	state, err = journal.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != benchmark.ABPhaseNeedsReview || state.Snapshot.Outcome != benchmark.ABOutcomeUnknown {
		t.Fatalf("state = %q/%q", state.Phase, state.Snapshot.Outcome)
	}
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
	response := abPost(t, r, "/admin/api/v1/management/ab/workflows", `{"target_id":"target-a","model_id":"m"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", response.Code, response.Body.String())
	}
	id := abDecode(t, response)["workflow_id"].(string)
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
