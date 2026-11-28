package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/correlation"
)

var activityFixtureTime = time.Now().UTC()

func writeTempConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func diagnosticsConfig(t *testing.T, serverURL string, diagnostics string, requestHistory bool) string {
	t.Helper()
	return fmt.Sprintf(`
listen: 127.0.0.1:0
default_backend: test
backends:
  test:
    url: %s
    diagnostics: %s
    api_key: sentinel-key
    headers:
      X-Custom: sentinel-header
request_history: %v
`, serverURL, diagnostics, requestHistory)
}

func validCapabilityBodies() map[string]string {
	return map[string]string{
		"/api/version":          `{"version":"v1.2.3","commit":"abcdef1234","build_date":"2026-11-11T00:00:00Z"}`,
		"/v1/models":            `{"data":[]}`,
		"/running":              `{"running":[]}`,
		"/api/metrics/activity": `{"data":[],"page":1,"total":0}`,
		"/api/metrics/stats":    `{"total_requests":0,"total_input_tokens":0,"total_output_tokens":0}`,
		"/api/performance":      `{"enabled":true,"sys_stats":[],"gpu_stats":[]}`,
		"/api/hardware":         `{"schema_version":1,"accelerators":[]}`,
	}
}

func activitySchema() string {
	entry := map[string]any{
		"id":               42,
		"timestamp":        activityFixtureTime.Format(time.RFC3339),
		"resp_status_code": 200,
		"model":            "SHORT_MODEL_SECRET",
		"task":             "SHORT_TASK_SECRET",
		"route":            "SHORT_ROUTE_SECRET",
		"peer_id":          "SHORT_PEER_SECRET",
		"req_path":         "/SHORT_PATH_SECRET",
		"error_msg":        "SHORT_ERROR_SECRET",
		"metadata":         map[string]string{"SHORT_KEY_SECRET": "SHORT_VALUE_SECRET"},
		"tokens":           map[string]any{"input_tokens": -1, "output_tokens": 0},
	}
	page := map[string]any{
		"data":        []any{entry},
		"page":        1,
		"limit":       100,
		"total":       1,
		"total_pages": 1,
	}
	b, err := json.Marshal(page)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func newTestServer(t *testing.T, prefix, apiKey, customHeader, activityBody, modelsBody, runningBody string) (*httptest.Server, map[string]int) {
	t.Helper()
	seen := make(map[string]int)
	var mu sync.Mutex
	bodies := validCapabilityBodies()
	if modelsBody != "" {
		bodies["/v1/models"] = modelsBody
	}
	if runningBody != "" {
		bodies["/running"] = runningBody
	}
	bodies["/api/metrics/activity"] = activityBody
	fixture := testServerFixture{apiKey: apiKey, customHeader: customHeader, prefix: prefix, seen: seen, mu: &mu, bodies: bodies}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveTestRequest(t, fixture, w, r)
	}))
	return server, seen
}

type testServerFixture struct {
	apiKey       string
	customHeader string
	prefix       string
	seen         map[string]int
	mu           *sync.Mutex
	bodies       map[string]string
}

// serveTestRequest handles a single request to the test fixture server. It
// enforces GET-only, the Authorization/X-Api-Key/X-Custom headers, the
// optional /proxy prefix, the safe path whitelist, and activity query
// bounds, then records the path in seen and serves the capability body.
func serveTestRequest(t *testing.T, fixture testServerFixture, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	path, ok := validateTestFixtureRequest(t, fixture, w, r, false)
	if !ok {
		return
	}
	if _, ok := fixture.bodies[path]; !ok {
		t.Errorf("unsafe/unexpected path %s", r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if path == "/api/metrics/activity" {
		query := r.URL.RawQuery
		if query != "limit=1" && query != "limit=100&page=1" {
			t.Errorf("activity query is not bounded: %s", query)
		}
	} else if r.URL.RawQuery != "" {
		t.Errorf("unexpected query on %s: %s", r.URL.Path, r.URL.RawQuery)
	}
	fixture.mu.Lock()
	fixture.seen[path]++
	fixture.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, fixture.bodies[path])
}

func validateTestFixtureRequest(t *testing.T, fixture testServerFixture, w http.ResponseWriter, r *http.Request, rejectInvalidHeaders bool) (string, bool) {
	t.Helper()
	if r.Method != http.MethodGet {
		t.Errorf("unexpected method %s on %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return "", false
	}
	validHeaders := true
	if r.Header.Get("Authorization") != "Bearer "+fixture.apiKey {
		t.Errorf("authorization not applied on %s", r.URL.Path)
		validHeaders = false
	}
	if r.Header.Get("X-Api-Key") != fixture.apiKey {
		t.Errorf("x-api-key not applied on %s", r.URL.Path)
		validHeaders = false
	}
	if fixture.customHeader != "" && r.Header.Get("X-Custom") != fixture.customHeader {
		t.Errorf("custom header not applied on %s", r.URL.Path)
		validHeaders = false
	}
	if rejectInvalidHeaders && !validHeaders {
		w.WriteHeader(http.StatusBadRequest)
		return "", false
	}
	path := r.URL.Path
	if fixture.prefix != "" {
		if !strings.HasPrefix(path, fixture.prefix) {
			t.Errorf("prefix not preserved on %s", r.URL.Path)
			if rejectInvalidHeaders {
				w.WriteHeader(http.StatusBadRequest)
				return "", false
			}
		}
		path = strings.TrimPrefix(path, fixture.prefix)
	}
	return path, true
}

func parseReport(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	var report map[string]any
	if err := json.Unmarshal(buf.Bytes(), &report); err != nil {
		t.Fatalf("failed to parse report: %v", err)
	}
	return report
}

// toStruct round-trips a JSON-decoded report value into a concrete struct so
// assertions can use typed fields without reflecting over map[string]any.
func toStruct[T any](t *testing.T, v any) T {
	var out T
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal report value: %v", err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal report value into %T: %v", out, err)
	}
	return out
}

