//go:build linux

package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/auditlog"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/discovery"
)

// onboardingTestPeer is a peer grant fixture carrying secret-shaped values
// that must never surface in a plan response.
var onboardingTestPeer = config.PeerGrant{
	Token:          "inbound-secret-token-value",
	URL:            "https://peer-node-b.example/peer",
	OutboundToken:  "outbound-secret-token-value",
	CAFile:         "/config/peer-ca.pem",
	CRLFile:        "/config/peer-crl.pem",
	CatalogRead:    true,
	Inference:      true,
	RouteInference: true,
}

// newOnboardingReloader builds a reloader with an admin operator session, an
// audit store, and a peer configuration carrying the given discovery settings
// and peer grants.
func newOnboardingReloader(t *testing.T, discoveryCfg *config.PeerDiscoveryConfig, peers map[string]config.PeerGrant) *Reloader {
	t.Helper()
	audit := newTestAuditStore(t, "node-a")
	reloader, _ := newAdminOperatorAuth(t, audit)
	reloader.state.Store(&reloaderState{peer: &config.PeerConfig{
		NodeID: "node-a", FederationID: "lab.example",
		Discovery: discoveryCfg, Peers: peers,
	}})
	return reloader
}

func onboardingGet(path string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "https://catalog.example"+path, nil)
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
	return req
}

func onboardingViewGet(path string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "https://catalog.example"+path, nil)
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "view-session"})
	return req
}

func addViewSession(auth *adminAuth) {
	auth.sessions["view-session"] = adminSession{subject: "viewer", roles: []string{"view"}, csrf: "view-csrf", lastSeen: time.Now(), expiresAt: time.Now().Add(time.Hour)}
}

// stubBrowse returns a browse that records the settings and timeout it
// received and replies with a fixed candidate result.
func stubBrowse(result discovery.CandidateResult, err error) (func(context.Context, discovery.Settings, time.Duration) (discovery.CandidateResult, error), *discovery.Settings, *time.Duration) {
	settings := &discovery.Settings{}
	timeout := new(time.Duration)
	browse := func(_ context.Context, got discovery.Settings, gotTimeout time.Duration) (discovery.CandidateResult, error) {
		*settings, *timeout = got, gotTimeout
		return result, err
	}
	return browse, settings, timeout
}

// onboardingAuditEvents returns the recent audit events for assertions.
func onboardingAuditEvents(t *testing.T, reloader *Reloader) []auditlog.Event {
	t.Helper()
	if reloader.auditStore == nil {
		t.Fatal("audit store missing")
	}
	events, err := reloader.auditStore.ListRecent(50)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func TestAdminOnboardingDiscoveryRequiresRoleAndFailsClosedWhenDisabled(t *testing.T) {
	enabled := &config.PeerDiscoveryConfig{Enabled: true, Interface: "eth0", AdvertiseURL: "https://node-a.local/peer"}
	disabled := &config.PeerDiscoveryConfig{Enabled: false, Interface: "eth0", AdvertiseURL: "https://node-a.local/peer"}

	reloader := newOnboardingReloader(t, disabled, nil)
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, onboardingGet(adminOnboardingPath+"/discovery"))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled discovery status = %d body=%q", response.Code, response.Body.String())
	}

	// Missing discovery settings entirely: still fail closed.
	reloader.state.Store(&reloaderState{peer: &config.PeerConfig{NodeID: "node-a", FederationID: "lab.example"}})
	response = httptest.NewRecorder()
	reloader.ServeHTTP(response, onboardingGet(adminOnboardingPath+"/discovery"))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing discovery status = %d body=%q", response.Code, response.Body.String())
	}

	// View-role session: forbidden.
	viewReloader := newOnboardingReloader(t, enabled, nil)
	addViewSession(viewReloader.adminAuth)
	response = httptest.NewRecorder()
	viewReloader.ServeHTTP(response, onboardingViewGet(adminOnboardingPath+"/discovery"))
	if response.Code != http.StatusForbidden {
		t.Fatalf("view-role discovery status = %d", response.Code)
	}

	// Query-parameter injection (interface) is rejected outright.
	reloader = newOnboardingReloader(t, enabled, nil)
	response = httptest.NewRecorder()
	reloader.ServeHTTP(response, onboardingGet(adminOnboardingPath+"/discovery?interface=eth9"))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("injected-interface discovery status = %d", response.Code)
	}
}

