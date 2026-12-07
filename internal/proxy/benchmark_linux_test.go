//go:build linux

package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/benchmark"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
)

type benchmarkAPIFixture struct {
	server     *httptest.Server
	reloader   *Reloader
	path       string
	configText string
	diagnostic string
	calls      *atomic.Int32
	started    chan struct{}
	release    chan struct{}
	request    func(method, path, role, csrf, origin, body string) *httptest.ResponseRecorder
}

func newBenchmarkAPIFixture(t *testing.T) *benchmarkAPIFixture {
	t.Helper()
	fixture := &benchmarkAPIFixture{
		diagnostic: strings.Repeat("d", 32),
		calls:      &atomic.Int32{},
		started:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	var once sync.Once
	fixture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fixture.calls.Add(1)
		switch req.URL.Path {
		case "/diagnostics/v1/models":
			serveBenchmarkModelObservation(t, w, req, fixture.diagnostic, "m")
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{
				"id":   "m",
				"meta": map[string]any{"llamaswap": map[string]any{"aliases": []any{"short"}}},
			}}})
		case "/v1/chat/completions":
			once.Do(func() { close(fixture.started) })
			select {
			case <-req.Context().Done():
			case <-fixture.release:
			}
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(func() {
		close(fixture.release)
		fixture.server.Close()
	})

	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	fixture.path = configPath(t)
	fixture.configText = fmt.Sprintf(`default_backend: local
backends: {local: {url: %q}}
diagnostics_api_key: %q
benchmark: {proxy_origin: %q, report_directory: %q, public_read_only: true}
management_ui:
  issuer_url: "https://identity.example"
  client_id: "catalog-client"
  client_secret: %q
  redirect_url: "https://catalog.example/admin/auth/callback"
  role_groups: {view: ["viewers"], operate: ["operators"]}
`, fixture.server.URL, fixture.diagnostic, fixture.server.URL, directory, strings.Repeat("s", 32))
	if err := os.WriteFile(fixture.path, []byte(fixture.configText), 0o600); err != nil {
		t.Fatal(err)
	}
	reloader, _, err := NewReloader(fixture.path, discardLogger(), nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	fixture.reloader = reloader
	state := reloader.state.Load()
	handler, ok := state.handler.(*Handler)
	if !ok {
		t.Fatal("reloader state did not install a handler")
	}
	handler.catalog.RefreshBackendModels(t.Context(), []string{"local"}, time.Minute)
	if len(handler.catalog.BackendModels()) == 0 {
		t.Fatal("benchmark catalog warm-up returned no models")
	}
	// Warm-up consumed backend catalog fetches; job tests assert zero calls.
	fixture.calls.Store(0)
	now := time.Now()
	reloader.adminAuth.sessions["view"] = adminSession{subject: "viewer-1", roles: []string{"view"},
		csrf: "view-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	reloader.adminAuth.sessions["operate"] = adminSession{subject: "operator-1", roles: []string{"operate"},
		csrf: "operate-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	fixture.request = func(method, path, role, csrf, origin, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://proxy.test"+path, strings.NewReader(body))
		if role != "" {
			req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: role})
		}
		if csrf != "" {
			req.Header.Set(adminCSRFHeader, csrf)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		fixture.reloader.ServeHTTP(recorder, req)
		return recorder
	}
	t.Cleanup(fixture.reloader.Stop)
	return fixture
}

func serveBenchmarkModelObservation(t *testing.T, w http.ResponseWriter, req *http.Request, diagnostic string, model string) {
	t.Helper()
	if req.Header.Get("Authorization") != "Bearer "+diagnostic {
		t.Error("wrong diagnostics credential")
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"models": []any{map[string]any{
			"identity":  map[string]string{"backend_id": "local", "public_id": model, "local_id": model},
			"lifecycle": map[string]any{"observed": true, "current_state": "ready", "observed_at": time.Now().UTC()},
		}},
	})
}

func TestBenchmarkAPIConsentAndCancellation(t *testing.T) {
	fixture := newBenchmarkAPIFixture(t)
	assertBenchmarkUIAndInvalidRequests(t, fixture)
	jobID := startBenchmarkJob(t, fixture)
	assertBenchmarkJobIsExclusive(t, fixture, jobID)
	status := waitForCanceledBenchmark(t, fixture, jobID)
	assertBenchmarkReportAccess(t, fixture, status.RunID, jobID)
	assertBenchmarkConfigRestartRequired(t, fixture)
}