func asFloat64(v any) float64 {
	switch vv := v.(type) {
	case float64:
		return vv
	case int:
		return float64(vv)
	case int64:
		return float64(vv)
	default:
		return 0
	}
}

type errorWriter struct{}

func (w *errorWriter) Write(p []byte) (int, error) {
	return 0, errors.New("write error")
}

func (w *errorWriter) Header() http.Header        { return http.Header{} }
func (w *errorWriter) WriteHeader(statusCode int) {}

func TestRunDiagnosticsOmitsBackendActivityWhenRequestHistoryFalse(t *testing.T) {
	server, seen := newTestServer(t, "/proxy", "sentinel-key", "sentinel-header", activitySchema(), "", "")
	defer server.Close()

	path := writeTempConfig(t, diagnosticsConfig(t, server.URL+"/proxy", "llama_swap", false))
	var buf bytes.Buffer
	ctx := context.Background()
	if err := runDiagnostics(ctx, path, &buf); err != nil {
		t.Fatalf("runDiagnostics error: %v", err)
	}
	report := parseReport(t, &buf)
	assertNoBackendActivityReport(t, report)
	assertCapabilitiesProbedOnce(t, seen)
	assertNoFixtureSecrets(t, buf.String(), server.URL, true)
}

func assertNoBackendActivityReport(t *testing.T, report map[string]any) {
	t.Helper()
	if _, ok := report["backend_activity"]; ok {
		t.Fatal("backend_activity should be omitted when request_history is false")
	}
	backends, ok := report["backends"].([]any)
	if !ok || len(backends) != 1 {
		t.Fatalf("expected 1 backend snapshot, got %v", backends)
	}
}

func assertCapabilitiesProbedOnce(t *testing.T, seen map[string]int) {
	t.Helper()
	if seen["/api/metrics/activity"] != 1 {
		t.Fatalf("activity path probed %d times, want 1 (capabilities only)", seen["/api/metrics/activity"])
	}
	for _, op := range []string{"/api/version", "/v1/models", "/api/metrics/stats", "/api/performance", "/api/hardware"} {
		if seen[op] != 1 {
			t.Fatalf("capability op %s probed %d times, want 1", op, seen[op])
		}
	}
}

func assertNoFixtureSecrets(t *testing.T, output, serverURL string, includeActivity bool) {
	t.Helper()
	secrets := []string{serverURL, "sentinel-key", "sentinel-header"}
	if includeActivity {
		secrets = append(secrets, "SHORT_MODEL_SECRET", "SHORT_TASK_SECRET", "SHORT_ROUTE_SECRET", "SHORT_PEER_SECRET", "SHORT_PATH_SECRET", "SHORT_ERROR_SECRET", "SHORT_KEY_SECRET", "SHORT_VALUE_SECRET")
	}
	for _, secret := range secrets {
		if strings.Contains(output, secret) {
			t.Fatalf("secret leaked in output: %q", secret)
		}
	}
}

func TestRunDiagnosticsRequestHistoryDisabledBackendNoHTTP(t *testing.T) {
	server, seen := newTestServer(t, "/proxy", "sentinel-key", "sentinel-header", activitySchema(), "", "")
	defer server.Close()

	path := writeTempConfig(t, diagnosticsConfig(t, server.URL+"/proxy", "", true))
	var buf bytes.Buffer
	ctx := context.Background()
	if err := runDiagnostics(ctx, path, &buf); err != nil {
		t.Fatalf("runDiagnostics error: %v", err)
	}
	report := parseReport(t, &buf)
	backendActivity, ok := report["backend_activity"].(map[string]any)
	if !ok {
		t.Fatal("backend_activity should be present when request_history is true")
	}
	backendStates, ok := backendActivity["backend_states"].(map[string]any)
	if !ok {
		t.Fatal("backend_states should be a map")
	}
	testState, ok := backendStates["test"].(map[string]any)
	if !ok {
		t.Fatal("backend_states.test should be a map")
	}
	if testState["state"] != "disabled" {
		t.Fatalf("disabled backend state = %v, want disabled", testState["state"])
	}
	if len(seen) != 0 {
		t.Fatalf("backend was probed %d times, want 0", len(seen))
	}
	assertNoFixtureSecrets(t, buf.String(), server.URL, false)
}

// assertLlamaSwapRecord verifies the normalized LlamaSwap activity record:
// backend_id, epoch, activity_id, timestamp, model_id (unknown without an
// allowlist), status, request_id_mapping, upstream_generation, epoch_scope,
// and the absence of raw activity fields that must not be copied.
func assertLlamaSwapRecord(t *testing.T, record map[string]any) {
	t.Helper()
	if record["backend_id"] != "test" {
		t.Fatalf("backend_id = %v, want test", record["backend_id"])
	}
	if asFloat64(record["epoch"]) != 1 {
		t.Fatalf("epoch = %v, want 1", record["epoch"])
	}
	if record["activity_id"] != "42" {
		t.Fatalf("activity_id = %v, want 42", record["activity_id"])
	}
	if record["timestamp"] != activityFixtureTime.Format(time.RFC3339) {
		t.Fatalf("timestamp = %v, want %s", record["timestamp"], activityFixtureTime.Format(time.RFC3339))
	}
	if record["model_id"] != "unknown" {
		t.Fatalf("model_id = %v, want unknown (no allowlist)", record["model_id"])
	}
	if record["status"] != "http_success" {
		t.Fatalf("status = %v, want http_success (not generation completion)", record["status"])
	}
	if record["request_id_mapping"] != "unsupported" {
		t.Fatalf("request_id_mapping = %v, want unsupported", record["request_id_mapping"])
	}
	if record["upstream_generation"] != "unknown" {
		t.Fatalf("upstream_generation = %v, want unknown", record["upstream_generation"])
	}
	if record["epoch_scope"] != "collector" {
		t.Fatalf("epoch_scope = %v, want collector", record["epoch_scope"])
	}
	for _, field := range []string{"task", "route", "peer_id", "req_path", "error_msg", "metadata", "tokens"} {
		if _, ok := record[field]; ok {
			t.Fatalf("raw field %q should not be copied", field)
		}
	}
}