func TestAdminOnboardingDiscoveryReturnsUntrustedBoundedCandidates(t *testing.T) {
	fixture := discovery.CandidateResult{
		Candidates: []discovery.Candidate{{NodeID: "node-b", FederationID: "lab.example", PeerURL: "https://node-b.local/peer", Port: 9295}},
		Truncated:  true,
	}
	reloader := newOnboardingReloader(t, &config.PeerDiscoveryConfig{Enabled: true, Interface: "eth0", AdvertiseURL: "https://node-a.local/peer"}, nil)
	browse, settings, timeout := stubBrowse(fixture, nil)
	deadlineChecked := false
	wrapped := func(ctx context.Context, got discovery.Settings, gotTimeout time.Duration) (discovery.CandidateResult, error) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > adminOnboardingDiscoveryTimeout {
			t.Fatal("browse context deadline exceeds the bounded discovery timeout")
		}
		deadlineChecked = true
		return browse(ctx, got, gotTimeout)
	}

	req := withAdminAuditPrincipal(onboardingGet(adminOnboardingPath+"/discovery"), "operator", "administer_federation")
	response := httptest.NewRecorder()
	reloader.serveAdminOnboardingDiscoveryWithBrowse(response, req, wrapped)
	if !deadlineChecked {
		t.Fatal("browse was not invoked with a bounded deadline")
	}

	var payload struct {
		State      string                `json:"state"`
		Untrusted  bool                  `json:"untrusted"`
		Truncated  bool                  `json:"truncated"`
		Candidates []discovery.Candidate `json:"candidates"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || payload.State != "available" || !payload.Untrusted || !payload.Truncated ||
		len(payload.Candidates) != 1 || payload.Candidates[0].NodeID != "node-b" {
		t.Fatalf("discovery payload = %+v status=%d", payload, response.Code)
	}
	// Browse used only configured settings and the bounded default timeout.
	if settings.Interface != "eth0" || settings.NodeID != "node-a" || settings.FederationID != "lab.example" ||
		*timeout != adminOnboardingDiscoveryTimeout {
		t.Fatalf("browse settings = %+v timeout = %v", settings, *timeout)
	}

	found := false
	for _, event := range onboardingAuditEvents(t, reloader) {
		if event.Action == "federation.onboarding.discovery" && event.Outcome == "succeeded" && event.TargetID == "node-a" {
			found = true
		}
	}
	if !found {
		t.Fatal("discovery audit event missing")
	}
}

func TestAdminOnboardingDiscoverySingleflightAndTimeoutBounds(t *testing.T) {
	enabled := &config.PeerDiscoveryConfig{Enabled: true, Interface: "eth0", AdvertiseURL: "https://node-a.local/peer"}
	reloader := newOnboardingReloader(t, enabled, nil)
	// Occupy the single discovery slot; a second run must fail closed as busy.
	adminOnboardingDiscoverySlots <- struct{}{}
	response := httptest.NewRecorder()
	reloader.serveAdminOnboardingDiscoveryWithBrowse(response, withAdminAuditPrincipal(onboardingGet(adminOnboardingPath+"/discovery"), "operator", "administer_federation"),
		func(context.Context, discovery.Settings, time.Duration) (discovery.CandidateResult, error) {
			t.Fatal("browse ran while slot occupied")
			return discovery.CandidateResult{}, nil
		})
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "busy") {
		t.Fatalf("busy discovery status = %d body=%q", response.Code, response.Body.String())
	}
	<-adminOnboardingDiscoverySlots

	// A browse error fails closed and the audit records the failure.
	failingReloader := newOnboardingReloader(t, enabled, nil)
	failingResponse := httptest.NewRecorder()
	failingReloader.serveAdminOnboardingDiscoveryWithBrowse(failingResponse, withAdminAuditPrincipal(onboardingGet(adminOnboardingPath+"/discovery"), "operator", "administer_federation"),
		func(context.Context, discovery.Settings, time.Duration) (discovery.CandidateResult, error) {
			return discovery.CandidateResult{}, context.DeadlineExceeded
		})
	if failingResponse.Code != http.StatusServiceUnavailable {
		t.Fatalf("failing discovery status = %d body=%q", failingResponse.Code, failingResponse.Body.String())
	}
	failed := false
	for _, event := range onboardingAuditEvents(t, failingReloader) {
		if event.Action == "federation.onboarding.discovery" && event.Outcome == "failed" {
			failed = true
		}
	}
	if !failed {
		t.Fatal("discovery failure not audited as failed outcome")
	}

	// The enforced timeout stays within the 250ms..30s browse window.
	if adminOnboardingDiscoveryTimeout < 250*time.Millisecond || adminOnboardingDiscoveryTimeout > adminOnboardingDiscoveryTimeoutCeiling {
		t.Fatalf("discovery timeout %v out of bounds", adminOnboardingDiscoveryTimeout)
	}
}

func TestAdminOnboardingPlanRedactsSecretsAndValidatesPeer(t *testing.T) {
	reloader := newOnboardingReloader(t, nil, map[string]config.PeerGrant{"node-b": onboardingTestPeer})
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, onboardingGet(adminOnboardingPath+"/plan/node-b"))
	if response.Code != http.StatusOK {
		t.Fatalf("plan status = %d body=%q", response.Code, response.Body.String())
	}
	body := response.Body.String()
	for _, secret := range []string{onboardingTestPeer.Token, onboardingTestPeer.URL, onboardingTestPeer.OutboundToken, onboardingTestPeer.CAFile, onboardingTestPeer.CRLFile} {
		if strings.Contains(body, secret) {
			t.Fatalf("plan leaked secret value %q", secret)
		}
	}
	var payload struct {
		State string               `json:"state"`
		Plan  adminPeerHandoffPlan `json:"plan"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	plan := payload.Plan
	if plan.NodeID != "node-b" || plan.Direction != "bidirectional" ||
		!plan.OutboundURLConfigured || !plan.InboundTokenConfigured || !plan.OutboundTokenConfigured ||
		!plan.OutboundCATrustConfigured || !plan.OutboundCRLConfigured ||
		len(plan.InboundScopes) != 2 || plan.InboundScopes[0] != "catalog_read" ||
		len(plan.OutboundScopes) != 1 || plan.OutboundScopes[0] != "route_inference" ||
		len(plan.Handoff) != 4 {
		t.Fatalf("plan payload mismatch: %+v", plan)
	}

	found := false
	for _, event := range onboardingAuditEvents(t, reloader) {
		if event.Action == "federation.onboarding.plan" && event.Outcome == "succeeded" && event.TargetID == "node-b" {
			found = true
		}
	}
	if !found {
		t.Fatal("plan audit event missing")
	}
}

