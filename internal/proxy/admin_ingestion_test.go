package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/auditlog"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/ingestion"
)

const (
	adminTestRecordID   = "ingest-00000000000000000000000000000001"
	adminTestProposalID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// newAdminIngestionReloader builds a reloader wired for the admin management
// adapters: OIDC admin sessions, an optional audit store, peer state, and an
// ingestion runtime without a record store so records reads fail closed.
func newAdminIngestionReloader(t *testing.T, withAudit bool) (*Reloader, *auditlog.Store) {
	t.Helper()
	logger := discardLogger()
	auth, _ := setupAdminAuthAndSnapshot(t)
	var audit *auditlog.Store
	if withAudit {
		audit = newTestAuditStore(t, "node-a")
	}
	r := &Reloader{logger: logger, adminAuth: auth, auditStore: audit, managementSlots: make(chan struct{}, 1)}
	manager, err := ingestion.NewJobManager(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Stop() })
	ingestionConfig := config.IngestionConfig{Directory: t.TempDir(), RecordDirectory: t.TempDir(),
		MaxBytes: 1024, MaxDirectoryBytes: 1024, MinFreeBytes: 1}
	r.ingestion = &ingestionRuntime{config: ingestionConfig, mode: 0o600, duration: time.Minute, jobs: manager}
	r.state.Store(&reloaderState{
		peer: &config.PeerConfig{NodeID: "node-a", Peers: map[string]config.PeerGrant{}},
		management: &config.ManagementConfig{
			Ingestion: &ingestionConfig,
			Targets:   map[string]config.ManagementTarget{},
		},
	})
	return r, audit
}

func adminIngestionRequest(t *testing.T, r *Reloader, session, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "https://catalog.example"+path, reader)
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: session})
	req.Header.Set("Origin", "https://catalog.example")
	req.Header.Set(adminCSRFHeader, "operator-csrf")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	r.ServeHTTP(response, req)
	return response
}

func TestAdminIngestionRequiresRoleAndCSRF(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	auth := r.adminAuth
	now := time.Now()
	auth.sessions["viewer"] = adminSession{subject: "viewer", roles: []string{"view"}, csrf: "viewer-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	const path = adminManagementPath + "/ingestion/records"
	if response := adminIngestionRequest(t, r, "viewer", http.MethodGet, path, ""); response.Code != http.StatusForbidden {
		t.Fatalf("view-only ingestion status = %d %s", response.Code, response.Body.String())
	}
	// CSRF is required for non-GET mutations; a bodyless POST without the
	// token is rejected before the handler runs.
	req := httptest.NewRequest(http.MethodPost, "https://catalog.example"+path+"/"+adminTestRecordID+"/acknowledge", nil)
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "operator"})
	req.Header.Set("Origin", "https://catalog.example")
	response := httptest.NewRecorder()
	r.ServeHTTP(response, req)
	if response.Code != http.StatusForbidden {
		t.Fatalf("missing-CSRF ingestion status = %d %s", response.Code, response.Body.String())
	}
	// A properly authorized read reaches the records handler and fails closed
	// because the runtime has no record store.
	if response := adminIngestionRequest(t, r, "operator", http.MethodGet, path, ""); response.Code != http.StatusServiceUnavailable ||
		!strings.Contains(response.Body.String(), ingestionRecordsUnavailableMsg) {
		t.Fatalf("authorized ingestion read = %d %s", response.Code, response.Body.String())
	}
}

func TestAdminIngestionRejectsQueryAndRawPath(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	const path = adminManagementPath + "/ingestion/records"
	if response := adminIngestionRequest(t, r, "operator", http.MethodGet, path+"?limit=1", ""); response.Code != http.StatusBadRequest {
		t.Fatalf("query ingestion status = %d %s", response.Code, response.Body.String())
	}
	req := httptest.NewRequest(http.MethodGet, "https://catalog.example"+path+"?", nil)
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "operator"})
	req.Header.Set("Origin", "https://catalog.example")
	req.Header.Set(adminCSRFHeader, "operator-csrf")
	req.URL.ForceQuery = true
	response := httptest.NewRecorder()
	r.ServeHTTP(response, req)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("forced-query ingestion status = %d %s", response.Code, response.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "https://catalog.example"+path, nil)
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "operator"})
	req.Header.Set("Origin", "https://catalog.example")
	req.Header.Set(adminCSRFHeader, "operator-csrf")
	req.URL.RawPath = path
	response = httptest.NewRecorder()
	r.ServeHTTP(response, req)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("raw-path ingestion status = %d %s", response.Code, response.Body.String())
	}
}