// assertLlamaSwapBackendActivityState verifies the aggregate backend activity
// state: max_records is a number, backend_states.test reports collected with
// reason ok, http_status 200, one row, complete coverage, record_count 1,
// and epoch 1.
func assertLlamaSwapBackendActivityState(t *testing.T, backendActivity map[string]any) {
	t.Helper()
	_, ok := backendActivity["max_records"].(float64)
	if !ok {
		t.Fatal("max_records should be a number (no any sentinel)")
	}
	states, ok := backendActivity["backend_states"].(map[string]any)
	if !ok {
		t.Fatal("backend_states should be a map")
	}
	testState, ok := states["test"].(map[string]any)
	if !ok {
		t.Fatal("backend_states.test should be a map")
	}
	if testState["state"] != "collected" || testState["reason"] != "ok" || asFloat64(testState["http_status"]) != 200 || asFloat64(testState["rows"]) != 1 || testState["coverage"] != "complete" {
		t.Fatalf("backend state wrong: %#v", testState)
	}
	if asFloat64(backendActivity["record_count"]) != 1 {
		t.Fatalf("record_count = %v, want 1", backendActivity["record_count"])
	}
	if asFloat64(backendActivity["epoch"]) != 1 {
		t.Fatalf("epoch = %v, want 1", backendActivity["epoch"])
	}
}

func TestRunDiagnosticsRequestHistoryLlamaSwap(t *testing.T) {
	server, seen := newTestServer(t, "/proxy", "sentinel-key", "sentinel-header", activitySchema(), "", "")
	defer server.Close()

	path := writeTempConfig(t, diagnosticsConfig(t, server.URL+"/proxy", "llama_swap", true))
	var buf bytes.Buffer
	ctx := context.Background()
	if err := runDiagnostics(ctx, path, &buf); err != nil {
		t.Fatalf("runDiagnostics error: %v", err)
	}
	report := parseReport(t, &buf)
	backendActivity, ok := report["backend_activity"].(map[string]any)
	if !ok {
		t.Fatal("backend_activity should be present when request_history is true")
	}
	records, ok := backendActivity["records"].([]any)
	if !ok || len(records) != 1 {
		t.Fatalf("expected exactly one normalized record, got %v", records)
	}
	record := records[0].(map[string]any)
	assertLlamaSwapRecord(t, record)
	assertLlamaSwapBackendActivityState(t, backendActivity)
	// No secrets from the LlamaSwap activity record leaked.
	assertNoFixtureSecrets(t, buf.String(), server.URL, true)
	if seen["/api/metrics/activity"] != 2 {
		t.Fatalf("activity path probed %d times, want 2 (capabilities + collector)", seen["/api/metrics/activity"])
	}
}

func TestRunDiagnosticsCancellationReturnsErrorNoIncompleteJSON(t *testing.T) {
	server, _ := newTestServer(t, "/proxy", "sentinel-key", "sentinel-header", activitySchema(), "", "")
	defer server.Close()

	path := writeTempConfig(t, diagnosticsConfig(t, server.URL+"/proxy", "llama_swap", false))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var buf bytes.Buffer
	err := runDiagnostics(ctx, path, &buf)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if buf.Len() != 0 {
		t.Fatal("incomplete JSON written on cancellation")
	}
}

func TestRunDiagnosticsWriterError(t *testing.T) {
	server, _ := newTestServer(t, "/proxy", "sentinel-key", "sentinel-header", activitySchema(), "", "")
	defer server.Close()

	path := writeTempConfig(t, diagnosticsConfig(t, server.URL+"/proxy", "llama_swap", false))
	ctx := context.Background()
	if err := runDiagnostics(ctx, path, &errorWriter{}); err == nil {
		t.Fatal("expected write error")
	}
}

// TestRunDiagnosticsRequestHistoryLinksLifecycle verifies that, within the
// request-history branch, alias collection (GET /v1/models) and lifecycle
// collection (GET /running) share the activity collector epoch, that the
// resolved identity links to the current lifecycle snapshot, and that raw
// aliases, model IDs, commands, URLs, and secrets are never emitted.
// mustMarshal marshals v and fatals the test on error.
func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// linksLifecycleFixtures builds the models/running/activity fixture bodies
// for the links-lifecycle test: canon model declaring alias shortalias, a
// ready /running row carrying raw secrets, and two activity rows (shortalias
// resolves to canon; nosuchmodel is absent).
func linksLifecycleFixtures(t *testing.T) (modelsBody, runningBody, activityBody string) {
	t.Helper()
	modelsBody = mustMarshal(t, map[string]any{
		"data": []any{
			map[string]any{
				"id": "canon",
				"meta": map[string]any{
					"llamaswap": map[string]any{
						"type":    "model",
						"modelID": "canon",
						"aliases": []string{"shortalias"},
					},
				},
			},
			map[string]any{
				"id": "shortalias",
				"meta": map[string]any{
					"llamaswap": map[string]any{
						"type":    "alias",
						"modelID": "canon",
					},
				},
			},
		},
	})
	runningBody = mustMarshal(t, map[string]any{
		"running": []any{
			map[string]any{
				"model":       "canon",
				"state":       "ready",
				"cmd":         "SHORT_CMD_SECRET",
				"proxy":       "SHORT_PROXY_SECRET",
				"ttl":         1,
				"name":        "SHORT_NAME_SECRET",
				"description": "SHORT_DESC_SECRET",
			},
		},
	})
	activityBody = mustMarshal(t, map[string]any{
		"data": []any{
			map[string]any{
				"id":               42,
				"timestamp":        activityFixtureTime.Format(time.RFC3339),
				"resp_status_code": 200,
				"model":            "shortalias",
				"task":             "chat",
				"route":            "local",
				"peer_id":          "",
				"req_path":         "/",
				"error_msg":        "",
				"metadata":         map[string]any{},
				"tokens":           map[string]any{"input_tokens": 0, "output_tokens": 0},
			},
			map[string]any{
				"id":               43,
				"timestamp":        activityFixtureTime.Format(time.RFC3339),
				"resp_status_code": 200,
				"model":            "nosuchmodel",
				"task":             "chat",
				"route":            "local",
				"peer_id":          "",
				"req_path":         "/",
				"error_msg":        "",
				"metadata":         map[string]any{},
				"tokens":           map[string]any{"input_tokens": 0, "output_tokens": 0},
			},
		},
		"page":        1,
		"limit":       100,
		"total":       2,
		"total_pages": 1,
	})
	return modelsBody, runningBody, activityBody
}

