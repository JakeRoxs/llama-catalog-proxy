//go:build linux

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

	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

type ownerReviewFixture struct {
	r          *Reloader
	state      *reloaderState
	proposal   modelconfig.DelegatedProposal
	operations string
	operation  string
	backup     string
}

// newOwnerReviewFixture builds an OIDC-admin reloader over an orphan delegated
// review with the supplied lifetime. Cleanup tests pass a 1-nanosecond lifetime
// so the review is already expired; operation tests pass a valid lifetime so
// ReserveDelegatedOperation accepts it. No management backup token is ever
// attached to a request; the token exists only so tests can prove it is never
// sent or exposed.
func newOwnerReviewFixture(t *testing.T, lifetime time.Duration) ownerReviewFixture {
	t.Helper()
	proposals, operations, backups := t.TempDir(), t.TempDir(), t.TempDir()
	for _, directory := range []string{proposals, operations, backups} {
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	target := t.TempDir()
	source := []byte("secret: confidential\nmodels: {model: {cmd: 'llama-server -m /private/model.gguf -c 1024'}}\n")
	if err := os.WriteFile(filepath.Join(target, "config.yaml"), source, 0o600); err != nil {
		t.Fatal(err)
	}
	size := int32(1024)
	settings := modelconfig.CommandSettings{ContextSize: &size}
	preview, err := modelconfig.PreviewTarget(target, "config.yaml", "swap", "model", settings)
	if err != nil {
		t.Fatal(err)
	}
	local, err := modelconfig.NewProposal(target, "config.yaml", preview, settings)
	if err != nil {
		t.Fatal(err)
	}
	owner := modelconfig.DelegatedOwner{NodeID: "owner", ProxyInstanceID: strings.Repeat("a", 32), ConfigGeneration: 1}
	proposal, err := modelconfig.NewDelegatedProposal(owner, "requester", "backend", local, lifetime)
	if err != nil {
		t.Fatal(err)
	}
	if err := modelconfig.SaveDelegatedProposal(proposals, proposal); err != nil {
		t.Fatal(err)
	}
	audit := newTestAuditStore(t, "owner")
	reloader, auth := newAdminOperatorAuth(t, audit)
	auth.sessions["view-session"] = adminSession{subject: "viewer", roles: []string{"view"}, csrf: "view-csrf", lastSeen: time.Now(), expiresAt: time.Now().Add(time.Hour)}
	backup := strings.Repeat("b", 32)
	state := &reloaderState{
		peer: &config.PeerConfig{NodeID: "owner"},
		management: &config.ManagementConfig{
			DelegatedStore: &config.DelegatedStoreConfig{ProposalDirectory: proposals, OperationDirectory: operations},
			BackupStore:    &config.BackupStoreConfig{Directory: backups, Token: backup, MaxBackups: 1},
			Targets:        map[string]config.ManagementTarget{"swap": {Directory: target, Filename: "config.yaml"}},
		},
	}
	reloader.state.Store(state)
	reloader.peerNodeID = "owner"
	reloader.auditStore = audit
	return ownerReviewFixture{r: reloader, state: state, proposal: proposal, operations: operations,
		operation: strings.Repeat("e", 32), backup: backup}
}

func (f ownerReviewFixture) reserve(t *testing.T) {
	t.Helper()
	if _, reserved, err := modelconfig.ReserveDelegatedOperation(f.operations, f.proposal, f.operation, time.Now()); err != nil || !reserved {
		t.Fatalf("reserve = %v, %v", reserved, err)
	}
}

// send posts an admin request through the reloader. Only the session cookie
// authenticates; no Authorization header is ever set.
func (f ownerReviewFixture) send(t *testing.T, method, path, body, session, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "https://catalog.example"+path, strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: session})
	if len(req.Header.Values("Authorization")) != 0 {
		t.Fatal("fixture request unexpectedly carried an Authorization header")
	}
	if method != http.MethodGet {
		req.Header.Set("Origin", "https://catalog.example")
		req.Header.Set("Content-Type", "application/json")
		if csrf != "" {
			req.Header.Set(adminCSRFHeader, csrf)
		}
	}
	response := httptest.NewRecorder()
	f.r.ServeHTTP(response, req)
	if strings.Contains(response.Body.String(), f.backup) {
		t.Fatalf("response exposed the management backup token: %s", response.Body.String())
	}
	return response
}

func (f ownerReviewFixture) get(t *testing.T, path string) *httptest.ResponseRecorder {
	return f.send(t, http.MethodGet, path, "", "admin-session", "")
}