func TestAdminIngestionUnknownRoutesAndMethods(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	cases := []struct{ method, path string }{
		{http.MethodGet, adminManagementPath + "/ingestion"},
		{http.MethodGet, adminManagementPath + "/ingestion/unknown"},
		{http.MethodGet, adminManagementPath + "/ingestion/jobs"},
		{http.MethodDelete, adminManagementPath + "/ingestion/records"},
		{http.MethodGet, adminManagementPath + "/ingestion/records/" + adminTestRecordID + "/extra"},
		{http.MethodGet, adminManagementPath + "/ingestion/jobs/" + adminTestRecordID + "/cancel"},
		{http.MethodPost, adminManagementPath + "/ingestion/jobs/" + adminTestRecordID + "/extra"},
		{http.MethodGet, adminManagementPath + "/ingestion/jobs/" + adminTestRecordID + "/"},
	}
	for _, testCase := range cases {
		if response := adminIngestionRequest(t, r, "operator", testCase.method, testCase.path, ""); response.Code != http.StatusNotFound {
			t.Fatalf("%s %s status = %d %s", testCase.method, testCase.path, response.Code, response.Body.String())
		}
	}
}

func TestAdminIngestionJobNotFound(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	cases := []struct{ method, path, body string }{
		{http.MethodGet, adminManagementPath + "/ingestion/jobs/current", ""},
		{http.MethodGet, adminManagementPath + "/ingestion/jobs/" + adminTestRecordID, ""},
		{http.MethodGet, adminManagementPath + "/ingestion/jobs/bad-id", ""},
		{http.MethodPost, adminManagementPath + "/ingestion/jobs/" + adminTestRecordID + "/cancel", ""},
	}
	for _, testCase := range cases {
		if response := adminIngestionRequest(t, r, "operator", testCase.method, testCase.path, testCase.body); response.Code != http.StatusNotFound {
			t.Fatalf("%s %s status = %d %s", testCase.method, testCase.path, response.Code, response.Body.String())
		}
	}
}

func TestAdminIngestionRecordsUnavailable(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	if response := adminIngestionRequest(t, r, "operator", http.MethodGet, adminManagementPath+"/ingestion/records", ""); response.Code != http.StatusServiceUnavailable ||
		!strings.Contains(response.Body.String(), ingestionRecordsUnavailableMsg) {
		t.Fatalf("records list = %d %s", response.Code, response.Body.String())
	}
	if response := adminIngestionRequest(t, r, "operator", http.MethodGet, adminManagementPath+"/ingestion/records/"+adminTestRecordID, ""); response.Code != http.StatusServiceUnavailable ||
		!strings.Contains(response.Body.String(), ingestionRecordsUnavailableMsg) {
		t.Fatalf("record read = %d %s", response.Code, response.Body.String())
	}
}

func TestAdminIngestionNotConfigured(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	r.ingestion = nil
	if response := adminIngestionRequest(t, r, "operator", http.MethodGet, adminManagementPath+"/ingestion/records", ""); response.Code != http.StatusNotFound {
		t.Fatalf("not-configured records status = %d", response.Code)
	}
	if response := adminIngestionRequest(t, r, "operator", http.MethodPost, adminManagementPath+"/ingestion/jobs",
		`{"source":{"filename":"model.gguf"},"existing_file":"adopt","allow_adoption":true,"acknowledge_unverified_source":true}`); response.Code != http.StatusNotFound {
		t.Fatalf("not-configured start status = %d", response.Code)
	}
}

func TestAdminIngestionPolicyValidation(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	const path = adminManagementPath + "/ingestion/jobs"
	cases := []struct{ body, message string }{
		{`{}`, "an explicit existing-file policy is required"},
		{`{"source":{"filename":"model.gguf"},"existing_file":"reject"}`, "download authorization and reject-existing policy are required"},
		{`{"source":{"filename":"model.gguf"},"existing_file":"replace","allow_download":true,"allow_replacement":true}`, "download, replacement, and exclusive-window authorization are required"},
		{`{"source":{"filename":"model.gguf"},"existing_file":"adopt"}`, "adoption and unverified-source acknowledgment are required"},
		{`{"source":{"url":"https://huggingface.co/o/r/resolve/main/x.gguf","filename":"x.gguf"},"existing_file":"adopt","allow_adoption":true,"acknowledge_unverified_source":true}`, "adoption and unverified-source acknowledgment are required"},
		{`{"source":{"filename":"notgguf.txt"},"existing_file":"reject","allow_download":true}`, "invalid or unsupported ingestion source"},
		{`{"source":{"filename":"model.gguf"},"existing_file":"adopt","allow_adoption":true,"acknowledge_unverified_source":true,"extra":1}`, "invalid JSON request"},
	}
	for _, testCase := range cases {
		response := adminIngestionRequest(t, r, "operator", http.MethodPost, path, testCase.body)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), testCase.message) {
			t.Fatalf("policy %s status = %d %s", testCase.body, response.Code, response.Body.String())
		}
	}
	if response := adminIngestionRequest(t, r, "operator", http.MethodPost, path, ""); response.Code != http.StatusBadRequest ||
		!strings.Contains(response.Body.String(), "invalid JSON request") {
		t.Fatalf("bodyless start status = %d %s", response.Code, response.Body.String())
	}
}