// assertAliasEdges verifies backend_aliases: exactly 2 edges (canon self +
// shortalias->canon), with the shortalias edge catalog_resolved to canon.
func assertAliasEdges(t *testing.T, report map[string]any, canonRef, shortaliasRef string) {
	t.Helper()
	backendAliases := toStruct[correlation.AliasReport](t, report["backend_aliases"])
	if len(backendAliases.Edges) != 2 {
		t.Fatalf("expected 2 alias edges (canon self + shortalias->canon), got %d", len(backendAliases.Edges))
	}
	var aliasEdge *correlation.AliasEdge
	for i := range backendAliases.Edges {
		if backendAliases.Edges[i].Ref == shortaliasRef {
			aliasEdge = &backendAliases.Edges[i]
		}
	}
	if aliasEdge == nil {
		t.Fatal("expected alias edge for shortalias")
	}
	if aliasEdge.State != "catalog_resolved" || aliasEdge.CanonicalRef != canonRef {
		t.Fatalf("alias edge wrong: %#v", aliasEdge)
	}
}

// assertActivityIdentities verifies activity_model_identity: 2 identities,
// shortalias resolves to canon (catalog_resolved), nosuchmodel unknown.
func assertActivityIdentities(t *testing.T, report map[string]any, canonRef, shortaliasRef string) {
	t.Helper()
	identities := toStruct[[]correlation.ActivityModelIdentity](t, report["activity_model_identity"])
	if len(identities) != 2 {
		t.Fatalf("expected 2 identities, got %d", len(identities))
	}
	resolved := identities[0]
	if resolved.State != "catalog_resolved" {
		t.Fatalf("resolved identity state = %q, want catalog_resolved", resolved.State)
	}
	if resolved.CanonicalRef != canonRef {
		t.Fatalf("resolved identity canonical_ref = %q, want %q", resolved.CanonicalRef, canonRef)
	}
	if resolved.ReportedModelRef != shortaliasRef {
		t.Fatalf("resolved identity reported_model_ref = %q, want %q", resolved.ReportedModelRef, shortaliasRef)
	}
	if resolved.Source != "catalog_metadata" {
		t.Fatalf("source = %q", resolved.Source)
	}
	absent := identities[1]
	if absent.State != "unknown" || absent.CanonicalRef != "" {
		t.Fatalf("absent identity should be unknown: %#v", absent)
	}
}

// assertLifecycleReport verifies backend_lifecycle: 1 model, ready state,
// canon ref, nil ReadySince.
func assertLifecycleReport(t *testing.T, report map[string]any, canonRef string) {
	t.Helper()
	lifecycleReport := toStruct[correlation.LifecycleReport](t, report["backend_lifecycle"])
	if len(lifecycleReport.Models) != 1 {
		t.Fatalf("expected 1 lifecycle model, got %d", len(lifecycleReport.Models))
	}
	lm := lifecycleReport.Models[0]
	if lm.State != "ready" {
		t.Fatalf("lifecycle state = %q, want ready", lm.State)
	}
	if lm.ModelRef != canonRef {
		t.Fatalf("lifecycle model_ref = %q, want %q", lm.ModelRef, canonRef)
	}
	if lm.ReadySince != nil {
		t.Fatal("ReadySince should be nil (/running does not expose it)")
	}
}

// assertActivityLifecycleObservations verifies activity_lifecycle: 2
// observations; the shortalias observation links to the ready canon with the
// expected flags, and the absent-model observation is unknown/unobserved.
func assertActivityLifecycleObservations(t *testing.T, report map[string]any, canonRef, shortaliasRef string) {
	t.Helper()
	observations := toStruct[[]correlation.ActivityLifecycleObservation](t, report["activity_lifecycle"])
	if len(observations) != 2 {
		t.Fatalf("expected 2 observations, got %d", len(observations))
	}
	o := observations[0]
	// Opaque canonical ref agrees between identity and lifecycle.
	if o.CanonicalRef != canonRef {
		t.Fatalf("observation canonical_ref = %q, want %q", o.CanonicalRef, canonRef)
	}
	if o.ReportedModelRef != shortaliasRef {
		t.Fatalf("observation reported_model_ref = %q, want %q", o.ReportedModelRef, shortaliasRef)
	}
	// CurrentState is the observed lifecycle enum.
	if o.CurrentState != "ready" {
		t.Fatalf("current_state = %q, want ready", o.CurrentState)
	}
	if !o.Observed {
		t.Fatal("observed should be true")
	}
	if o.ObservedAt == nil {
		t.Fatal("observed_at should point to the lifecycle row")
	}
	// StateAtActivity is unknown despite CurrentState ready.
	if o.StateAtActivity != "unknown" {
		t.Fatalf("state_at_activity = %q, want unknown", o.StateAtActivity)
	}
	if o.Kind != "current_metadata_only" {
		t.Fatalf("kind = %q", o.Kind)
	}
	if o.ClockAlignmentUnverified != true {
		t.Fatalf("clock_alignment_unverified = %v", o.ClockAlignmentUnverified)
	}
	if o.UpstreamGeneration != "unknown" {
		t.Fatalf("upstream_generation = %q", o.UpstreamGeneration)
	}
	if o.RequestIDMapping != "unsupported" {
		t.Fatalf("request_id_mapping = %q", o.RequestIDMapping)
	}
	if o.ExecutionAttribution != "unverified" {
		t.Fatalf("execution_attribution = %q", o.ExecutionAttribution)
	}
	// Second observation (absent model) is unknown and unobserved.
	o2 := observations[1]
	if o2.CurrentState != "unknown" || o2.Observed || o2.ObservedAt != nil {
		t.Fatalf("absent observation should be unknown and unobserved: %#v", o2)
	}
}