func TestBenchmarkCatalogDiscovery(t *testing.T) {
	fixture := newBenchmarkAPIFixture(t)
	response := fixture.request(http.MethodGet, "/benchmark/v1/catalog", "view", "", "https://proxy.test", "")
	if response.Code != http.StatusOK {
		t.Fatalf("catalog discovery = %d %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	for _, want := range []string{`"backend_id":"local"`, `"prefix":""`, `"public_id":"m"`, `"fetched_at":"20`} {
		if !strings.Contains(body, want) {
			t.Fatalf("catalog response missing %s: %s", want, body)
		}
	}
	if strings.Contains(body, "short") || strings.Contains(body, "aliases") || strings.Contains(body, "meta") {
		t.Fatalf("catalog response leaked metadata or aliases: %s", body)
	}
	if fixture.calls.Load() != 0 {
		t.Fatal("catalog discovery contacted the backend")
	}
	// An administrator session holding the view role is required; public
	// read-only mode does not whitelist the catalog route.
	if got := fixture.request(http.MethodGet, "/benchmark/v1/catalog", "", "", "", ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("public read-only catalog = %d", got.Code)
	}
	if got := fixture.request(http.MethodGet, "/benchmark/v1/catalog?x=1", "view", "", "https://proxy.test", ""); got.Code != http.StatusForbidden {
		t.Fatalf("query catalog = %d", got.Code)
	}
	if got := fixture.request(http.MethodGet, "/benchmark/v1/catalog", "view", "", "https://other.example", ""); got.Code != http.StatusForbidden {
		t.Fatalf("cross-origin catalog = %d", got.Code)
	}
	if fixture.calls.Load() != 0 {
		t.Fatal("rejected catalog requests contacted the backend")
	}
}

// TestBenchmarkLegacyBearerCannotAuthorize verifies the retired benchmark
// bearer credential no longer authorizes anything: a request carrying a
// well-formed Bearer token but no administrator session is rejected 401.
func TestBenchmarkLegacyBearerCannotAuthorize(t *testing.T) {
	fixture := newBenchmarkAPIFixture(t)
	request := httptest.NewRequest(http.MethodGet, "http://proxy.test/benchmark/v1/catalog", nil)
	request.Header.Set("Authorization", "Bearer "+strings.Repeat("b", 32))
	recorder := httptest.NewRecorder()
	fixture.reloader.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("legacy bearer authorized: %d %s", recorder.Code, recorder.Body.String())
	}
	if fixture.calls.Load() != 0 {
		t.Fatal("legacy bearer request contacted the backend")
	}
}

func TestBenchmarkCatalogUnavailableFailsClosed(t *testing.T) {
	reloader := &Reloader{logger: discardLogger()}
	request := httptest.NewRequest(http.MethodGet, "/benchmark/v1/catalog", nil)
	response := httptest.NewRecorder()
	reloader.serveBenchmarkCatalog(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable catalog = %d %s", response.Code, response.Body.String())
	}
}

func TestDecodeBenchmarkJobRequestWorkloadModes(t *testing.T) {
	decode := func(body string) (benchmark.RunOptions, error) {
		req := httptest.NewRequest(http.MethodPost, "/benchmark/v1/jobs", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		return decodeBenchmarkJobRequest(req, nil)
	}

	standard, err := decode(`{"backend":"local","model":"m","allow_interference":true}`)
	if err != nil {
		t.Fatalf("omitted mode rejected: %v", err)
	}
	if standard.WorkloadMode != benchmark.WorkloadStandard || standard.Retrieval != nil {
		t.Fatalf("omitted mode mapped to %+v", standard)
	}

	retrieval, err := decode(`{"backend":"local","model":"m","allow_interference":true,"workload_mode":"retrieval","prompt_target_tokens":8192,"needle_position":0.75,"corpus_style":"technical","seed":42}`)
	if err != nil {
		t.Fatalf("retrieval mode rejected: %v", err)
	}
	if retrieval.WorkloadMode != benchmark.WorkloadRetrieval || retrieval.Retrieval == nil ||
		retrieval.Retrieval.TargetTokens != 8192 || retrieval.Retrieval.Position != 0.75 ||
		retrieval.Retrieval.Corpus != "technical" || retrieval.Retrieval.Seed != 42 ||
		retrieval.Retrieval.MaxRequestBytes != benchmark.MaxRetrievalRequestBytes {
		t.Fatalf("retrieval mode mapped to %+v", retrieval)
	}

	for name, body := range map[string]string{
		"unknown mode":                      `{"backend":"local","model":"m","allow_interference":true,"workload_mode":"future"}`,
		"missing retrieval fields":          `{"backend":"local","model":"m","allow_interference":true,"workload_mode":"retrieval"}`,
		"retrieval fields in standard mode": `{"backend":"local","model":"m","allow_interference":true,"prompt_target_tokens":4096}`,
	} {
		if _, err := decode(body); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestBenchmarkJobNormalizesAliasModel(t *testing.T) {
	fixture := newBenchmarkAPIFixture(t)
	body := `{"backend":"local","model":"short","allow_interference":true,"time_budget_seconds":15}`
	response := fixture.request(http.MethodPost, "/benchmark/v1/jobs", "operate", "operate-csrf", "https://proxy.test", body)
	var job struct {
		ID string `json:"id"`
	}
	if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &job) != nil || !strings.HasPrefix(job.ID, "job-") {
		t.Fatalf("alias start = %d %s", response.Code, response.Body.String())
	}
	select {
	case <-fixture.started:
	case <-time.After(5 * time.Second):
		t.Fatal("alias job did not start inference")
	}
	if got := fixture.request(http.MethodPost, "/benchmark/v1/jobs/"+job.ID+"/cancel", "operate", "operate-csrf", "", ""); got.Code != http.StatusAccepted {
		t.Fatalf("alias cancel = %d %s", got.Code, got.Body.String())
	}
	waitForCanceledBenchmark(t, fixture, job.ID)
}

func TestBenchmarkJobRejectsUnknownModel(t *testing.T) {
	fixture := newBenchmarkAPIFixture(t)
	body := `{"backend":"local","model":"nope","allow_interference":true,"time_budget_seconds":15}`
	response := fixture.request(http.MethodPost, "/benchmark/v1/jobs", "operate", "operate-csrf", "https://proxy.test", body)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "model not found") {
		t.Fatalf("unknown model = %d %s", response.Code, response.Body.String())
	}
	select {
	case <-fixture.started:
		t.Fatal("unknown model started inference")
	default:
	}
	if fixture.calls.Load() != 0 {
		t.Fatal("unknown model request contacted the proxy")
	}
}

func assertBenchmarkUIAndInvalidRequests(t *testing.T, fixture *benchmarkAPIFixture) {
	t.Helper()
	page := fixture.request(http.MethodGet, "/benchmark/", "", "", "", "")
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Benchmark Lab") ||
		!strings.Contains(page.Header().Get("Content-Security-Policy"), "script-src 'self'") ||
		!strings.Contains(page.Body.String(), `data-public-read-only="true"`) {
		t.Fatalf("benchmark page = %d, CSP %q", page.Code, page.Header().Get("Content-Security-Policy"))
	}
	for _, asset := range []string{"/benchmark/app.js", "/benchmark/style.css"} {
		if got := fixture.request(http.MethodGet, asset, "", "", "", ""); got.Code != http.StatusOK {
			t.Fatalf("asset %s = %d", asset, got.Code)
		}
	}
	for _, invalid := range []struct {
		role, csrf, origin, body string
		status                   int
	}{
		{"", "", "", `{}`, http.StatusUnauthorized},
		{"view", "view-csrf", "", `{}`, http.StatusForbidden},
		{"operate", "", "", `{}`, http.StatusForbidden},
		{"operate", "wrong-csrf", "", `{}`, http.StatusForbidden},
		{"operate", "operate-csrf", "https://other.example", `{}`, http.StatusForbidden},
		{"operate", "operate-csrf", "", `{"backend":"local","model":"m"}`, http.StatusBadRequest},
		{"operate", "operate-csrf", "", `{"backend":"local","model":"m","allow_interference":true,"max_output_tokens":0}`, http.StatusBadRequest},
		{"operate", "operate-csrf", "", `{"backend":"local","model":"m","allow_interference":true,"repetitions":4}`, http.StatusBadRequest},
		{"operate", "operate-csrf", "", `{"backend":"local","model":"m","allow_interference":true,"allow_interference":false}`, http.StatusBadRequest},
		{"operate", "operate-csrf", "", `{"backend":"local","model":"m","allow_interference":true,"workload_mode":"unknown"}`, http.StatusBadRequest},
		{"operate", "operate-csrf", "", `{"backend":"local","model":"m","allow_interference":true,"workload_mode":"retrieval","prompt_target_tokens":1,"needle_position":0.5,"corpus_style":"repetitive","seed":1}`, http.StatusBadRequest},
		{"operate", "operate-csrf", "", `{"backend":"local","model":"m","allow_interference":true,"workload_mode":"retrieval","prompt_target_tokens":4096,"needle_position":0.5,"corpus_style":"unsupported","seed":1}`, http.StatusBadRequest},
	} {
		response := fixture.request(http.MethodPost, "/benchmark/v1/jobs", invalid.role, invalid.csrf, invalid.origin, invalid.body)
		if response.Code != invalid.status {
			t.Fatalf("invalid request status %d, want %d", response.Code, invalid.status)
		}
	}
	if fixture.calls.Load() != 0 {
		t.Fatal("invalid request contacted the proxy")
	}
}

func startBenchmarkJob(t *testing.T, fixture *benchmarkAPIFixture) string {
	t.Helper()
	body := `{"backend":"local","model":"m","allow_interference":true,"time_budget_seconds":15}`
	response := fixture.request(http.MethodPost, "/benchmark/v1/jobs", "operate", "operate-csrf", "https://proxy.test", body)
	var job struct {
		ID string `json:"id"`
	}
	if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &job) != nil || !strings.HasPrefix(job.ID, "job-") {
		t.Fatalf("start = %d %s", response.Code, response.Body.String())
	}
	select {
	case <-fixture.started:
	case <-time.After(5 * time.Second):
		t.Fatal("fake inference did not start")
	}
	return job.ID
}

func assertBenchmarkJobIsExclusive(t *testing.T, fixture *benchmarkAPIFixture, jobID string) {
	t.Helper()
	body := `{"backend":"local","model":"m","allow_interference":true,"time_budget_seconds":15}`
	if got := fixture.request(http.MethodPost, "/benchmark/v1/jobs", "operate", "operate-csrf", "", body); got.Code != http.StatusConflict {
		t.Fatalf("concurrent job = %d", got.Code)
	}
	if got := fixture.request(http.MethodPost, "/benchmark/v1/jobs/"+jobID+"/cancel", "operate", "operate-csrf", "", ""); got.Code != http.StatusAccepted {
		t.Fatalf("cancel = %d %s", got.Code, got.Body.String())
	}
}

func waitForCanceledBenchmark(t *testing.T, fixture *benchmarkAPIFixture, jobID string) struct {
	State string `json:"state"`
	RunID string `json:"run_id"`
} {
	t.Helper()
	var status struct {
		State string `json:"state"`
		RunID string `json:"run_id"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got := fixture.request(http.MethodGet, "/benchmark/v1/jobs/"+jobID, "view", "", "", "")
		if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &status) != nil {
			t.Fatalf("job status = %d %s", got.Code, got.Body.String())
		}
		if status.State == "canceled" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status.State != "canceled" || status.RunID == "" {
		t.Fatalf("canceled job = %+v", status)
	}
	return status
}

func assertBenchmarkReportAccess(t *testing.T, fixture *benchmarkAPIFixture, runID, jobID string) {
	t.Helper()
	got := fixture.request(http.MethodGet, "/benchmark/v1/runs", "view", "", "", "")
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), runID) {
		t.Fatalf("run listing = %d %s", got.Code, got.Body.String())
	}
	publicListing := fixture.request(http.MethodGet, "/benchmark/v1/runs", "", "", "", "")
	if publicListing.Code != http.StatusOK || !strings.Contains(publicListing.Body.String(), runID) {
		t.Fatalf("public read-only run listing = %d %s", publicListing.Code, publicListing.Body.String())
	}
	if got := fixture.request(http.MethodGet, "/benchmark/v1/runs", "", "", "https://other.example", ""); got.Code != http.StatusForbidden {
		t.Fatalf("public read-only cross-origin listing = %d", got.Code)
	}
	if got := fixture.request(http.MethodGet, "/benchmark/v1/runs/"+runID, "", "", "", ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("public read-only report details = %d", got.Code)
	}
	if got := fixture.request(http.MethodGet, "/benchmark/v1/jobs/"+jobID, "", "", "", ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("public read-only active-job status = %d", got.Code)
	}
	got = fixture.request(http.MethodGet, "/benchmark/v1/runs/"+runID, "view", "", "", "")
	if got.Code != http.StatusOK || strings.Contains(got.Body.String(), "TOOL_ROUND_TRIP_OK") {
		t.Fatalf("saved report = %d", got.Code)
	}
	compare := fmt.Sprintf(`{"baseline":%q,"candidate":%q}`, runID, runID)
	got = fixture.request(http.MethodPost, "/benchmark/v1/compare", "view", "view-csrf", "", compare)
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"coverage"`) {
		t.Fatalf("compare = %d %s", got.Code, got.Body.String())
	}
}

func assertBenchmarkConfigRestartRequired(t *testing.T, fixture *benchmarkAPIFixture) {
	t.Helper()
	changed := strings.Replace(fixture.configText, fixture.diagnostic, strings.Repeat("n", 32), 1)
	if err := os.WriteFile(fixture.path, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fixture.reloader.reload(); err == nil {
		t.Fatal("benchmark diagnostics credential change did not require restart")
	}
}

// TestBenchmarkCancelDoesNotReflectRequestPathSegment verifies that a hostile
// path segment in the cancel URL is never echoed into the response body. The
// strict request gate rejects the encoded segment with a fixed 403 message,
// and the valid cancel echoes only the server-generated job ID.
func TestBenchmarkCancelDoesNotReflectRequestPathSegment(t *testing.T) {
	fixture := newBenchmarkAPIFixture(t)
	jobID := startBenchmarkJob(t, fixture)
	// A hostile segment is rejected by the request gate with a fixed message
	// and never reflected in the response body.
	hostile := "<script>alert(1)</script>"
	got := fixture.request(http.MethodPost, "/benchmark/v1/jobs/"+hostile+"/cancel", "operate", "operate-csrf", "", "")
	if got.Code != http.StatusForbidden {
		t.Fatalf("hostile cancel = %d %s", got.Code, got.Body.String())
	}
	if strings.Contains(got.Body.String(), "<script>") {
		t.Fatalf("hostile path segment reflected in cancel response: %s", got.Body.String())
	}
	// The rejected response is text/plain, never HTML-parseable.
	if ct := got.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("hostile cancel content type = %q, want text/plain", ct)
	}
	// The valid cancel echoes the server-generated job ID.
	got = fixture.request(http.MethodPost, "/benchmark/v1/jobs/"+jobID+"/cancel", "operate", "operate-csrf", "", "")
	if got.Code != http.StatusAccepted {
		t.Fatalf("cancel = %d %s", got.Code, got.Body.String())
	}
	if ct := got.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("cancel content type = %q, want application/json", ct)
	}
	var response struct {
		JobID string `json:"job_id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(got.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.JobID != jobID || response.State != "cancel_requested" {
		t.Fatalf("cancel response = %+v, want job_id=%q state=cancel_requested", response, jobID)
	}
}