func TestAdminIngestionAuditUnavailable(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, false)
	response := adminIngestionRequest(t, r, "operator", http.MethodPost, adminManagementPath+"/ingestion/jobs",
		`{"source":{"filename":"model.gguf"},"existing_file":"adopt","allow_adoption":true,"acknowledge_unverified_source":true}`)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), auditStoreUnavailableMsg) {
		t.Fatalf("audit-unavailable start = %d %s", response.Code, response.Body.String())
	}
	response = adminIngestionRequest(t, r, "operator", http.MethodPost, adminManagementPath+"/ingestion/records/"+adminTestRecordID+"/acknowledge",
		`{"acknowledge_uncertain_outcome":true}`)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), auditStoreUnavailableMsg) {
		t.Fatalf("audit-unavailable acknowledge = %d %s", response.Code, response.Body.String())
	}
}

func TestAdminIngestionAcknowledgeValidation(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	const path = adminManagementPath + "/ingestion/records/" + adminTestRecordID + "/acknowledge"
	for _, body := range []string{"", `{}`, `{"acknowledge_uncertain_outcome":false}`, `{"acknowledge_uncertain_outcome":true,"extra":1}`} {
		response := adminIngestionRequest(t, r, "operator", http.MethodPost, path, body)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "explicit acknowledgment is required") {
			t.Fatalf("acknowledge %q status = %d %s", body, response.Code, response.Body.String())
		}
	}
	// With an audit store the acknowledged record reaches the record store,
	// which is unavailable in this runtime and fails closed.
	response := adminIngestionRequest(t, r, "operator", http.MethodPost, path, `{"acknowledge_uncertain_outcome":true}`)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), ingestionRecordsUnavailableMsg) {
		t.Fatalf("acknowledge unavailable store = %d %s", response.Code, response.Body.String())
	}
}

func TestAdminIngestionJobStartSuccess(t *testing.T) {
	r, audit := newAdminIngestionReloader(t, true)
	response := adminIngestionRequest(t, r, "operator", http.MethodPost, adminManagementPath+"/ingestion/jobs",
		`{"source":{"filename":"model.gguf"},"existing_file":"adopt","allow_adoption":true,"acknowledge_unverified_source":true}`)
	if response.Code != http.StatusAccepted {
		t.Fatalf("job start = %d %s", response.Code, response.Body.String())
	}
	var job ingestion.JobStatus
	if err := json.Unmarshal(response.Body.Bytes(), &job); err != nil || !adminIngestionJobID.MatchString(job.ID) || job.State != "running" {
		t.Fatalf("job start body = %s %v", response.Body.String(), err)
	}
	events, err := audit.ListRecent(20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Action == "ingestion.job.start" && event.Outcome == "succeeded" && event.PrincipalType == "oidc" &&
			event.VerifiedUserSubject == "operator" {
			found = true
		}
	}
	if !found {
		t.Fatalf("job start audit event missing: %+v", events)
	}
}

func TestAdminIngestionJobStartErrorMapping(t *testing.T) {
	logger := discardLogger()
	cases := []struct {
		err    error
		status int
		body   string
	}{
		{ingestion.ErrJobActive, http.StatusConflict, "ingestion job already active"},
		{ingestion.ErrRecordReview, http.StatusConflict, "ingestion records require review or retention cleanup"},
		{ingestion.ErrRecordStoreFull, http.StatusConflict, "ingestion records require review or retention cleanup"},
		{ingestion.ErrJobStopped, http.StatusServiceUnavailable, "ingestion service stopped"},
		{ingestion.ErrRecordStore, http.StatusServiceUnavailable, ingestionRecordsUnavailableMsg},
		{ingestion.ErrStageInvalid, http.StatusBadRequest, "invalid ingestion request"},
		{errors.New("boom"), http.StatusInternalServerError, "ingestion job could not start"},
		{errIngestionJobStateUnavailable, http.StatusServiceUnavailable, ingestionManagementConfigChangedOrServiceStoppedMsg},
		{errIngestionJobDirectoryUnavailable, http.StatusServiceUnavailable, "ingestion directory unavailable or unsafe"},
	}
	for _, testCase := range cases {
		response := httptest.NewRecorder()
		writeIngestionJobStartError(response, logger, testCase.err)
		if response.Code != testCase.status || !strings.Contains(response.Body.String(), testCase.body) {
			t.Fatalf("start error %v status = %d %s", testCase.err, response.Code, response.Body.String())
		}
	}
}