// assertNoLlamaSwapSecretsOrRawIDs verifies the diagnostics output leaks no
// secrets and no raw model IDs/commands.
func assertNoLlamaSwapSecretsOrRawIDs(t *testing.T, serverURL, output string, canonRef, shortaliasRef string) {
	t.Helper()
	for _, secret := range []string{
		serverURL, "sentinel-key", "sentinel-header",
		"SHORT_CMD_SECRET", "SHORT_PROXY_SECRET", "SHORT_NAME_SECRET", "SHORT_DESC_SECRET",
	} {
		if strings.Contains(output, secret) {
			t.Fatalf("secret leaked in output: %q", secret)
		}
	}
	for _, raw := range []string{"canon", "shortalias", "nosuchmodel"} {
		if strings.Contains(output, `"`+raw+`"`) {
			t.Fatalf("raw model ID %q leaked as a value in output", raw)
		}
	}
	if strings.Contains(canonRef, "canon") || strings.Contains(shortaliasRef, "shortalias") {
		t.Fatal("opaque ref must not leak raw model ID")
	}
}

// assertProbedPaths verifies all expected GET-only base paths were probed.
func assertProbedPaths(t *testing.T, seen map[string]int) {
	t.Helper()
	for _, op := range []string{"/v1/models", "/running", "/api/metrics/activity", "/api/version", "/api/metrics/stats", "/api/performance", "/api/hardware"} {
		if _, ok := seen[op]; !ok {
			t.Fatalf("expected path %s to be probed", op)
		}
	}
}

func TestRunDiagnosticsRequestHistoryLinksLifecycle(t *testing.T) {
	modelsBody, runningBody, activityBody := linksLifecycleFixtures(t)

	server, seen := newTestServer(t, "/proxy", "sentinel-key", "sentinel-header", activityBody, modelsBody, runningBody)
	defer server.Close()

	path := writeTempConfig(t, diagnosticsConfig(t, server.URL+"/proxy", "llama_swap", true))
	var buf bytes.Buffer
	ctx := context.Background()
	if err := runDiagnostics(ctx, path, &buf); err != nil {
		t.Fatalf("runDiagnostics error: %v", err)
	}
	report := parseReport(t, &buf)

	canonRef, _ := correlation.ModelReference("test", "canon")
	shortaliasRef, _ := correlation.ModelReference("test", "shortalias")

	assertAliasEdges(t, report, canonRef, shortaliasRef)
	assertActivityIdentities(t, report, canonRef, shortaliasRef)
	assertLifecycleReport(t, report, canonRef)
	assertActivityLifecycleObservations(t, report, canonRef, shortaliasRef)

	assertNoLlamaSwapSecretsOrRawIDs(t, server.URL, buf.String(), canonRef, shortaliasRef)
	assertProbedPaths(t, seen)
}

// TestRunDiagnosticsRequestHistoryLifecycleEventsOnlyWhenFlagTrue verifies
// that backend_lifecycle_events is present only when request_history is true,
// and that no /api/events or /api/events/logs requests are made.
func TestRunDiagnosticsRequestHistoryLifecycleEventsOnlyWhenFlagTrue(t *testing.T) {
	server, seen := newTestServer(t, "/proxy", "sentinel-key", "sentinel-header", activitySchema(), "", "")
	defer server.Close()

	// request_history: false -> backend_lifecycle_events absent
	path := writeTempConfig(t, diagnosticsConfig(t, server.URL+"/proxy", "llama_swap", false))
	var buf bytes.Buffer
	ctx := context.Background()
	if err := runDiagnostics(ctx, path, &buf); err != nil {
		t.Fatalf("runDiagnostics error: %v", err)
	}
	report := parseReport(t, &buf)
	if _, ok := report["backend_lifecycle_events"]; ok {
		t.Fatal("backend_lifecycle_events should be absent when request_history is false")
	}
	if _, ok := report["activity_lifecycle_events"]; ok {
		t.Fatal("activity_lifecycle_events should be absent when request_history is false")
	}

	// request_history: true -> backend_lifecycle_events present
	path = writeTempConfig(t, diagnosticsConfig(t, server.URL+"/proxy", "llama_swap", true))
	buf.Reset()
	if err := runDiagnostics(ctx, path, &buf); err != nil {
		t.Fatalf("runDiagnostics error: %v", err)
	}
	report = parseReport(t, &buf)
	support, ok := report["backend_lifecycle_events"].(map[string]any)
	if !ok {
		t.Fatal("backend_lifecycle_events should be a map when request_history is true")
	}
	assertLifecycleEventSupport(t, support)
	// No /api/events or /api/events/logs requests even if server advertises SSE.
	for _, op := range []string{"/api/events", "/api/events/logs"} {
		if _, ok := seen[op]; ok {
			t.Fatalf("unexpected path %s was probed", op)
		}
	}
	// No secrets leaked.
	output := buf.String()
	for _, secret := range []string{server.URL, "sentinel-key", "sentinel-header"} {
		if strings.Contains(output, secret) {
			t.Fatalf("secret leaked in output: %q", secret)
		}
	}
}