func (f ownerReviewFixture) post(t *testing.T, path, body string) *httptest.ResponseRecorder {
	return f.send(t, http.MethodPost, path, body, "admin-session", "admin-csrf")
}

func assertOwnerReviewStatus(t *testing.T, response *httptest.ResponseRecorder, want int) {
	t.Helper()
	if response.Code != want {
		t.Fatalf("status = %d body = %q, want %d", response.Code, response.Body.String(), want)
	}
}

func TestAdminOwnerReviewListsAndCleansExpiredOrphans(t *testing.T) {
	f := newOwnerReviewFixture(t, time.Nanosecond)
	id := f.proposal.Proposal.ID
	list := f.get(t, adminOwnerReviewPath+"/proposals")
	assertOwnerReviewStatus(t, list, http.StatusOK)
	if !strings.Contains(list.Body.String(), id) {
		t.Fatalf("listing omitted the expired orphan: %s", list.Body.String())
	}
	cleanup := f.post(t, adminOwnerReviewPath+"/proposals/cleanup", `{"proposal_ids":["`+id+`"]}`)
	assertOwnerReviewStatus(t, cleanup, http.StatusOK)
	if !strings.Contains(cleanup.Body.String(), id) {
		t.Fatalf("cleanup omitted the removed id: %s", cleanup.Body.String())
	}
	// Cleanup is repeatable: a missing ID is treated as already cleaned.
	again := f.post(t, adminOwnerReviewPath+"/proposals/cleanup", `{"proposal_ids":["`+id+`"]}`)
	assertOwnerReviewStatus(t, again, http.StatusOK)
	after := f.get(t, adminOwnerReviewPath+"/proposals")
	assertOwnerReviewStatus(t, after, http.StatusOK)
	if strings.Contains(after.Body.String(), id) {
		t.Fatalf("listing still reported the cleaned orphan: %s", after.Body.String())
	}
}

func TestAdminOwnerReviewRequiresFederationRoleAndCSRF(t *testing.T) {
	f := newOwnerReviewFixture(t, time.Nanosecond)
	if response := f.send(t, http.MethodGet, adminOwnerReviewPath+"/proposals", "", "view-session", "view-csrf"); response.Code != http.StatusForbidden {
		t.Fatalf("view role listing status = %d", response.Code)
	}
	if response := f.send(t, http.MethodPost, adminOwnerReviewPath+"/proposals/cleanup", `{"proposal_ids":["`+f.proposal.Proposal.ID+`"]}`, "admin-session", ""); response.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF cleanup status = %d", response.Code)
	}
	if response := f.send(t, http.MethodGet, adminOwnerReviewPath+"/proposals", "", "", ""); response.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated listing status = %d", response.Code)
	}
}

func TestAdminOwnerReviewFailsClosedWithoutAuditStore(t *testing.T) {
	f := newOwnerReviewFixture(t, time.Nanosecond)
	f.r.auditStore = nil
	assertOwnerReviewStatus(t, f.get(t, adminOwnerReviewPath+"/proposals"), http.StatusServiceUnavailable)
	assertOwnerReviewStatus(t, f.post(t, adminOwnerReviewPath+"/proposals/cleanup", `{"proposal_ids":["`+f.proposal.Proposal.ID+`"]}`), http.StatusServiceUnavailable)
	reviewFixture := newOwnerReviewFixture(t, time.Hour)
	reviewFixture.r.auditStore = nil
	reviewFixture.reserve(t)
	assertOwnerReviewStatus(t, reviewFixture.post(t, reviewFixture.reviewPath(), `{"acknowledge_review":true,"acknowledge_no_retry":true}`), http.StatusServiceUnavailable)
}

func TestAdminOwnerReviewRejectsMalformedAndOversizedRequests(t *testing.T) {
	f := newOwnerReviewFixture(t, time.Nanosecond)
	oversizedIDs := make([]string, 0, modelconfig.MaxProposals+1)
	for i := range modelconfig.MaxProposals + 1 {
		oversizedIDs = append(oversizedIDs, fmt.Sprintf("%032x", i))
	}
	oversizedBody, err := json.Marshal(map[string]any{"proposal_ids": oversizedIDs})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		body string
	}{
		{"malformed JSON", `{"proposal_ids":[`},
		{"empty ID list", `{"proposal_ids":[]}`},
		{"invalid ID", `{"proposal_ids":["` + strings.Repeat("z", 32) + `"]}`},
		{"oversized ID list", string(oversizedBody)},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if response := f.post(t, adminOwnerReviewPath+"/proposals/cleanup", testCase.body); response.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body = %q", response.Code, response.Body.String())
			}
		})
	}
	// Body beyond the bounded management request limit is rejected before decode.
	oversized := `{"proposal_ids":["` + strings.Repeat("a", maxManagementRequest) + `"]}`
	if response := f.post(t, adminOwnerReviewPath+"/proposals/cleanup", oversized); response.Code != http.StatusBadRequest {
		t.Fatalf("oversized body status = %d", response.Code)
	}
	// Unknown fields are rejected by the strict decoder.
	if response := f.post(t, adminOwnerReviewPath+"/proposals/cleanup", `{"proposal_ids":["`+strings.Repeat("0", 32)+`"],"extra":true}`); response.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d", response.Code)
	}
}