func TestAdminCreationDispatch(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	const base = adminManagementPath + "/creation"
	cases := []struct {
		method, path, body string
		status             int
		message            string
	}{
		{http.MethodPost, base + "/proposals/" + strings.Repeat("b", 32) + "/unknown", "", http.StatusNotFound, ""},
		{http.MethodPost, base + "/proposals/bad-id/verify", "", http.StatusNotFound, ""},
		{http.MethodGet, base + "/proposals/" + adminTestProposalID + "/verify", "", http.StatusNotFound, ""},
		{http.MethodPost, base + "/proposals/" + adminTestProposalID + "/verify", `{"x":1}`, http.StatusBadRequest, "verification does not accept a request body"},
		{http.MethodPost, base + "/backups/" + strings.Repeat("b", 32) + "/unknown", "", http.StatusNotFound, ""},
		{http.MethodPost, base + "/backups/bad-id/rollback", "", http.StatusNotFound, ""},
		{http.MethodPost, base + "/proposals/" + adminTestProposalID + "/apply", `{"acknowledge_review":true}`, http.StatusBadRequest, "review, disruption, and exclusive-window acknowledgements are required"},
	}
	for _, testCase := range cases {
		response := adminIngestionRequest(t, r, "operator", testCase.method, testCase.path, testCase.body)
		if response.Code != testCase.status || (testCase.message != "" && !strings.Contains(response.Body.String(), testCase.message)) {
			t.Fatalf("%s %s status = %d %s", testCase.method, testCase.path, response.Code, response.Body.String())
		}
	}
	// Verify without a body fails closed on the unconfigured proposal store.
	adminAssertVerifyUnavailable(t, r)
	// Apply with all acknowledgements but no proposal store fails closed with
	// the mutation response shape.
	adminAssertApplyUnavailable(t, r)
}

// adminAssertVerifyUnavailable requires the bodyless verify to fail closed
// with the unconfigured proposal store message.
func adminAssertVerifyUnavailable(t *testing.T, r *Reloader) {
	t.Helper()
	response := adminIngestionRequest(t, r, "operator", http.MethodPost,
		adminManagementPath+"/creation/proposals/"+adminTestProposalID+"/verify", "")
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "proposal store unavailable") {
		t.Fatalf("verify unconfigured store = %d %s", response.Code, response.Body.String())
	}
}

// adminAssertApplyUnavailable requires the fully acknowledged apply to fail
// closed with the not-written mutation response shape.
func adminAssertApplyUnavailable(t *testing.T, r *Reloader) {
	t.Helper()
	response := adminIngestionRequest(t, r, "operator", http.MethodPost,
		adminManagementPath+"/creation/proposals/"+adminTestProposalID+"/apply",
		`{"acknowledge_review":true,"acknowledge_disruption":true,"acknowledge_exclusive_window":true}`)
	var outcome mutationResponse
	if response.Code != http.StatusServiceUnavailable || json.Unmarshal(response.Body.Bytes(), &outcome) != nil ||
		outcome.Status != "not_written" || outcome.Error != "unavailable" || outcome.Observed != "unknown" || outcome.Effective != "unknown" {
		t.Fatalf("apply unconfigured store = %d %s", response.Code, response.Body.String())
	}
}