// assertLifecycleEventSupport verifies the backend_lifecycle_events support
// report for an unsupported adapter contract: capability-sourced, collector
// epoch scoped, unsupported state with the transition payload not exposed
// reason, unavailability fields present, no collection performed, and an
// unknown (nil) observed transitions list.
func assertLifecycleEventSupport(t *testing.T, support map[string]any) {
	t.Helper()
	if support["source"] != "adapter_capability" {
		t.Fatalf("source = %v, want adapter_capability", support["source"])
	}
	if support["epoch_scope"] != "collector" {
		t.Fatalf("epoch_scope = %v, want collector", support["epoch_scope"])
	}
	backendStatuses, ok := support["backend_statuses"].(map[string]any)
	if !ok {
		t.Fatal("backend_statuses should be a map")
	}
	testStatus, ok := backendStatuses["test"].(map[string]any)
	if !ok {
		t.Fatal("backend_statuses.test should be a map")
	}
	if testStatus["state"] != "unsupported" {
		t.Fatalf("state = %v, want unsupported", testStatus["state"])
	}
	if testStatus["reason"] != "transition_payload_not_exposed" {
		t.Fatalf("reason = %v, want transition_payload_not_exposed", testStatus["reason"])
	}
	// Explicit unavailability fields must be present.
	for _, field := range []string{"source_time_unavailable", "source_event_id_unavailable", "replay_unsupported"} {
		if _, ok := support[field]; !ok {
			t.Fatalf("support field %q should be present", field)
		}
	}
	if support["collection_performed"] != false {
		t.Fatal("unsupported transition source must not claim collection")
	}
	// ObservedTransitions is an empty array.
	if _, ok := support["observed_transitions"]; !ok {
		t.Fatal("observed_transitions should be present")
	}
	if support["observed_transitions"] != nil {
		t.Fatal("uncollected transitions should be unknown, not an observed empty list")
	}
}

// TestRunDiagnosticsRequestHistoryActivityLifecycleEvents verifies that,
// within the request-history branch, activity_lifecycle_events is populated
// after identity resolution. With an unsupported adapter contract (no
// transition events), associations correctly report no_matching_event for
// resolved identities and identity_unresolved for unresolved identities.
// We do not pretend 0 events were collected.
func TestRunDiagnosticsRequestHistoryActivityLifecycleEvents(t *testing.T) {
	modelsBody, runningBody, activityBody := linksLifecycleFixtures(t)

	server, _ := newTestServer(t, "/proxy", "sentinel-key", "sentinel-header", string(activityBody), string(modelsBody), string(runningBody))
	defer server.Close()

	path := writeTempConfig(t, diagnosticsConfig(t, server.URL+"/proxy", "llama_swap", true))
	var buf bytes.Buffer
	ctx := context.Background()
	if err := runDiagnostics(ctx, path, &buf); err != nil {
		t.Fatalf("runDiagnostics error: %v", err)
	}
	report := parseReport(t, &buf)

	// activity_lifecycle_events is present after identity resolution.
	events, ok := report["activity_lifecycle_events"].([]any)
	if !ok || len(events) != 2 {
		t.Fatalf("expected 2 activity lifecycle events, got %v", events)
	}

	// First event: shortalias resolves to canon (catalog_resolved), but no
	// transition events are available -> no_matching_event.
	e0 := events[0].(map[string]any)
	if e0["kind"] != "unavailable" {
		t.Fatalf("kind = %v, want unavailable", e0["kind"])
	}
	if e0["reason"] != "no_matching_event" {
		t.Fatalf("reason = %v, want no_matching_event", e0["reason"])
	}
	if asFloat64(e0["observed_event_count"]) != 0 {
		t.Fatalf("observed_event_count = %v, want 0", e0["observed_event_count"])
	}
	if asFloat64(e0["matched_event_count"]) != 0 {
		t.Fatalf("matched_event_count = %v, want 0", e0["matched_event_count"])
	}

	// Second event: nosuchmodel is unknown -> identity_unresolved.
	e1 := events[1].(map[string]any)
	if e1["kind"] != "unavailable" {
		t.Fatalf("kind = %v, want unavailable", e1["kind"])
	}
	if e1["reason"] != "identity_unresolved" {
		t.Fatalf("reason = %v, want identity_unresolved", e1["reason"])
	}
	if asFloat64(e1["observed_event_count"]) != 0 {
		t.Fatalf("observed_event_count = %v, want 0", e1["observed_event_count"])
	}

	assertNoFixtureSecrets(t, buf.String(), server.URL, false)
	assertRawModelIDsAbsent(t, buf.String())
}

func assertRawModelIDsAbsent(t *testing.T, output string) {
	t.Helper()
	for _, raw := range []string{"canon", "shortalias", "nosuchmodel"} {
		if strings.Contains(output, `"`+raw+`"`) {
			t.Fatalf("raw model ID %q leaked as a value in output", raw)
		}
	}
}

// serveSSEFixtureRequest handles a single diagnostics request against an
// SSE-advertising fixture. It enforces GET-only, Authorization/X-Api-Key/
// X-Custom headers, the /proxy prefix, serves the GET-only capability bodies,
// counts and fails on /api/events and /api/events/logs probes, and rejects
// any other path. Counter updates are guarded by mu.
func serveSSEFixtureRequest(t *testing.T, eventsCount, logsCount *int, mu *sync.Mutex, bodies map[string]string, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	fixture := testServerFixture{apiKey: "sentinel-key", customHeader: "sentinel-header", prefix: "/proxy", bodies: bodies}
	path, ok := validateTestFixtureRequest(t, fixture, w, r, true)
	if !ok {
		return
	}
	if _, ok := bodies[path]; ok {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, bodies[path])
		return
	}
	if path == "/api/events" {
		mu.Lock()
		(*eventsCount)++
		mu.Unlock()
		t.Errorf("unexpected /api/events request")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data:{\"type\":\"modelStatus\",\"data\":\"[...]\"}\n\n")
		return
	}
	if path == "/api/events/logs" {
		mu.Lock()
		(*logsCount)++
		mu.Unlock()
		t.Errorf("unexpected /api/events/logs request")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data:{\"type\":\"modelStatus\",\"data\":\"[...]\"}\n\n")
		return
	}
	t.Errorf("unsafe/unexpected path %s", r.URL.Path)
	w.WriteHeader(http.StatusBadRequest)
}