func TestAdminOnboardingPlanRejectsUnknownAndMalformedPeers(t *testing.T) {
	reloader := newOnboardingReloader(t, nil, map[string]config.PeerGrant{"node-b": onboardingTestPeer})

	// Unknown peer: 404.
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, onboardingGet(adminOnboardingPath+"/plan/node-zz"))
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown peer status = %d body=%q", response.Code, response.Body.String())
	}

	// Local node id is not a peer: 404.
	response = httptest.NewRecorder()
	reloader.ServeHTTP(response, onboardingGet(adminOnboardingPath+"/plan/node-a"))
	if response.Code != http.StatusNotFound {
		t.Fatalf("local node status = %d body=%q", response.Code, response.Body.String())
	}

	// Malformed peer id (invalid characters): 400.
	response = httptest.NewRecorder()
	reloader.ServeHTTP(response, onboardingGet(adminOnboardingPath+"/plan/node@b"))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("malformed peer status = %d body=%q", response.Code, response.Body.String())
	}

	// Role failure on the plan route is audited as a denial.
	viewReloader := newOnboardingReloader(t, nil, map[string]config.PeerGrant{"node-b": onboardingTestPeer})
	addViewSession(viewReloader.adminAuth)
	response = httptest.NewRecorder()
	viewReloader.ServeHTTP(response, onboardingViewGet(adminOnboardingPath+"/plan/node-b"))
	if response.Code != http.StatusForbidden {
		t.Fatalf("view-role plan status = %d", response.Code)
	}
	denied := false
	for _, event := range onboardingAuditEvents(t, viewReloader) {
		if event.Action == "admin.authorization.denied" && event.Outcome == "denied" {
			denied = true
		}
	}
	if !denied {
		t.Fatal("plan role denial not audited")
	}
}