func (f ownerReviewFixture) operationPath() string {
	return adminOwnerReviewPath + "/operations/" + f.proposal.Proposal.ID + "/" + f.operation
}

func (f ownerReviewFixture) reviewPath() string {
	return f.operationPath() + "/review"
}

func TestAdminOwnerReviewOperationMismatchReturnsNotFound(t *testing.T) {
	f := newOwnerReviewFixture(t, time.Hour)
	f.reserve(t)
	// Wrong operation ID.
	wrong := adminOwnerReviewPath + "/operations/" + f.proposal.Proposal.ID + "/" + strings.Repeat("f", 32)
	assertOwnerReviewStatus(t, f.get(t, wrong), http.StatusNotFound)
	assertOwnerReviewStatus(t, f.post(t, wrong+"/review", `{"acknowledge_review":true,"acknowledge_no_retry":true}`), http.StatusNotFound)
	// Foreign owner record.
	f.r.peerNodeID = "other"
	assertOwnerReviewStatus(t, f.get(t, f.operationPath()), http.StatusNotFound)
	assertOwnerReviewStatus(t, f.post(t, f.reviewPath(), `{"acknowledge_review":true,"acknowledge_no_retry":true}`), http.StatusNotFound)
}

func TestAdminOwnerReviewMarksReviewedWithoutRetryAuthorization(t *testing.T) {
	f := newOwnerReviewFixture(t, time.Hour)
	f.reserve(t)
	body := `{"acknowledge_review":true,"acknowledge_no_retry":true}`
	reviewed := f.post(t, f.reviewPath(), body)
	assertOwnerReviewStatus(t, reviewed, http.StatusOK)
	if !strings.Contains(reviewed.Body.String(), `"outcome":"unknown"`) || !strings.Contains(reviewed.Body.String(), `"reviewed_at"`) {
		t.Fatalf("review response lost the unknown outcome or review marker: %s", reviewed.Body.String())
	}
	// Review is idempotent and still does not resolve the outcome.
	again := f.post(t, f.reviewPath(), body)
	assertOwnerReviewStatus(t, again, http.StatusOK)
	if first, second := reviewed.Body.String(), again.Body.String(); first != second {
		t.Fatalf("review is not idempotent:\n%s\n%s", first, second)
	}
	// Inspection reflects the review without changing it.
	inspected := f.get(t, f.operationPath())
	assertOwnerReviewStatus(t, inspected, http.StatusOK)
	if !strings.Contains(inspected.Body.String(), `"reviewed_at"`) {
		t.Fatalf("inspection lost the review marker: %s", inspected.Body.String())
	}
	// A missing acknowledgement is rejected and does not mutate the record.
	if response := f.post(t, f.reviewPath(), `{"acknowledge_review":true}`); response.Code != http.StatusBadRequest {
		t.Fatalf("single acknowledgement status = %d", response.Code)
	}
	// Review never authorizes a retry: reserving the same operation stays closed.
	if _, reserved, err := modelconfig.ReserveDelegatedOperation(f.operations, f.proposal, f.operation, time.Now()); err != nil || reserved {
		t.Fatalf("review authorized retry: %v, %v", reserved, err)
	}
	record, err := modelconfig.LoadDelegatedOperation(f.operations, f.proposal.Proposal.ID)
	if err != nil || record.Outcome != "unknown" || record.ReviewedAt == nil {
		t.Fatalf("stored record changed: %+v, %v", record, err)
	}
	// The audit trail records the reviewed action under the verified principal.
	events, err := f.r.auditStore.ListRecent(20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Action == "settings.operation.review" && event.VerifiedUserSubject == "operator" && event.Outcome == "succeeded" {
			found = true
		}
	}
	if !found {
		t.Fatalf("review audit event missing: %+v", events)
	}
}