// TestRunDiagnosticsSSEFixtureNeverRead verifies that no /api/events or
// /api/events/logs request is made even when the server advertises SSE with
// secrets. The SSE fixture handler counts requests and fails the test if
// called.
func TestRunDiagnosticsSSEFixtureNeverRead(t *testing.T) {
	var eventsCount, logsCount int
	var mu sync.Mutex
	bodies := validCapabilityBodies()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveSSEFixtureRequest(t, &eventsCount, &logsCount, &mu, bodies, w, r)
	}))
	defer server.Close()

	path := writeTempConfig(t, diagnosticsConfig(t, server.URL+"/proxy", "llama_swap", true))
	var buf bytes.Buffer
	ctx := context.Background()
	if err := runDiagnostics(ctx, path, &buf); err != nil {
		t.Fatalf("runDiagnostics error: %v", err)
	}
	if eventsCount != 0 {
		t.Fatalf("/api/events handler called %d times, want 0", eventsCount)
	}
	if logsCount != 0 {
		t.Fatalf("/api/events/logs handler called %d times, want 0", logsCount)
	}
	report := parseReport(t, &buf)
	if _, ok := report["backend_lifecycle_events"]; !ok {
		t.Fatal("backend_lifecycle_events should be present when request_history is true")
	}
	// No secrets from the SSE fixture leaked.
	output := buf.String()
	for _, secret := range []string{server.URL, "sentinel-key", "sentinel-header", "modelStatus"} {
		if strings.Contains(output, secret) {
			t.Fatalf("secret leaked in output: %q", secret)
		}
	}
}

func TestParseLogLevel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input string
		want  slog.Level
	}{
		{"DEBUG", slog.LevelDebug},
		{"WARN", slog.LevelWarn},
		{"ERROR", slog.LevelError},
		{"INFO", slog.LevelInfo},
		{"", slog.LevelInfo},
		{"  debug  ", slog.LevelDebug},
		{"Debug", slog.LevelDebug},
		{"warn", slog.LevelWarn},
		{"error", slog.LevelError},
	}
	for _, tt := range tests {
		if got := parseLogLevel(tt.input); got != tt.want {
			t.Errorf("parseLogLevel(%q) = %v, want %v", tt.input, got, tt.want)
		}
	}
}

func TestRunSpecialSubcommand(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	// Not handled: no args
	if handled, exitCode := runSpecialSubcommand(nil, &stdout, &stderr); handled || exitCode != 0 {
		t.Errorf("no args: handled=%v exitCode=%d, want handled=false exitCode=0", handled, exitCode)
	}

	// Not handled: unknown command
	stdout.Reset()
	stderr.Reset()
	if handled, exitCode := runSpecialSubcommand([]string{"unknown"}, &stdout, &stderr); handled || exitCode != 0 {
		t.Errorf("unknown command: handled=%v exitCode=%d, want handled=false exitCode=0", handled, exitCode)
	}

	// Peer: no subcommand -> usage error
	stdout.Reset()
	stderr.Reset()
	if handled, exitCode := runSpecialSubcommand([]string{"peer"}, &stdout, &stderr); !handled || exitCode != 1 {
		t.Errorf("peer no subcommand: handled=%v exitCode=%d, want handled=true exitCode=1", handled, exitCode)
	}

	// ComfyUI lease: no release -> usage error
	stdout.Reset()
	stderr.Reset()
	if handled, exitCode := runSpecialSubcommand([]string{"comfyui-lease"}, &stdout, &stderr); !handled || exitCode != 1 {
		t.Errorf("comfyui-lease no release: handled=%v exitCode=%d, want handled=true exitCode=1", handled, exitCode)
	}

	// Peer invite with no action -> usage error
	stdout.Reset()
	stderr.Reset()
	if handled, exitCode := runSpecialSubcommand([]string{"peer", "invite"}, &stdout, &stderr); !handled || exitCode != 1 {
		t.Errorf("peer invite no action: handled=%v exitCode=%d, want handled=true exitCode=1", handled, exitCode)
	}
}

func TestRunPreflight(t *testing.T) {
	t.Parallel()

	t.Run("version", testRunPreflightVersion)
	t.Run("healthcheck_success", testRunPreflightHealthcheckSuccess)
	t.Run("healthcheck_failure", testRunPreflightHealthcheckFailure)
	t.Run("healthcheck_connection_error", testRunPreflightHealthcheckConnectionError)
	t.Run("check_config_valid", testRunPreflightCheckConfigValid)
	t.Run("check_config_invalid", testRunPreflightCheckConfigInvalid)
	t.Run("diagnostics", testRunPreflightDiagnostics)
	t.Run("no_flags", testRunPreflightNoFlags)
}

func testRunPreflightVersion(t *testing.T) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if handled, exitCode := runPreflight(mainOptions{showVersion: true}, &stdout, &stderr); !handled || exitCode != 0 {
		t.Errorf("version: handled=%v exitCode=%d, want handled=true exitCode=0", handled, exitCode)
	}
	if stdout.String() != "llama-catalog-proxy dev (commit unknown, built unknown)\n" {
		t.Errorf("version output = %q, want version line", stdout.String())
	}
}

func testRunPreflightHealthcheckSuccess(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	if handled, exitCode := runPreflight(mainOptions{healthcheckURL: server.URL}, &stdout, &stderr); !handled || exitCode != 0 {
		t.Errorf("healthcheck success: handled=%v exitCode=%d, want handled=true exitCode=0", handled, exitCode)
	}
}