// TestBenchmarkDeniedRoleIsAudited verifies a benchmark role denial is
// recorded as an admin.authorization.denied audit event.
func TestBenchmarkDeniedRoleIsAudited(t *testing.T) {
	fixture := newBenchmarkAPIFixture(t)
	store := newTestAuditStore(t, "node-a")
	fixture.reloader.auditStore = store
	state := fixture.reloader.state.Load()
	state.peer = &config.PeerConfig{NodeID: "node-a"}
	// A view-role session posting a job requires operate; the denial is 403
	// and audited.
	got := fixture.request(http.MethodPost, "/benchmark/v1/jobs", "view", "view-csrf", "https://proxy.test",
		`{"backend":"local","model":"m","allow_interference":true,"time_budget_seconds":15}`)
	if got.Code != http.StatusForbidden {
		t.Fatalf("view-role job start = %d, want 403", got.Code)
	}
	denied := false
	events, err := store.ListRecent(50)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Action == "admin.authorization.denied" && event.Outcome == "denied" && event.VerifiedUserSubject == "viewer-1" {
			denied = true
		}
	}
	if !denied {
		t.Fatal("benchmark role denial not audited")
	}
}

func TestBenchmarkPublicReadOnlyDefaultsOff(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer server.Close()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := configPath(t)
	configText := fmt.Sprintf(`default_backend: local
backends: {local: {url: %q}}
diagnostics_api_key: %q
benchmark: {proxy_origin: %q, report_directory: %q}
management_ui:
  issuer_url: "https://identity.example"
  client_id: "catalog-client"
  client_secret: %q
  redirect_url: "https://catalog.example/admin/auth/callback"
  role_groups: {view: ["viewers"], operate: ["operators"]}
`, server.URL, strings.Repeat("d", 32), server.URL, directory, strings.Repeat("s", 32))
	if err := os.WriteFile(path, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	reloader, _, err := NewReloader(path, discardLogger(), nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reloader.Stop()
	request := httptest.NewRequest(http.MethodGet, "http://proxy.test/benchmark/v1/runs", nil)
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || calls.Load() != 0 {
		t.Fatalf("default no-auth listing = %d, backend calls=%d", response.Code, calls.Load())
	}
}