func TestAdminCreationBusyAndMethodGuards(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	r.managementSlots <- struct{}{}
	response := adminIngestionRequest(t, r, "operator", http.MethodPost, adminManagementPath+"/creation/proposal",
		`{"target_id":"local","model_id":"m","artifact_record_id":"`+adminTestRecordID+`"}`)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "management service busy") {
		t.Fatalf("busy proposal = %d %s", response.Code, response.Body.String())
	}
	<-r.managementSlots
	response = adminIngestionRequest(t, r, "operator", http.MethodGet, adminManagementPath+"/creation/preview", "")
	if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("preview method guard = %d allow=%q", response.Code, response.Header().Get("Allow"))
	}
	response = adminIngestionRequest(t, r, "operator", http.MethodPost, adminManagementPath+"/creation/preview?x=1",
		`{"target_id":"local"}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("preview query guard = %d %s", response.Code, response.Body.String())
	}
}

// TestAdminCreationMutationBusyGuard requires the shared mutation request
// contract to fail closed with the busy 503 on the admin apply surface when
// the management slot is held, before any body is read or audited.
func TestAdminCreationMutationBusyGuard(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	r.managementSlots <- struct{}{}
	response := adminIngestionRequest(t, r, "operator", http.MethodPost,
		adminManagementPath+"/creation/proposals/"+adminTestProposalID+"/apply",
		`{"acknowledge_review":true,"acknowledge_disruption":true,"acknowledge_exclusive_window":true}`)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), managementBusyMsg) {
		t.Fatalf("busy apply = %d %s", response.Code, response.Body.String())
	}
	<-r.managementSlots
}

// adminHTTPOriginRequest issues an admin creation preview with an explicit
// Origin header and cookie name, exercising the origin/CSRF gates in both
// the default HTTPS-only mode and the allow_http_origin opt-in.
func adminHTTPOriginRequest(t *testing.T, r *Reloader, cookieName, origin, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://catalog.example"+adminManagementPath+"/creation/preview", strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: cookieName, Value: "operator"})
	req.Header.Set("Origin", origin)
	req.Header.Set(adminCSRFHeader, "operator-csrf")
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	r.ServeHTTP(response, req)
	return response
}

func TestAdminHTTPOriginCreationGuard(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	const body = `{"target_id":"local","model_id":"m","artifact_record_id":"` + adminTestRecordID + `"}`
	// Default mode: a plaintext same-origin request is rejected by the CSRF
	// gate before the adapter runs.
	if response := adminHTTPOriginRequest(t, r, adminSessionCookie, "http://catalog.example", body); response.Code != http.StatusForbidden {
		t.Fatalf("default-mode http origin = %d %s", response.Code, response.Body.String())
	}
	r.adminAuth.config.AllowHTTPOrigin = true
	// Opt-in mode: the plaintext same-origin request passes both gates and
	// reaches the preview handler, which fails closed on the unknown target.
	if response := adminHTTPOriginRequest(t, r, adminSessionCookieHTTP, "http://catalog.example", body); response.Code != http.StatusNotFound {
		t.Fatalf("opt-in http origin = %d %s", response.Code, response.Body.String())
	}
	// Cross-origin and malformed origins remain rejected with the opt-in.
	if response := adminHTTPOriginRequest(t, r, adminSessionCookieHTTP, "http://attacker.example", body); response.Code != http.StatusForbidden {
		t.Fatalf("opt-in cross-origin = %d %s", response.Code, response.Body.String())
	}
	if response := adminHTTPOriginRequest(t, r, adminSessionCookieHTTP, "http://catalog.example/path", body); response.Code != http.StatusForbidden {
		t.Fatalf("opt-in malformed origin = %d %s", response.Code, response.Body.String())
	}
	// The HTTPS same-origin path is unaffected by the opt-in: same-origin
	// HTTPS requests still pass through the CSRF gate and reach the handler.
	req := httptest.NewRequest(http.MethodPost, "https://catalog.example"+adminManagementPath+"/creation/preview", strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: adminSessionCookieHTTP, Value: "operator"})
	req.Header.Set("Origin", "https://catalog.example")
	req.Header.Set(adminCSRFHeader, "operator-csrf")
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	r.ServeHTTP(response, req)
	if response.Code != http.StatusNotFound {
		t.Fatalf("https origin with opt-in = %d %s", response.Code, response.Body.String())
	}
}

func TestAdminCreationPreviewAndProposalValidation(t *testing.T) {
	r, _ := newAdminIngestionReloader(t, true)
	response := adminIngestionRequest(t, r, "operator", http.MethodPost, adminManagementPath+"/creation/preview",
		`{"target_id":"missing","model_id":"m","artifact_record_id":"`+adminTestRecordID+`"}`)
	if response.Code != http.StatusNotFound {
		t.Fatalf("preview missing target = %d %s", response.Code, response.Body.String())
	}
	response = adminIngestionRequest(t, r, "operator", http.MethodPost, adminManagementPath+"/creation/proposal",
		`{"target_id":"local","model_id":"m","artifact_record_id":"`+adminTestRecordID+`"}`)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "invalid request or review revisions") {
		t.Fatalf("proposal missing revisions = %d %s", response.Code, response.Body.String())
	}
}