func testRunPreflightHealthcheckFailure(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	if handled, exitCode := runPreflight(mainOptions{healthcheckURL: server.URL}, &stdout, &stderr); !handled || exitCode != 1 {
		t.Errorf("healthcheck failure: handled=%v exitCode=%d, want handled=true exitCode=1", handled, exitCode)
	}
}

func testRunPreflightHealthcheckConnectionError(t *testing.T) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if handled, exitCode := runPreflight(mainOptions{healthcheckURL: "http://127.0.0.1:0"}, &stdout, &stderr); !handled || exitCode != 1 {
		t.Errorf("healthcheck connection error: handled=%v exitCode=%d, want handled=true exitCode=1", handled, exitCode)
	}
}

func testRunPreflightCheckConfigValid(t *testing.T) {
	t.Helper()
	path := writeTempConfig(t, `
listen: 127.0.0.1:0
default_backend: test
backends:
  test:
    url: http://127.0.0.1:0
`)

	var stdout, stderr bytes.Buffer
	if handled, exitCode := runPreflight(mainOptions{checkConfig: true, configPath: path}, &stdout, &stderr); !handled || exitCode != 0 {
		t.Errorf("check config valid: handled=%v exitCode=%d, want handled=true exitCode=0", handled, exitCode)
	}
}

func testRunPreflightCheckConfigInvalid(t *testing.T) {
	t.Helper()
	badPath := writeTempConfig(t, "not: valid: yaml: [")

	var stdout, stderr bytes.Buffer
	if handled, exitCode := runPreflight(mainOptions{checkConfig: true, configPath: badPath}, &stdout, &stderr); !handled || exitCode != 1 {
		t.Errorf("check config invalid: handled=%v exitCode=%d, want handled=true exitCode=1", handled, exitCode)
	}
}

func testRunPreflightDiagnostics(t *testing.T) {
	t.Helper()
	testServer, _ := newTestServer(t, "/proxy", "sentinel-key", "sentinel-header", activitySchema(), "", "")
	defer testServer.Close()

	path := writeTempConfig(t, diagnosticsConfig(t, testServer.URL+"/proxy", "llama_swap", false))

	var stdout, stderr bytes.Buffer
	if handled, exitCode := runPreflight(mainOptions{showDiagnostics: true, configPath: path}, &stdout, &stderr); !handled || exitCode != 0 {
		t.Errorf("diagnostics: handled=%v exitCode=%d, want handled=true exitCode=0", handled, exitCode)
	}
}

func testRunPreflightNoFlags(t *testing.T) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if handled, exitCode := runPreflight(mainOptions{}, &stdout, &stderr); handled || exitCode != 0 {
		t.Errorf("no flags: handled=%v exitCode=%d, want handled=false exitCode=0", handled, exitCode)
	}
}

func TestRunHealthcheck(t *testing.T) {
	t.Parallel()

	// Success
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	if err := runHealthcheck(server.URL); err != nil {
		t.Errorf("healthcheck success: unexpected error: %v", err)
	}

	// Failure (non-2xx)
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server2.Close()
	if err := runHealthcheck(server2.URL); err == nil {
		t.Errorf("healthcheck failure: expected error, got nil")
	}

	// Connection error
	if err := runHealthcheck("http://127.0.0.1:0"); err == nil {
		t.Errorf("healthcheck connection error: expected error, got nil")
	}
}

func TestRunDiagnosticsConfigLoadFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var buf bytes.Buffer
	missingPath := filepath.Join(t.TempDir(), "missing-config.yaml")
	if err := runDiagnostics(ctx, missingPath, &buf); err == nil {
		t.Errorf("runDiagnostics with missing config: expected error, got nil")
	}
	if buf.Len() != 0 {
		t.Errorf("incomplete JSON written on config load failure")
	}
}

func TestRunDiagnosticsUnsupportedAdapter(t *testing.T) {
	t.Parallel()
	path := writeTempConfig(t, `
listen: 127.0.0.1:0
default_backend: test
backends:
  test:
    url: http://127.0.0.1:0
    diagnostics: invalid
`)
	ctx := context.Background()
	var buf bytes.Buffer
	if err := runDiagnostics(ctx, path, &buf); err == nil {
		t.Errorf("runDiagnostics with unsupported adapter: expected error, got nil")
	}
}

func TestRunMainDispatch(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	// Peer branch: runPeerCommand([""]) returns usage error -> exitCode 1
	if code := runMain(mainOptions{}, []string{"peer"}, &stdout, &stderr); code != 1 {
		t.Errorf("runMain peer: exitCode=%d, want 1", code)
	}

	// ComfyUI lease branch: runComfyUILeaseCommand([""]) returns usage error -> exitCode 1
	stdout.Reset()
	stderr.Reset()
	if code := runMain(mainOptions{}, []string{"comfyui-lease"}, &stdout, &stderr); code != 1 {
		t.Errorf("runMain comfyui-lease: exitCode=%d, want 1", code)
	}

	// Version flag: runPreflight prints version -> exitCode 0
	stdout.Reset()
	stderr.Reset()
	if code := runMain(mainOptions{showVersion: true}, nil, &stdout, &stderr); code != 0 {
		t.Errorf("runMain version: exitCode=%d, want 0", code)
	}
	if stdout.String() != "llama-catalog-proxy dev (commit unknown, built unknown)\n" {
		t.Errorf("runMain version output = %q, want version line", stdout.String())
	}

	// No flags/args: falls through to initializeRuntime which fails -> exitCode 1
	stdout.Reset()
	stderr.Reset()
	if code := runMain(mainOptions{}, nil, &stdout, &stderr); code != 1 {
		t.Errorf("runMain no flags: exitCode=%d, want 1 (initializeRuntime fails)", code)
	}
}
