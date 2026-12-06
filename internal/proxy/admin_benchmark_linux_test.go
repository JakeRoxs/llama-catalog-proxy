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
)

// adminBenchmarkFixture builds a reloader with both a benchmark runtime and
// an admin session store carrying operate/view roles, so the BFF guards and
// the server-side bearer injection can be exercised deterministically.
type adminBenchmarkFixture struct {
	reloader *Reloader
	token    string
	started  chan struct{}
	release  chan struct{}
	calls    *atomic.Int32
}

func newAdminBenchmarkFixture(t *testing.T) *adminBenchmarkFixture {
	t.Helper()
	fixture := &adminBenchmarkFixture{
		token:   strings.Repeat("b", 32),
		started: make(chan struct{}),
		release: make(chan struct{}),
		calls:   &atomic.Int32{},
	}
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fixture.calls.Add(1)
		switch req.URL.Path {
		case "/diagnostics/v1/models":
			serveBenchmarkModelObservation(t, w, req, strings.Repeat("d", 32), "m")
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": "m"}}})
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
		server.Close()
	})

	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := configPath(t)
	configText := fmt.Sprintf(`default_backend: local
backends: {local: {url: %q}}
diagnostics_api_key: %q
benchmark: {token: %q, proxy_origin: %q, report_directory: %q}
management_ui:
  issuer_url: "https://identity.example"
  client_id: "catalog-client"
  client_secret: %q
  redirect_url: "https://catalog.example/admin/auth/callback"
  role_groups: {view: ["viewers"], operate: ["operators"]}
`, server.URL, strings.Repeat("d", 32), fixture.token, server.URL, directory, strings.Repeat("s", 32))
	if err := os.WriteFile(path, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	reloader, _, err := NewReloader(path, discardLogger(), nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	fixture.reloader = reloader
	t.Cleanup(reloader.Stop)
	state := reloader.state.Load()
	handler, ok := state.handler.(*Handler)
	if !ok {
		t.Fatal("reloader state did not install a handler")
	}
	handler.catalog.RefreshBackendModels(t.Context(), []string{"local"}, time.Minute)
	if len(handler.catalog.BackendModels()) == 0 {
		t.Fatal("benchmark catalog warm-up returned no models")
	}
	fixture.calls.Store(0)
	now := time.Now()
	reloader.adminAuth.sessions["operate"] = adminSession{subject: "operator-1", roles: []string{"operate"},
		csrf: "operate-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	reloader.adminAuth.sessions["view"] = adminSession{subject: "viewer-1", roles: []string{"view"},
		csrf: "view-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	return fixture
}

func (f *adminBenchmarkFixture) sessionCookie(role string) *http.Cookie {
	return &http.Cookie{Name: adminSessionCookie, Value: role}
}

func (f *adminBenchmarkFixture) request(method, path, role, csrf, origin, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://proxy.test"+path, strings.NewReader(body))
	if role != "" {
		request.AddCookie(f.sessionCookie(role))
	}
	if csrf != "" {
		request.Header.Set(adminCSRFHeader, csrf)
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	f.reloader.ServeHTTP(recorder, request)
	return recorder
}

func (f *adminBenchmarkFixture) bearerRequest(method, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://proxy.test"+path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+f.token)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	f.reloader.ServeHTTP(recorder, request)
	return recorder
}

const adminBenchmarkStartBody = `{"backend":"local","model":"m","allow_interference":true,"time_budget_seconds":15}`

func TestAdminBenchmarkBFFRejectsUnauthenticatedAndNonOperate(t *testing.T) {
	fixture := newAdminBenchmarkFixture(t)
	if got := fixture.request(http.MethodPost, adminBenchmarkPath+"/jobs", "", "", "", adminBenchmarkStartBody); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated BFF request = %d, want 401", got.Code)
	}
	if got := fixture.request(http.MethodPost, adminBenchmarkPath+"/jobs", "view", "view-csrf", "", adminBenchmarkStartBody); got.Code != http.StatusForbidden {
		t.Fatalf("view-role BFF request = %d, want 403", got.Code)
	}
	if got := fixture.request(http.MethodPost, adminBenchmarkPath+"/jobs", "operate", "", "", adminBenchmarkStartBody); got.Code != http.StatusForbidden {
		t.Fatalf("CSRF-less operate request = %d, want 403", got.Code)
	}
	if got := fixture.request(http.MethodPost, adminBenchmarkPath+"/jobs", "operate", "wrong-csrf", "", adminBenchmarkStartBody); got.Code != http.StatusForbidden {
		t.Fatalf("forged-CSRF operate request = %d, want 403", got.Code)
	}
	if got := fixture.request(http.MethodPost, adminBenchmarkPath+"/jobs", "operate", "operate-csrf", "https://attacker.example", adminBenchmarkStartBody); got.Code != http.StatusForbidden {
		t.Fatalf("cross-origin operate request = %d, want 403", got.Code)
	}
	if got := fixture.request(http.MethodPost, adminBenchmarkPath+"/jobs?x=1", "operate", "operate-csrf", "", adminBenchmarkStartBody); got.Code != http.StatusBadRequest {
		t.Fatalf("query-string operate request = %d, want 400", got.Code)
	}
	if fixture.calls.Load() != 0 {
		t.Fatal("rejected BFF requests contacted the backend")
	}
}

func TestAdminBenchmarkBFFStartsAndCancelsJob(t *testing.T) {
	fixture := newAdminBenchmarkFixture(t)
	response := fixture.request(http.MethodPost, adminBenchmarkPath+"/jobs", "operate", "operate-csrf", "https://proxy.test", adminBenchmarkStartBody)
	var job struct {
		ID string `json:"id"`
	}
	if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &job) != nil || !strings.HasPrefix(job.ID, "job-") {
		t.Fatalf("BFF start = %d %s", response.Code, response.Body.String())
	}
	assertBenchmarkBearerNotVisible(t, fixture.token, response)
	select {
	case <-fixture.started:
	case <-time.After(5 * time.Second):
		t.Fatal("BFF-authorized job did not start inference")
	}
	cancel := fixture.request(http.MethodPost, adminBenchmarkPath+"/jobs/"+job.ID+"/cancel", "operate", "operate-csrf", "", "")
	if cancel.Code != http.StatusAccepted || !strings.Contains(cancel.Body.String(), "cancel_requested") {
		t.Fatalf("BFF cancel = %d %s", cancel.Code, cancel.Body.String())
	}
	assertBenchmarkBearerNotVisible(t, fixture.token, cancel)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got := fixture.bearerRequest(http.MethodGet, "/benchmark/v1/jobs/"+job.ID, "")
		var status struct {
			State string `json:"state"`
		}
		if got.Code == http.StatusOK && json.Unmarshal(got.Body.Bytes(), &status) == nil && status.State == "canceled" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("BFF-canceled job never reached canceled state")
}

func assertBenchmarkBearerNotVisible(t *testing.T, token string, response *httptest.ResponseRecorder) {
	t.Helper()
	if strings.Contains(response.Body.String(), token) {
		t.Fatalf("BFF response leaked the benchmark bearer: %s", response.Body.String())
	}
	for name, values := range response.Header() {
		for _, value := range values {
			if strings.Contains(value, token) {
				t.Fatalf("BFF response header %q leaked the benchmark bearer", name)
			}
		}
	}
}

func TestAdminBenchmarkBFFRejectsArbitraryForwarding(t *testing.T) {
	fixture := newAdminBenchmarkFixture(t)
	// The BFF exposes only the two fixed actions; every other subpath,
	// including report/catalog/token pass-throughs and method variants,
	// must 404 without contacting the benchmark handler.
	for _, testCase := range []struct{ method, path, body string }{
		{http.MethodPost, adminBenchmarkPath + "/v1/jobs", adminBenchmarkStartBody},
		{http.MethodPost, adminBenchmarkPath + "/catalog", ""},
		{http.MethodGet, adminBenchmarkPath + "/jobs/current", ""},
		{http.MethodGet, adminBenchmarkPath + "/jobs", ""},
		{http.MethodPost, adminBenchmarkPath + "/jobs/not-a-job-id/cancel", ""},
		{http.MethodPost, adminBenchmarkPath + "/jobs/job-" + strings.Repeat("0", 31) + "g/cancel", ""},
	} {
		got := fixture.request(testCase.method, testCase.path, "operate", "operate-csrf", "", testCase.body)
		if got.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d, want 404", testCase.method, testCase.path, got.Code)
		}
	}
	// A well-shaped but unknown job ID forwards and fails closed as a
	// conflict, never as a leak.
	unknown := "job-" + strings.Repeat("a", 32)
	got := fixture.request(http.MethodPost, adminBenchmarkPath+"/jobs/"+unknown+"/cancel", "operate", "operate-csrf", "", "")
	if got.Code != http.StatusConflict {
		t.Fatalf("unknown job cancel = %d, want 409", got.Code)
	}
	if fixture.calls.Load() != 0 {
		t.Fatal("rejected or unknown forwarding contacted the backend")
	}
}

func TestAdminBenchmarkBFFWithoutBenchmarkRuntimeIsNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	path := configPath(t)
	configText := fmt.Sprintf("default_backend: local\nbackends: {local: {url: %q}}\nmanagement_ui:\n  issuer_url: \"https://identity.example\"\n  client_id: \"catalog-client\"\n  client_secret: %q\n  redirect_url: \"https://catalog.example/admin/auth/callback\"\n  role_groups: {operate: [\"operators\"]}\n",
		server.URL, strings.Repeat("s", 32))
	if err := os.WriteFile(path, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	reloader, _, err := NewReloader(path, discardLogger(), nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reloader.Stop()
	reloader.adminAuth.sessions["operate"] = adminSession{subject: "operator-1", roles: []string{"operate"},
		csrf: "operate-csrf", lastSeen: time.Now(), expiresAt: time.Now().Add(time.Hour)}
	request := httptest.NewRequest(http.MethodPost, "http://proxy.test"+adminBenchmarkPath+"/jobs", strings.NewReader(adminBenchmarkStartBody))
	request.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "operate"})
	request.Header.Set(adminCSRFHeader, "operate-csrf")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("BFF without benchmark runtime = %d, want 404", response.Code)
	}
}
