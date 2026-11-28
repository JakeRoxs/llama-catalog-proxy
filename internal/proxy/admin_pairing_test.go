package proxy

import (
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/auditlog"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/federation"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

func TestAdminPairingInvitationRequiresRoleAndCSRFAndNeverListsCode(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := federation.OpenPairingStore(directory, "lab.example", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	audit := newTestAuditStore(t, "node-a")
	now := time.Now()
	logger := discardLogger()
	auth, err := newAdminAuth(&config.ManagementUIConfig{
		IssuerURL: "https://identity.example", ClientID: "catalog", ClientSecret: strings.Repeat("c", 32),
		RedirectURL: "https://catalog.example/admin/auth/callback",
		RoleGroups:  map[string][]string{"view": {"viewers"}, "administer_federation": {"federation-admins"}},
	}, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	auth.sessions["view-session"] = adminSession{subject: "viewer", roles: []string{"view"}, csrf: "view-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	auth.sessions["admin-session"] = adminSession{subject: "operator", roles: []string{"administer_federation"}, csrf: "admin-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	reloader := &Reloader{logger: logger, adminAuth: auth, auditStore: audit}
	reloader.state.Store(&reloaderState{peer: &config.PeerConfig{NodeID: "node-a", FederationID: "lab.example"}, pairingStore: store, auditStore: audit})

	post := func(session, csrf string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://catalog.example/admin/api/v1/federation/invitations", strings.NewReader(`{"node_id":"node-b"}`))
		req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: session})
		req.Header.Set("Origin", "https://catalog.example")
		if csrf != "" {
			req.Header.Set(adminCSRFHeader, csrf)
		}
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		reloader.ServeHTTP(response, req)
		return response
	}
	requireAdminPairingRoleAndCSRF(t, post)
	created := createAdminPairingInvitation(t, post)
	invite := verifyInvitationPayload(t, created)
	verifyInvitationListRedaction(t, reloader, invite)
	verifyInvitationAuditEvent(t, audit, invite)
	verifyInvitationAuditEndpoint(t, reloader, invite)
}

// requireAdminPairingRoleAndCSRF enforces that a view-role session cannot create
// invitations and that an admin session without a CSRF token is rejected.
func requireAdminPairingRoleAndCSRF(t *testing.T, post func(session, csrf string) *httptest.ResponseRecorder) {
	if response := post("view-session", "view-csrf"); response.Code != http.StatusForbidden {
		t.Fatalf("view role invitation status = %d", response.Code)
	}
	if response := post("admin-session", ""); response.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF invitation status = %d", response.Code)
	}
}

// createAdminPairingInvitation creates an invitation with the admin session and
// returns the HTTP response for payload verification.
func createAdminPairingInvitation(t *testing.T, post func(session, csrf string) *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	created := post("admin-session", "admin-csrf")
	if created.Code != http.StatusCreated {
		t.Fatalf("create invitation = %d %s", created.Code, created.Body.String())
	}
	return created
}

// verifyInvitationPayload parses the invitation response and asserts the secret
// code is present and the target node matches.
func verifyInvitationPayload(t *testing.T, created *httptest.ResponseRecorder) federation.Invitation {
	var invite federation.Invitation
	if err := json.Unmarshal(created.Body.Bytes(), &invite); err != nil || invite.Code == "" || invite.NodeID != "node-b" {
		t.Fatalf("created invitation payload = %+v, %v", invite, err)
	}
	return invite
}

// verifyInvitationListRedaction asserts the invitation list endpoint returns a
// 200, omits the secret invitation code, and still includes the target node.
func verifyInvitationListRedaction(t *testing.T, reloader *Reloader, invite federation.Invitation) {
	list := httptest.NewRequest(http.MethodGet, "https://catalog.example/admin/api/v1/federation/invitations", nil)
	list.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
	listed := httptest.NewRecorder()
	reloader.ServeHTTP(listed, list)
	if listed.Code != http.StatusOK || strings.Contains(listed.Body.String(), invite.Code) || !strings.Contains(listed.Body.String(), "node-b") {
		t.Fatalf("invitation list exposed code or omitted target: %d %s", listed.Code, listed.Body.String())
	}
}

// verifyInvitationAuditEvent asserts the audit store records the verified local
// actor, target, and outcome for the invitation create, and that the invitation
// secret is not leaked into the audit payload.
func verifyInvitationAuditEvent(t *testing.T, audit *auditlog.Store, invite federation.Invitation) {
	events, err := audit.ListRecent(20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Action == "pairing.invitation.create" && event.PrincipalType == "oidc" &&
			event.VerifiedUserSubject == "operator" && event.TargetID == "node-b" && event.Outcome == "succeeded" {
			found = true
		}
	}
	auditBytes, _ := json.Marshal(events)
	if !found || strings.Contains(string(auditBytes), invite.Code) {
		t.Fatalf("verified local actor missing or invitation secret was audited: %+v", events)
	}
}

// verifyInvitationAuditEndpoint asserts the audit events endpoint is protected,
// returns a 200 with verified_user_subject, and does not leak the invitation code.
func verifyInvitationAuditEndpoint(t *testing.T, reloader *Reloader, invite federation.Invitation) {
	auditRequest := httptest.NewRequest(http.MethodGet, "https://catalog.example/admin/api/v1/audit/events?limit=20", nil)
	auditRequest.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
	auditResponse := httptest.NewRecorder()
	reloader.ServeHTTP(auditResponse, auditRequest)
	if auditResponse.Code != http.StatusOK || !strings.Contains(auditResponse.Body.String(), "verified_user_subject") || strings.Contains(auditResponse.Body.String(), invite.Code) {
		t.Fatalf("protected audit response = %d %s", auditResponse.Code, auditResponse.Body.String())
	}
}

func TestAdminCatalogReadGrantRequiresRoleCSRFAndPairedFingerprint(t *testing.T) {
	root := t.TempDir()
	membershipDir, grantDir := filepath.Join(root, "membership"), filepath.Join(root, "catalog-grants")
	for _, directory := range []string{membershipDir, grantDir} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	members, err := federation.OpenPairingStore(membershipDir, "lab.example", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer members.Close()
	grants, err := federation.OpenCatalogGrantStore(grantDir, "lab.example", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer grants.Close()
	if _, err := members.AddMember("node-b", strings.Repeat("a", 64), time.Now()); err != nil {
		t.Fatal(err)
	}
	audit := newTestAuditStore(t, "node-a")
	defer audit.Close()
	logger := discardLogger()
	adminAuth, err := newAdminAuth(&config.ManagementUIConfig{
		IssuerURL: "https://identity.example", ClientID: "catalog", ClientSecret: strings.Repeat("c", 32),
		RedirectURL: "https://catalog.example/admin/auth/callback",
		RoleGroups:  map[string][]string{"view": {"viewers"}, "administer_federation": {"federation-admins"}},
	}, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	adminAuth.sessions["viewer-session"] = adminSession{subject: "viewer", roles: []string{"view"}, csrf: "viewer-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	adminAuth.sessions["admin-session"] = adminSession{subject: "operator", roles: []string{"administer_federation"}, csrf: "admin-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	reloader := &Reloader{logger: logger, adminAuth: adminAuth, auditStore: audit}
	reloader.state.Store(&reloaderState{
		peer:         &config.PeerConfig{NodeID: "node-a", FederationID: "lab.example"},
		pairingStore: members, catalogGrantStore: grants, auditStore: audit,
	})

	request := func(method, path, session, csrf, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://catalog.example"+path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: session})
		if method != http.MethodGet {
			req.Header.Set("Origin", "https://catalog.example")
			req.Header.Set("Content-Type", "application/json")
			if csrf != "" {
				req.Header.Set(adminCSRFHeader, csrf)
			}
		}
		response := httptest.NewRecorder()
		reloader.ServeHTTP(response, req)
		return response
	}
	base := adminPairingPath + "/catalog-grants"
	inferenceBase := adminPairingPath + "/inference-grants"
	assertCatalogReadGrantGating(t, request, base)
	assertInferencePrerequisite(t, request, inferenceBase)
	createCatalogReadGrant(t, request, base)
	assertCatalogReadGrantListed(t, request, base)
	createInferenceGrant(t, request, inferenceBase)
	assertInferenceGrantListed(t, request, inferenceBase)
	revokeInferenceGrant(t, request, inferenceBase)
	revokeCatalogReadGrant(t, request, base)
	assertCatalogReadGrantRevokedListed(t, request, base)
	assertCatalogGrantAuditEvents(t, audit)
}

// assertCatalogReadGrantGating enforces that a view-role session cannot create
// catalog-read grants, that an admin session without a CSRF token is rejected,
// and that a grant for an unpaired node conflicts.
func assertCatalogReadGrantGating(t *testing.T, request func(method, path, session, csrf, body string) *httptest.ResponseRecorder, base string) {
	if response := request(http.MethodPost, base, "viewer-session", "viewer-csrf", `{"node_id":"node-b"}`); response.Code != http.StatusForbidden {
		t.Fatalf("viewer grant status = %d", response.Code)
	}
	if response := request(http.MethodPost, base, "admin-session", "", `{"node_id":"node-b"}`); response.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF grant status = %d", response.Code)
	}
	if response := request(http.MethodPost, base, "admin-session", "admin-csrf", `{"node_id":"node-c"}`); response.Code != http.StatusConflict {
		t.Fatalf("unpaired grant status = %d %s", response.Code, response.Body.String())
	}
}

// assertInferencePrerequisite asserts that creating a route-outgoing inference
// grant is rejected with Conflict when no catalog-read grant exists for the node.
func assertInferencePrerequisite(t *testing.T, request func(method, path, session, csrf, body string) *httptest.ResponseRecorder, inferenceBase string) {
	if response := request(http.MethodPost, inferenceBase, "admin-session", "admin-csrf",
		`{"node_id":"node-b","allow_incoming_inference":false,"route_outgoing_inference":true}`); response.Code != http.StatusConflict {
		t.Fatalf("route inference without catalog-read grant = %d %s", response.Code, response.Body.String())
	}
}

// createCatalogReadGrant creates a catalog-read grant for node-b and asserts
// 201 with the persisted fingerprint in the response body.
func createCatalogReadGrant(t *testing.T, request func(method, path, session, csrf, body string) *httptest.ResponseRecorder, base string) {
	created := request(http.MethodPost, base, "admin-session", "admin-csrf", `{"node_id":"node-b"}`)
	if created.Code != http.StatusCreated || !strings.Contains(created.Body.String(), strings.Repeat("a", 64)) {
		t.Fatalf("catalog grant create = %d %s", created.Code, created.Body.String())
	}
}

// assertCatalogReadGrantListed asserts the catalog-read grant list returns 200
// with current_fingerprint set.
func assertCatalogReadGrantListed(t *testing.T, request func(method, path, session, csrf, body string) *httptest.ResponseRecorder, base string) {
	listed := request(http.MethodGet, base, "admin-session", "", "")
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"current_fingerprint":true`) {
		t.Fatalf("catalog grant list = %d %s", listed.Code, listed.Body.String())
	}
}

// createInferenceGrant creates an inference grant for node-b and asserts 201
// with the routed fields in the response body.
func createInferenceGrant(t *testing.T, request func(method, path, session, csrf, body string) *httptest.ResponseRecorder, inferenceBase string) {
	created := request(http.MethodPost, inferenceBase, "admin-session", "admin-csrf",
		`{"node_id":"node-b","allow_incoming_inference":true,"route_outgoing_inference":true}`)
	if created.Code != http.StatusCreated || !strings.Contains(created.Body.String(), `"allow_incoming_inference":true`) ||
		!strings.Contains(created.Body.String(), `"route_outgoing_inference":true`) {
		t.Fatalf("inference grant create = %d %s", created.Code, created.Body.String())
	}
}

// assertInferenceGrantListed asserts the inference grant list returns 200 with
// current_fingerprint set.
func assertInferenceGrantListed(t *testing.T, request func(method, path, session, csrf, body string) *httptest.ResponseRecorder, inferenceBase string) {
	inferenceList := request(http.MethodGet, inferenceBase, "admin-session", "", "")
	if inferenceList.Code != http.StatusOK || !strings.Contains(inferenceList.Body.String(), `"current_fingerprint":true`) {
		t.Fatalf("inference grant list = %d %s", inferenceList.Code, inferenceList.Body.String())
	}
}

// revokeInferenceGrant revokes the inference grant for node-b and asserts 204.
func revokeInferenceGrant(t *testing.T, request func(method, path, session, csrf, body string) *httptest.ResponseRecorder, inferenceBase string) {
	inferenceRevoke := request(http.MethodDelete, inferenceBase+"/node-b", "admin-session", "admin-csrf", "")
	if inferenceRevoke.Code != http.StatusNoContent {
		t.Fatalf("inference grant revoke = %d %s", inferenceRevoke.Code, inferenceRevoke.Body.String())
	}
}

// revokeCatalogReadGrant revokes the catalog-read grant for node-b and asserts 204.
func revokeCatalogReadGrant(t *testing.T, request func(method, path, session, csrf, body string) *httptest.ResponseRecorder, base string) {
	revoked := request(http.MethodDelete, base+"/node-b", "admin-session", "admin-csrf", "")
	if revoked.Code != http.StatusNoContent {
		t.Fatalf("catalog grant revoke = %d %s", revoked.Code, revoked.Body.String())
	}
}

// assertCatalogReadGrantRevokedListed asserts the catalog-read grant list is
// empty after revocation.
func assertCatalogReadGrantRevokedListed(t *testing.T, request func(method, path, session, csrf, body string) *httptest.ResponseRecorder, base string) {
	listed := request(http.MethodGet, base, "admin-session", "", "")
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"grants":[]`) {
		t.Fatalf("revoked catalog grant list = %d %s", listed.Code, listed.Body.String())
	}
}

// assertCatalogGrantAuditEvents asserts the audit store records catalog-read and
// inference grant create events for the verified operator acting on node-b.
func assertCatalogGrantAuditEvents(t *testing.T, audit *auditlog.Store) {
	events, err := audit.ListRecent(20)
	if err != nil {
		t.Fatal(err)
	}
	foundCatalog, foundInference := false, false
	for _, event := range events {
		if (event.Action == "catalog_read_grant.create" || event.Action == "inference_grant.create") && event.PrincipalType == "oidc" &&
			event.VerifiedUserSubject == "operator" && event.TargetID == "node-b" && event.Outcome == "succeeded" {
			if event.Action == "catalog_read_grant.create" {
				foundCatalog = true
			} else {
				foundInference = true
			}
		}
	}
	if !foundCatalog || !foundInference {
		t.Fatalf("verified local actor missing from catalog grant audit: %+v", events)
	}
}

func TestPairingJoinUsesOneTimeInvitationAndPersistsBothMemberships(t *testing.T) {
	ca, caKey, roots := newPeerIdentityTestCA(t)
	ownerCertificate, _ := newPeerIdentityTestPair(t, ca, caKey, "lab.example", "node-a")
	joiningCertificate, _ := newPeerIdentityTestPair(t, ca, caKey, "lab.example", "node-b")
	crls := []*x509.RevocationList{newPeerIdentityTestCRL(t, ca, caKey)}
	ownerDirectory, joiningDirectory := t.TempDir(), t.TempDir()
	for _, directory := range []string{ownerDirectory, joiningDirectory} {
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ownerStore, err := federation.OpenPairingStore(ownerDirectory, "lab.example", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer ownerStore.Close()
	joiningStore, err := federation.OpenPairingStore(joiningDirectory, "lab.example", "node-b")
	if err != nil {
		t.Fatal(err)
	}
	defer joiningStore.Close()
	ownerAudit := newTestAuditStore(t, "node-a")
	joiningAudit := newTestAuditStore(t, "node-b")
	invite, err := ownerStore.CreateInvitation("node-b", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	owner := &Reloader{peerSlots: make(chan struct{}, 8), auditStore: ownerAudit}
	owner.state.Store(&reloaderState{
		peer:        &config.PeerConfig{NodeID: "node-a", FederationID: "lab.example"},
		certificate: &ownerCertificate, peerClientCAs: roots, peerClientCRLs: crls, pairingStore: ownerStore, auditStore: ownerAudit,
	})
	server := httptest.NewUnstartedServer(owner.PeerHandler())
	var connections atomic.Int32
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.TLS = owner.PeerTLSConfig()
	server.StartTLS()
	defer server.Close()

	logger := discardLogger()
	auth, err := newAdminAuth(&config.ManagementUIConfig{
		IssuerURL: "https://identity.example", ClientID: "catalog", ClientSecret: strings.Repeat("c", 32),
		RedirectURL: "https://catalog.example/admin/auth/callback", RoleGroups: map[string][]string{"administer_federation": {"federation-admins"}},
	}, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	auth.sessions["admin-session"] = adminSession{subject: "operator", roles: []string{"administer_federation"}, csrf: "admin-csrf", lastSeen: time.Now(), expiresAt: time.Now().Add(time.Hour)}
	joining := &Reloader{logger: logger, adminAuth: auth, auditStore: joiningAudit}
	joiningState := &reloaderState{
		peer:        &config.PeerConfig{NodeID: "node-b", FederationID: "lab.example"},
		certificate: &joiningCertificate, peerClientCAs: roots, peerClientCRLs: crls, pairingStore: joiningStore, auditStore: joiningAudit,
	}
	joining.state.Store(joiningState)
	requestJoin := func(code string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://catalog.example/admin/api/v1/federation/join",
			strings.NewReader(`{"url":"`+server.URL+`","invitation_code":"`+code+`"}`))
		req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
		req.Header.Set("Origin", "https://catalog.example")
		req.Header.Set(adminCSRFHeader, "admin-csrf")
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		joining.ServeHTTP(response, req)
		return response
	}
	if denied := requestJoin(invite.Code); denied.Code != http.StatusForbidden {
		t.Fatalf("web join without configured origins = %d %s", denied.Code, denied.Body.String())
	}
	joiningState.peer.PairingJoinOrigins = []string{"https://peer.example"}
	if denied := requestJoin(invite.Code); denied.Code != http.StatusForbidden {
		t.Fatalf("web join to unconfigured origin = %d %s", denied.Code, denied.Body.String())
	}
	if connections.Load() != 0 || ownerStore.IsMember("node-b") || joiningStore.IsMember("node-a") {
		t.Fatal("rejected web join opened a connection or changed membership")
	}
	joiningState.peer.PairingJoinOrigins = []string{server.URL + "/"}
	assertInvitationHandshakeRejectedStableMembership(t, requestJoin, ownerStore, joiningStore)
	assertReciprocalMembershipPersisted(t, requestJoin, invite, ownerStore, joiningStore)
	assertNoDuplicateMembershipOnRetry(t, requestJoin, invite, ownerStore, joiningStore)
}

// assertInvitationHandshakeRejectedStableMembership sends an invalid invitation
// join request and asserts it is rejected with BadGateway while leaving both
// stores' memberships unchanged (zero members each).
func assertInvitationHandshakeRejectedStableMembership(t *testing.T, requestJoin func(string) *httptest.ResponseRecorder, ownerStore, joiningStore *federation.PairingStore) {
	if rejected := requestJoin(strings.Repeat("x", 43)); rejected.Code != http.StatusBadGateway {
		t.Fatalf("invalid invitation response = %d %s", rejected.Code, rejected.Body.String())
	}
	ownerMembers, ownerErr := ownerStore.ListMembers()
	joiningMembers, joiningErr := joiningStore.ListMembers()
	if ownerErr != nil || joiningErr != nil || len(ownerMembers) != 0 || len(joiningMembers) != 0 {
		t.Fatal("failed invitation handshake changed membership")
	}
}

// assertReciprocalMembershipPersisted sends a valid invitation join request and
// asserts a successful response containing the owner node id and no scopes,
// plus that both stores now report reciprocal membership.
func assertReciprocalMembershipPersisted(t *testing.T, requestJoin func(string) *httptest.ResponseRecorder, invite federation.Invitation, ownerStore, joiningStore *federation.PairingStore) {
	joined := requestJoin(invite.Code)
	if joined.Code != http.StatusOK || !strings.Contains(joined.Body.String(), `"node_id":"node-a"`) || strings.Contains(joined.Body.String(), "scopes") {
		t.Fatalf("web join = %d %s", joined.Code, joined.Body.String())
	}
	if !ownerStore.IsMember("node-b") || !joiningStore.IsMember("node-a") {
		t.Fatal("pairing did not persist reciprocal identity memberships")
	}
}

// assertNoDuplicateMembershipOnRetry replays the same invitation code and
// asserts the retry is idempotent (OK) and that no duplicate membership is created.
func assertNoDuplicateMembershipOnRetry(t *testing.T, requestJoin func(string) *httptest.ResponseRecorder, invite federation.Invitation, ownerStore, joiningStore *federation.PairingStore) {
	if retry := requestJoin(invite.Code); retry.Code != http.StatusOK {
		t.Fatalf("lost-response retry was not idempotent: %d %s", retry.Code, retry.Body.String())
	}
	ownerMembers, ownerErr := ownerStore.ListMembers()
	joiningMembers, joiningErr := joiningStore.ListMembers()
	if ownerErr != nil || joiningErr != nil || len(ownerMembers) != 1 || len(joiningMembers) != 1 {
		t.Fatal("invitation replay created duplicate membership")
	}
}

func TestAdminOwnerGrantRequiresStaticCeilingAndCreatesTargetModelGrant(t *testing.T) {
	reloader, store, grantDir := newOwnerGrantFixture(t)
	defer store.Close()

	// Missing explicit confirmation is rejected.
	if response := ownerGrantCreate(reloader, "node-b", false); response.Code != http.StatusBadRequest {
		t.Fatalf("missing explicit grant confirmation status = %d", response.Code)
	}
	// An unpaired requester is forbidden.
	if response := ownerGrantCreate(reloader, "node-c", true); response.Code != http.StatusForbidden {
		t.Fatalf("unpaired owner grant status = %d %s", response.Code, response.Body.String())
	}
	created := ownerGrantCreate(reloader, "node-b", true)
	if created.Code != http.StatusCreated {
		t.Fatalf("create owner grant = %d %s", created.Code, created.Body.String())
	}
	var grant modelconfig.OwnerGrant
	if err := json.Unmarshal(created.Body.Bytes(), &grant); err != nil || grant.RequesterNodeID != "node-b" || grant.TargetID != "target-a" {
		t.Fatalf("owner grant response = %+v, %v", grant, err)
	}
	// The static ManageSettings ceiling allows the approved model only.
	if allowed, err := modelconfig.OwnerGrantAuthorizes(grantDir, "node-b", "manage_settings", "backend-a", "target-a", "model"); err != nil || !allowed {
		t.Fatalf("authorized target-model grant = %v, %v", allowed, err)
	}
	if allowed, err := modelconfig.OwnerGrantAuthorizes(grantDir, "node-b", "manage_settings", "backend-a", "target-a", "other-model"); err != nil || allowed {
		t.Fatalf("grant broadened to an unapproved model = %v, %v", allowed, err)
	}
	assertOwnerGrantListed(t, reloader, grant)
	assertOwnerGrantRevoked(t, reloader, grant)
	if allowed, err := modelconfig.OwnerGrantAuthorizes(grantDir, "node-b", "manage_settings", "backend-a", "target-a", "model"); err != nil || allowed {
		t.Fatalf("revoked owner grant remained authorized = %v, %v", allowed, err)
	}
	// Dropping the ManageSettings peer grant revokes the owner grant.
	reloader.state.Load().peer.Peers["node-b"] = config.PeerGrant{Token: strings.Repeat("b", 32), ManageSettings: false}
	if response := ownerGrantCreate(reloader, "node-b", true); response.Code != http.StatusForbidden {
		t.Fatalf("grant bypassed the static ManageSettings ceiling: %d %s", response.Code, response.Body.String())
	}
}

// newOwnerGrantFixture builds the fixture for the owner-grant tests: temp
// membership/grants/target directories, a target config.yaml, a pairing store
// with node-b as a member, an operator admin session, and a reloader wired with
// a management target and a peer that can manage settings. The caller owns the
// returned store and should close it.
func newOwnerGrantFixture(t *testing.T) (*Reloader, *federation.PairingStore, string) {
	t.Helper()
	root := t.TempDir()
	membershipDir := filepath.Join(root, "membership")
	grantDir := filepath.Join(root, "grants")
	targetDir := filepath.Join(root, "target")
	for _, directory := range []string{membershipDir, grantDir, targetDir} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(targetDir, "config.yaml"), []byte("models:\n  model:\n    cmd: llama-server -c 1024\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := federation.OpenPairingStore(membershipDir, "lab.example", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMember("node-b", strings.Repeat("a", 64), time.Now()); err != nil {
		t.Fatal(err)
	}
	audit := newTestAuditStore(t, "owner")
	logger := discardLogger()
	auth, err := newAdminAuth(&config.ManagementUIConfig{
		IssuerURL:    "https://identity.example",
		ClientID:     "catalog",
		ClientSecret: strings.Repeat("c", 32),
		RedirectURL:  "https://catalog.example/admin/auth/callback",
		RoleGroups:   map[string][]string{"administer_federation": {"federation-admins"}},
	}, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	auth.sessions["admin-session"] = adminSession{subject: "operator", roles: []string{"administer_federation"}, csrf: "admin-csrf", lastSeen: time.Now(), expiresAt: time.Now().Add(time.Hour)}
	management := &config.ManagementConfig{
		Targets:        map[string]config.ManagementTarget{"target-a": {Directory: targetDir, Filename: "config.yaml"}},
		DelegatedStore: &config.DelegatedStoreConfig{ProposalDirectory: filepath.Join(root, "proposals"), OperationDirectory: filepath.Join(root, "operations"), GrantDirectory: grantDir},
	}
	peer := &config.PeerConfig{
		NodeID:            "owner",
		FederationID:      "lab.example",
		LocalBackends:     []string{"backend-a"},
		ManagementTargets: map[string]string{"backend-a": "target-a"},
		Peers:             map[string]config.PeerGrant{"node-b": {Token: strings.Repeat("b", 32), ManageSettings: true}},
	}
	reloader := &Reloader{logger: logger, adminAuth: auth, auditStore: audit}
	reloader.state.Store(&reloaderState{peer: peer, management: management, pairingStore: store, auditStore: audit})
	return reloader, store, grantDir
}

// ownerGrantCreate builds and posts an owner-grant create request through the
// reloader, returning the response. The confirmation flag is serialized as a
// JSON boolean in the request body.
func ownerGrantCreate(reloader *Reloader, requester string, confirm bool) *httptest.ResponseRecorder {
	confirmation := "false"
	if confirm {
		confirmation = "true"
	}
	body := `{"requester_node_id":"` + requester + `","backend_id":"backend-a","model_ids":["model"],"expires_in":"24h","confirm_grant":` + confirmation + `}`
	req := httptest.NewRequest(http.MethodPost, "https://catalog.example/admin/api/v1/federation/grants", strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
	req.Header.Set("Origin", "https://catalog.example")
	req.Header.Set(adminCSRFHeader, "admin-csrf")
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, req)
	return response
}

// assertOwnerGrantListed asserts the grant list returns 200, includes the
// created grant id, and does not leak the delegation token.
func assertOwnerGrantListed(t *testing.T, reloader *Reloader, grant modelconfig.OwnerGrant) {
	t.Helper()
	listRequest := httptest.NewRequest(http.MethodGet, "https://catalog.example/admin/api/v1/federation/grants", nil)
	listRequest.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
	listResponse := httptest.NewRecorder()
	reloader.ServeHTTP(listResponse, listRequest)
	if listResponse.Code != http.StatusOK || !strings.Contains(listResponse.Body.String(), grant.ID) || strings.Contains(listResponse.Body.String(), "delegation_token") {
		t.Fatalf("owner grant list response = %d %s", listResponse.Code, listResponse.Body.String())
	}
}

// assertOwnerGrantRevoked asserts the grant revoke returns 204.
func assertOwnerGrantRevoked(t *testing.T, reloader *Reloader, grant modelconfig.OwnerGrant) {
	t.Helper()
	revokeRequest := httptest.NewRequest(http.MethodDelete, "https://catalog.example/admin/api/v1/federation/grants/"+grant.ID, nil)
	revokeRequest.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
	revokeRequest.Header.Set("Origin", "https://catalog.example")
	revokeRequest.Header.Set(adminCSRFHeader, "admin-csrf")
	revokeResponse := httptest.NewRecorder()
	reloader.ServeHTTP(revokeResponse, revokeRequest)
	if revokeResponse.Code != http.StatusNoContent {
		t.Fatalf("owner grant revoke = %d %s", revokeResponse.Code, revokeResponse.Body.String())
	}
}

// TestServeAdminPairing404AndInvalidRequest covers the default 404 response,
// invalid query/path rejection, and wrong-method fallthrough for all dispatch
// routes. No route handler is invoked; only serveAdminPairing and the dispatch
// default cases execute.
func TestServeAdminPairing404AndInvalidRequest(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := federation.OpenPairingStore(directory, "lab.example", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	audit := newTestAuditStore(t, "node-a")
	logger := discardLogger()
	auth, err := newAdminAuth(&config.ManagementUIConfig{
		IssuerURL:    "https://identity.example",
		ClientID:     "catalog",
		ClientSecret: strings.Repeat("c", 32),
		RedirectURL:  "https://catalog.example/admin/auth/callback",
		RoleGroups:   map[string][]string{"administer_federation": {"federation-admins"}},
	}, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	auth.sessions["admin-session"] = adminSession{subject: "operator", roles: []string{"administer_federation"}, csrf: "admin-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	reloader := &Reloader{logger: logger, adminAuth: auth, auditStore: audit}
	reloader.state.Store(&reloaderState{
		peer:         &config.PeerConfig{NodeID: "node-a", FederationID: "lab.example"},
		pairingStore: store,
	})

	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://catalog.example"+path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
		req.Header.Set("Origin", "https://catalog.example")
		req.Header.Set(adminCSRFHeader, "admin-csrf")
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		reloader.ServeHTTP(response, req)
		return response
	}

	// Unknown route returns 404 with Allow header.
	response := request(http.MethodGet, "/admin/api/v1/federation/unknown", "")
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown route status = %d body=%q", response.Code, response.Body.String())
	}
	allow := response.Header().Get("Allow")
	if !strings.Contains(allow, "GET") || !strings.Contains(allow, "POST") || !strings.Contains(allow, "DELETE") {
		t.Fatalf("missing Allow header: %q", allow)
	}

	// Invalid query string rejected before auth/CSRF.
	if response := request(http.MethodPost, "/admin/api/v1/federation/invitations?foo=bar", `{"node_id":"node-b"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("invalid query status = %d", response.Code)
	}

	// DELETE on the invitations collection is not a route; DELETE requires an ID.
	if response := request(http.MethodDelete, "/admin/api/v1/federation/invitations", ""); response.Code != http.StatusNotFound {
		t.Fatalf("DELETE invitations collection status = %d", response.Code)
	}

	// Wrong method for members (POST instead of GET) falls through to 404.
	if response := request(http.MethodPost, "/admin/api/v1/federation/members", ""); response.Code != http.StatusNotFound {
		t.Fatalf("POST members status = %d", response.Code)
	}

	// Wrong method for join (GET instead of POST) falls through to 404.
	if response := request(http.MethodGet, "/admin/api/v1/federation/join", ""); response.Code != http.StatusNotFound {
		t.Fatalf("GET join status = %d", response.Code)
	}

	// DELETE to collection endpoint (should be DELETE with /{id}) falls through to 404.
	if response := request(http.MethodDelete, "/admin/api/v1/federation/catalog-grants", ""); response.Code != http.StatusNotFound {
		t.Fatalf("DELETE catalog-grants status = %d", response.Code)
	}
	if response := request(http.MethodDelete, "/admin/api/v1/federation/grants", ""); response.Code != http.StatusNotFound {
		t.Fatalf("DELETE grants collection status = %d", response.Code)
	}
}

// TestAdminPairingInvalidPayloadAndContentType covers decodeAdminPairingJSON
// validation and input validation for invitation, catalog grant, inference
// grant, and owner grant create endpoints.
func TestAdminPairingInvalidPayloadAndContentType(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := federation.OpenPairingStore(directory, "lab.example", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.AddMember("node-b", strings.Repeat("a", 64), time.Now()); err != nil {
		t.Fatal(err)
	}
	audit := newTestAuditStore(t, "node-a")
	logger := discardLogger()
	auth, err := newAdminAuth(&config.ManagementUIConfig{
		IssuerURL:    "https://identity.example",
		ClientID:     "catalog",
		ClientSecret: strings.Repeat("c", 32),
		RedirectURL:  "https://catalog.example/admin/auth/callback",
		RoleGroups:   map[string][]string{"administer_federation": {"federation-admins"}},
	}, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	auth.sessions["admin-session"] = adminSession{subject: "operator", roles: []string{"administer_federation"}, csrf: "admin-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	reloader := &Reloader{logger: logger, adminAuth: auth, auditStore: audit}
	reloader.state.Store(&reloaderState{
		peer:         &config.PeerConfig{NodeID: "node-a", FederationID: "lab.example"},
		pairingStore: store,
	})

	post := func(path, contentType, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://catalog.example"+path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
		req.Header.Set("Origin", "https://catalog.example")
		req.Header.Set(adminCSRFHeader, "admin-csrf")
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		response := httptest.NewRecorder()
		reloader.ServeHTTP(response, req)
		return response
	}

	// Bad JSON body.
	if response := post("/admin/api/v1/federation/invitations", "application/json", `not json`); response.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON status = %d", response.Code)
	}

	// Wrong content type.
	if response := post("/admin/api/v1/federation/invitations", "text/plain", `{"node_id":"node-b"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("wrong content type status = %d", response.Code)
	}

	// Missing node_id.
	if response := post("/admin/api/v1/federation/invitations", "application/json", `{}`); response.Code != http.StatusBadRequest {
		t.Fatalf("missing node_id status = %d", response.Code)
	}

	// Empty node_id.
	if response := post("/admin/api/v1/federation/invitations", "application/json", `{"node_id":""}`); response.Code != http.StatusBadRequest {
		t.Fatalf("empty node_id status = %d", response.Code)
	}

	// Body too long (>4096).
	bigBody := strings.Repeat("a", 5000)
	if response := post("/admin/api/v1/federation/invitations", "application/json", bigBody); response.Code != http.StatusBadRequest {
		t.Fatalf("body too long status = %d", response.Code)
	}

	// Transfer-Encoding set.
	req := httptest.NewRequest(http.MethodPost, "https://catalog.example/admin/api/v1/federation/invitations", strings.NewReader(`{"node_id":"node-b"}`))
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
	req.Header.Set("Origin", "https://catalog.example")
	req.Header.Set(adminCSRFHeader, "admin-csrf")
	req.Header.Set("Content-Type", "application/json")
	req.TransferEncoding = []string{"chunked"}
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, req)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("transfer encoding status = %d", response.Code)
	}

	// Unknown fields are rejected by DisallowUnknownFields.
	if response := post("/admin/api/v1/federation/invitations", "application/json", `{"node_id":"node-b","unknown":"field"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("unknown fields status = %d", response.Code)
	}

	// Inference grant: missing both allow and route flags.
	if response := post("/admin/api/v1/federation/inference-grants", "application/json", `{"node_id":"node-b","allow_incoming_inference":false,"route_outgoing_inference":false}`); response.Code != http.StatusBadRequest {
		t.Fatalf("inference no flags status = %d", response.Code)
	}

	// Owner grant: missing confirmation.
	if response := post("/admin/api/v1/federation/grants", "application/json", `{"requester_node_id":"node-b","backend_id":"backend-a","model_ids":["model"],"expires_in":"24h","confirm_grant":false}`); response.Code != http.StatusBadRequest {
		t.Fatalf("owner grant missing confirmation status = %d", response.Code)
	}
}

type adminPairingStatusCase struct {
	method string
	path   string
	body   string
}

func sendAdminPairingTestRequest(reloader *Reloader, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "https://catalog.example"+path, strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
	if method != http.MethodGet {
		req.Header.Set("Origin", "https://catalog.example")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(adminCSRFHeader, "admin-csrf")
	}
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, req)
	return response
}

func assertAdminPairingStatusCases(t *testing.T, reloader *Reloader, expected int, cases ...adminPairingStatusCase) {
	t.Helper()
	for _, testCase := range cases {
		response := sendAdminPairingTestRequest(reloader, testCase.method, testCase.path, testCase.body)
		if response.Code != expected {
			t.Errorf("%s %s status = %d body=%q, want %d", testCase.method, testCase.path, response.Code, response.Body.String(), expected)
		}
	}
}

// TestAdminPairingStoreUnavailable covers nil state, unavailable stores, and a
// stopped reloader across read, create, and revoke routes.
func TestAdminPairingStoreUnavailable(t *testing.T) {
	audit := newTestAuditStore(t, "node-a")
	logger := discardLogger()
	auth, err := newAdminAuth(&config.ManagementUIConfig{
		IssuerURL:    "https://identity.example",
		ClientID:     "catalog",
		ClientSecret: strings.Repeat("c", 32),
		RedirectURL:  "https://catalog.example/admin/auth/callback",
		RoleGroups:   map[string][]string{"administer_federation": {"federation-admins"}},
	}, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	auth.sessions["admin-session"] = adminSession{subject: "operator", roles: []string{"administer_federation"}, csrf: "admin-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	reloader := &Reloader{logger: logger, adminAuth: auth, auditStore: audit}

	// Nil state: every store-dependent handler returns 503.
	reloader.state.Store(nil)
	assertAdminPairingStatusCases(t, reloader, http.StatusServiceUnavailable,
		adminPairingStatusCase{http.MethodGet, "/admin/api/v1/federation/members", ""},
		adminPairingStatusCase{http.MethodGet, "/admin/api/v1/federation/invitations", ""},
		adminPairingStatusCase{http.MethodGet, "/admin/api/v1/federation/catalog-grants", ""},
		adminPairingStatusCase{http.MethodGet, "/admin/api/v1/federation/inference-grants", ""},
		adminPairingStatusCase{http.MethodGet, "/admin/api/v1/federation/grants", ""},
		adminPairingStatusCase{http.MethodPost, "/admin/api/v1/federation/invitations", `{"node_id":"node-b"}`},
		adminPairingStatusCase{http.MethodPost, "/admin/api/v1/federation/catalog-grants", `{"node_id":"node-b"}`},
		adminPairingStatusCase{http.MethodPost, "/admin/api/v1/federation/inference-grants", `{"node_id":"node-b","allow_incoming_inference":true,"route_outgoing_inference":true}`},
		adminPairingStatusCase{http.MethodPost, "/admin/api/v1/federation/grants", `{"requester_node_id":"node-b","backend_id":"backend-a","model_ids":["model"],"expires_in":"24h","confirm_grant":true}`},
	)

	// A valid peer config without a pairing store remains unavailable.
	reloader.state.Store(&reloaderState{peer: &config.PeerConfig{NodeID: "node-a", FederationID: "lab.example"}})
	assertAdminPairingStatusCases(t, reloader, http.StatusServiceUnavailable,
		adminPairingStatusCase{http.MethodGet, "/admin/api/v1/federation/members", ""},
	)

	// Every mutation route rejects a stopped reloader.
	reloader.stopped = true
	assertAdminPairingStatusCases(t, reloader, http.StatusServiceUnavailable,
		adminPairingStatusCase{http.MethodPost, "/admin/api/v1/federation/invitations", `{"node_id":"node-b"}`},
		adminPairingStatusCase{http.MethodPost, "/admin/api/v1/federation/catalog-grants", `{"node_id":"node-b"}`},
		adminPairingStatusCase{http.MethodPost, "/admin/api/v1/federation/inference-grants", `{"node_id":"node-b","allow_incoming_inference":true,"route_outgoing_inference":true}`},
		adminPairingStatusCase{http.MethodPost, "/admin/api/v1/federation/grants", `{"requester_node_id":"node-b","backend_id":"backend-a","model_ids":["model"],"expires_in":"24h","confirm_grant":true}`},
		adminPairingStatusCase{http.MethodDelete, "/admin/api/v1/federation/catalog-grants/node-b", ""},
		adminPairingStatusCase{http.MethodDelete, "/admin/api/v1/federation/inference-grants/node-b", ""},
		adminPairingStatusCase{http.MethodDelete, "/admin/api/v1/federation/members/node-b", ""},
		adminPairingStatusCase{http.MethodDelete, "/admin/api/v1/federation/invitations/node-b", ""},
		adminPairingStatusCase{http.MethodDelete, "/admin/api/v1/federation/grants/" + strings.Repeat("a", 32), ""},
	)
}

// TestRevokeNonExistentGrant covers the 404 paths for revoking resources that
// do not exist in the store, and the 400 path for invalid owner grant IDs.
func TestRevokeNonExistentGrant(t *testing.T) {
	root := t.TempDir()
	membershipDir := filepath.Join(root, "membership")
	catalogGrantDir := filepath.Join(root, "catalog-grants")
	ownerGrantDir := filepath.Join(root, "owner-grants")
	if err := os.Mkdir(membershipDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(catalogGrantDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ownerGrantDir, 0o700); err != nil {
		t.Fatal(err)
	}
	members, err := federation.OpenPairingStore(membershipDir, "lab.example", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer members.Close()
	grants, err := federation.OpenCatalogGrantStore(catalogGrantDir, "lab.example", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer grants.Close()
	audit := newTestAuditStore(t, "node-a")
	logger := discardLogger()
	auth, err := newAdminAuth(&config.ManagementUIConfig{
		IssuerURL:    "https://identity.example",
		ClientID:     "catalog",
		ClientSecret: strings.Repeat("c", 32),
		RedirectURL:  "https://catalog.example/admin/auth/callback",
		RoleGroups:   map[string][]string{"administer_federation": {"federation-admins"}},
	}, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	auth.sessions["admin-session"] = adminSession{subject: "operator", roles: []string{"administer_federation"}, csrf: "admin-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	reloader := &Reloader{logger: logger, adminAuth: auth, auditStore: audit}
	reloader.state.Store(&reloaderState{
		peer:              &config.PeerConfig{NodeID: "node-a", FederationID: "lab.example"},
		pairingStore:      members,
		catalogGrantStore: grants,
		management:        &config.ManagementConfig{DelegatedStore: &config.DelegatedStoreConfig{GrantDirectory: ownerGrantDir}},
		auditStore:        audit,
	})

	request := func(method, path, session, csrf, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://catalog.example"+path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: session})
		if method != http.MethodGet {
			req.Header.Set("Origin", "https://catalog.example")
			req.Header.Set("Content-Type", "application/json")
			if csrf != "" {
				req.Header.Set(adminCSRFHeader, csrf)
			}
		}
		response := httptest.NewRecorder()
		reloader.ServeHTTP(response, req)
		return response
	}

	// Revoke catalog grant for non-existent node -> 404.
	if response := request(http.MethodDelete, "/admin/api/v1/federation/catalog-grants/nonexistent", "admin-session", "admin-csrf", ""); response.Code != http.StatusNotFound {
		t.Fatalf("revoke nonexistent catalog grant status = %d", response.Code)
	}

	// Revoke inference grant for non-existent node -> 404.
	if response := request(http.MethodDelete, "/admin/api/v1/federation/inference-grants/nonexistent", "admin-session", "admin-csrf", ""); response.Code != http.StatusNotFound {
		t.Fatalf("revoke nonexistent inference grant status = %d", response.Code)
	}

	// Remove member that does not exist -> 404.
	if response := request(http.MethodDelete, "/admin/api/v1/federation/members/nonexistent", "admin-session", "admin-csrf", ""); response.Code != http.StatusNotFound {
		t.Fatalf("remove nonexistent member status = %d", response.Code)
	}

	// Remove invitation that does not exist -> 404.
	if response := request(http.MethodDelete, "/admin/api/v1/federation/invitations/nonexistent", "admin-session", "admin-csrf", ""); response.Code != http.StatusNotFound {
		t.Fatalf("remove nonexistent invitation status = %d", response.Code)
	}

	// Revoke owner grant with invalid ID -> 400.
	if response := request(http.MethodDelete, "/admin/api/v1/federation/grants/invalid-id", "admin-session", "admin-csrf", ""); response.Code != http.StatusBadRequest {
		t.Fatalf("revoke invalid owner grant ID status = %d", response.Code)
	}

	// Revoke owner grant for non-existent grant -> 404.
	if response := request(http.MethodDelete, "/admin/api/v1/federation/grants/"+strings.Repeat("a", 32), "admin-session", "admin-csrf", ""); response.Code != http.StatusNotFound {
		t.Fatalf("revoke nonexistent owner grant status = %d body=%q", response.Code, response.Body.String())
	}
}

// TestDuplicateInvitationRejected covers the store rejecting a second active
// invitation for the same node.
func TestDuplicateInvitationRejected(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := federation.OpenPairingStore(directory, "lab.example", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	audit := newTestAuditStore(t, "node-a")
	logger := discardLogger()
	auth, err := newAdminAuth(&config.ManagementUIConfig{
		IssuerURL:    "https://identity.example",
		ClientID:     "catalog",
		ClientSecret: strings.Repeat("c", 32),
		RedirectURL:  "https://catalog.example/admin/auth/callback",
		RoleGroups:   map[string][]string{"administer_federation": {"federation-admins"}},
	}, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	auth.sessions["admin-session"] = adminSession{subject: "operator", roles: []string{"administer_federation"}, csrf: "admin-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	reloader := &Reloader{logger: logger, adminAuth: auth, auditStore: audit}
	reloader.state.Store(&reloaderState{
		peer:         &config.PeerConfig{NodeID: "node-a", FederationID: "lab.example"},
		pairingStore: store,
	})

	createInvitation := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://catalog.example/admin/api/v1/federation/invitations", strings.NewReader(`{"node_id":"node-b"}`))
		req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "admin-session"})
		req.Header.Set("Origin", "https://catalog.example")
		req.Header.Set(adminCSRFHeader, "admin-csrf")
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		reloader.ServeHTTP(response, req)
		return response
	}
	if response := createInvitation(); response.Code != http.StatusCreated {
		t.Fatalf("first invitation status = %d %s", response.Code, response.Body.String())
	}
	if response := createInvitation(); response.Code != http.StatusBadRequest {
		t.Fatalf("duplicate invitation status = %d %s", response.Code, response.Body.String())
	}
}

// TestConfiguredPairingJoinOrigin covers the origin-matching helper used by the
// join handler to approve or reject web pairing origins.
func TestConfiguredPairingJoinOrigin(t *testing.T) {
	// Exact match.
	if origin, ok := configuredPairingJoinOrigin([]string{"https://peer.example"}, "https://peer.example"); !ok || origin != "https://peer.example" {
		t.Fatalf("exact match = %q, %v", origin, ok)
	}

	// Submitted URL with trailing slash matches configured origin without.
	if origin, ok := configuredPairingJoinOrigin([]string{"https://peer.example"}, "https://peer.example/"); !ok || origin != "https://peer.example" {
		t.Fatalf("trailing slash submitted = %q, %v", origin, ok)
	}

	// Configured origin with trailing slash matches submitted URL without.
	if origin, ok := configuredPairingJoinOrigin([]string{"https://peer.example/"}, "https://peer.example"); !ok || origin != "https://peer.example/" {
		t.Fatalf("configured trailing slash = %q, %v", origin, ok)
	}

	// No match for unconfigured origin.
	if _, ok := configuredPairingJoinOrigin([]string{"https://peer.example"}, "https://other.example"); ok {
		t.Fatal("unexpected match for unconfigured origin")
	}

	// Empty origins list never matches.
	if _, ok := configuredPairingJoinOrigin([]string{}, "https://peer.example"); ok {
		t.Fatal("unexpected match with empty origins")
	}

	// Empty submitted URL never matches.
	if _, ok := configuredPairingJoinOrigin([]string{"https://peer.example"}, ""); ok {
		t.Fatal("unexpected match with empty submitted URL")
	}
}

// TestFindOwnerGrantMetadata covers the pure metadata lookup helper.
func TestFindOwnerGrantMetadata(t *testing.T) {
	grants := []modelconfig.OwnerGrant{
		{ID: "grant-1", TargetID: "target-a", ModelIDs: []string{"model"}},
		{ID: "grant-2", TargetID: "target-b", ModelIDs: []string{"model-1", "model-2"}},
		{ID: "grant-3", TargetID: "target-c"},
	}

	// Grant found with exactly one model returns that model ID.
	targetID, modelID := findOwnerGrantMetadata(grants, "grant-1")
	if targetID != "target-a" || modelID != "model" {
		t.Fatalf("single model metadata = %q, %q", targetID, modelID)
	}

	// Grant found with multiple models returns blank model ID.
	targetID, modelID = findOwnerGrantMetadata(grants, "grant-2")
	if targetID != "target-b" || modelID != "" {
		t.Fatalf("multiple models metadata = %q, %q", targetID, modelID)
	}

	// Grant found with no models returns blank model ID.
	targetID, modelID = findOwnerGrantMetadata(grants, "grant-3")
	if targetID != "target-c" || modelID != "" {
		t.Fatalf("no models metadata = %q, %q", targetID, modelID)
	}

	// Grant not found returns blank values.
	targetID, modelID = findOwnerGrantMetadata(grants, "nonexistent")
	if targetID != "" || modelID != "" {
		t.Fatalf("not found metadata = %q, %q", targetID, modelID)
	}

	// Empty list returns blank values.
	targetID, modelID = findOwnerGrantMetadata(nil, "grant-1")
	if targetID != "" || modelID != "" {
		t.Fatalf("empty list metadata = %q, %q", targetID, modelID)
	}
}

// TestRandomOwnerGrantID covers random owner grant ID generation.
func TestRandomOwnerGrantID(t *testing.T) {
	id1, err := randomOwnerGrantID()
	if err != nil {
		t.Fatalf("random owner grant ID error = %v", err)
	}
	if len(id1) != 32 {
		t.Fatalf("random owner grant ID length = %d", len(id1))
	}
	for _, c := range id1 {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			t.Fatalf("random owner grant ID not hex: %q", id1)
		}
	}

	// IDs are unique across calls.
	id2, err := randomOwnerGrantID()
	if err != nil {
		t.Fatalf("random owner grant ID error = %v", err)
	}
	if id1 == id2 {
		t.Fatal("random owner grant IDs are not unique")
	}
}

// TestValidateOwnerGrantRequest covers all validation paths for owner grant
// create requests: confirmation, node IDs, model count, and expiry lifetime.
func TestValidateOwnerGrantRequest(t *testing.T) {
	invalidRequests := []struct {
		name string
		body string
	}{
		{"missing confirmation", `{"requester_node_id":"node-b","backend_id":"backend-a","model_ids":["model"],"expires_in":"24h","confirm_grant":false}`},
		{"invalid requester node ID", `{"requester_node_id":"invalid!","backend_id":"backend-a","model_ids":["model"],"expires_in":"24h","confirm_grant":true}`},
		{"invalid backend ID", `{"requester_node_id":"node-b","backend_id":"invalid!","model_ids":["model"],"expires_in":"24h","confirm_grant":true}`},
		{"empty model IDs", `{"requester_node_id":"node-b","backend_id":"backend-a","model_ids":[],"expires_in":"24h","confirm_grant":true}`},
		{"invalid expiry", `{"requester_node_id":"node-b","backend_id":"backend-a","model_ids":["model"],"expires_in":"invalid","confirm_grant":true}`},
		{"expiry too short", `{"requester_node_id":"node-b","backend_id":"backend-a","model_ids":["model"],"expires_in":"1m","confirm_grant":true}`},
		{"expiry too long", `{"requester_node_id":"node-b","backend_id":"backend-a","model_ids":["model"],"expires_in":"100d","confirm_grant":true}`},
	}
	for _, testCase := range invalidRequests {
		t.Run(testCase.name, func(t *testing.T) {
			assertOwnerGrantRequestRejected(t, testCase.body)
		})
	}

	manyModels := make([]string, 0, modelconfig.MaxOwnerGrantModels+1)
	for i := 0; i < modelconfig.MaxOwnerGrantModels+1; i++ {
		manyModels = append(manyModels, fmt.Sprintf("model-%d", i))
	}
	modelIDsBytes, err := json.Marshal(manyModels)
	if err != nil {
		t.Fatal(err)
	}
	assertOwnerGrantRequestRejected(t, fmt.Sprintf(
		`{"requester_node_id":"node-b","backend_id":"backend-a","model_ids":%s,"expires_in":"24h","confirm_grant":true}`,
		modelIDsBytes,
	))

	response, input, lifetime, ok := validateOwnerGrantRequestBody(
		`{"requester_node_id":"node-b","backend_id":"backend-a","model_ids":["model"],"expires_in":"24h","confirm_grant":true}`,
	)
	if !ok {
		t.Fatalf("valid request rejected: status=%d body=%q", response.Code, response.Body.String())
	}
	if input.RequesterNodeID != "node-b" || input.BackendID != "backend-a" || len(input.ModelIDs) != 1 || input.ModelIDs[0] != "model" {
		t.Fatalf("parsed request = %+v", input)
	}
	if lifetime != 24*time.Hour {
		t.Fatalf("lifetime = %v", lifetime)
	}
}

func validateOwnerGrantRequestBody(body string) (*httptest.ResponseRecorder, *ownerGrantCreateRequest, time.Duration, bool) {
	req := httptest.NewRequest(http.MethodPost, "https://catalog.example/admin/api/v1/federation/grants", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	input, lifetime, ok := validateOwnerGrantRequest(response, req)
	return response, input, lifetime, ok
}

func assertOwnerGrantRequestRejected(t *testing.T, body string) {
	t.Helper()
	response, _, _, ok := validateOwnerGrantRequestBody(body)
	if ok || response.Code != http.StatusBadRequest {
		t.Fatalf("invalid owner grant request = %v, status=%d body=%q", ok, response.Code, response.Body.String())
	}
}

// TestAuthorizeOwnerGrantTarget covers all authorization paths: stopped state,
// store unavailable, non-local backend, missing manage_settings ceiling,
// unpaired requester, and missing management target.
func TestAuthorizeOwnerGrantTarget(t *testing.T) {
	root := t.TempDir()
	membershipDir := filepath.Join(root, "membership")
	grantDir := filepath.Join(root, "grants")
	targetDir := filepath.Join(root, "target")
	for _, directory := range []string{membershipDir, grantDir, targetDir} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(targetDir, "config.yaml"), []byte("models:\n  model:\n    cmd: llama-server -c 1024\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := federation.OpenPairingStore(membershipDir, "lab.example", "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.AddMember("node-b", strings.Repeat("b", 64), time.Now()); err != nil {
		t.Fatal(err)
	}
	audit := newTestAuditStore(t, "owner")
	logger := discardLogger()
	auth, err := newAdminAuth(&config.ManagementUIConfig{
		IssuerURL:    "https://identity.example",
		ClientID:     "catalog",
		ClientSecret: strings.Repeat("c", 32),
		RedirectURL:  "https://catalog.example/admin/auth/callback",
		RoleGroups:   map[string][]string{"administer_federation": {"federation-admins"}},
	}, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	auth.sessions["admin-session"] = adminSession{subject: "operator", roles: []string{"administer_federation"}, csrf: "admin-csrf", lastSeen: time.Now(), expiresAt: time.Now().Add(time.Hour)}
	management := &config.ManagementConfig{
		Targets:        map[string]config.ManagementTarget{"target-a": {Directory: targetDir, Filename: "config.yaml"}},
		DelegatedStore: &config.DelegatedStoreConfig{GrantDirectory: grantDir},
	}
	peer := &config.PeerConfig{
		NodeID:            "owner",
		FederationID:      "lab.example",
		LocalBackends:     []string{"backend-a"},
		ManagementTargets: map[string]string{"backend-a": "target-a"},
		Peers:             map[string]config.PeerGrant{"node-b": {Token: strings.Repeat("b", 32), ManageSettings: true}},
	}
	reloader := &Reloader{logger: logger, adminAuth: auth, auditStore: audit}
	reloader.state.Store(&reloaderState{
		peer:         peer,
		management:   management,
		pairingStore: store,
		auditStore:   audit,
	})

	req := httptest.NewRequest(http.MethodPost, "https://catalog.example/admin/api/v1/federation/grants", nil)
	req.Header.Set("Content-Type", "application/json")
	grantReq := &ownerGrantCreateRequest{RequesterNodeID: "node-b", BackendID: "backend-a"}
	response := httptest.NewRecorder()

	// Stopped reloader.
	reloader.stopped = true
	if _, _, _, _, ok := reloader.authorizeOwnerGrantTarget(response, grantReq); ok {
		t.Fatal("stopped reloader should not authorize")
	}
	reloader.stopped = false

	// Nil management (store unavailable).
	reloader.state.Store(&reloaderState{peer: peer, pairingStore: store, auditStore: audit})
	if _, _, _, _, ok := reloader.authorizeOwnerGrantTarget(response, grantReq); ok {
		t.Fatal("nil management should not authorize")
	}

	// Backend not locally owned.
	reloader.state.Store(&reloaderState{
		peer: &config.PeerConfig{
			NodeID:            "owner",
			FederationID:      "lab.example",
			LocalBackends:     []string{"other-backend"},
			ManagementTargets: map[string]string{"backend-a": "target-a"},
			Peers:             map[string]config.PeerGrant{"node-b": {Token: strings.Repeat("b", 32), ManageSettings: true}},
		},
		management:   management,
		pairingStore: store,
		auditStore:   audit,
	})
	if _, _, _, _, ok := reloader.authorizeOwnerGrantTarget(response, grantReq); ok {
		t.Fatal("non-local backend should not authorize")
	}

	// Requester has no manage_settings ceiling.
	reloader.state.Store(&reloaderState{
		peer: &config.PeerConfig{
			NodeID:            "owner",
			FederationID:      "lab.example",
			LocalBackends:     []string{"backend-a"},
			ManagementTargets: map[string]string{"backend-a": "target-a"},
			Peers:             map[string]config.PeerGrant{"node-b": {Token: strings.Repeat("b", 32), ManageSettings: false}},
		},
		management:   management,
		pairingStore: store,
		auditStore:   audit,
	})
	if _, _, _, _, ok := reloader.authorizeOwnerGrantTarget(response, grantReq); ok {
		t.Fatal("no manage_settings should not authorize")
	}

	// Requester is not a paired identity.
	if err := store.RemoveMember("node-b", time.Now()); err != nil {
		t.Fatal(err)
	}
	reloader.state.Store(&reloaderState{
		peer: &config.PeerConfig{
			NodeID:            "owner",
			FederationID:      "lab.example",
			LocalBackends:     []string{"backend-a"},
			ManagementTargets: map[string]string{"backend-a": "target-a"},
			Peers:             map[string]config.PeerGrant{"node-b": {Token: strings.Repeat("b", 32), ManageSettings: true}},
		},
		management:   management,
		pairingStore: store,
		auditStore:   audit,
	})
	if _, _, _, _, ok := reloader.authorizeOwnerGrantTarget(response, grantReq); ok {
		t.Fatal("unpaired requester should not authorize")
	}
	if _, err := store.AddMember("node-b", strings.Repeat("a", 64), time.Now()); err != nil {
		t.Fatal(err)
	}

	// No local management target for the backend.
	reloader.state.Store(&reloaderState{
		peer: &config.PeerConfig{
			NodeID:            "owner",
			FederationID:      "lab.example",
			LocalBackends:     []string{"backend-a"},
			ManagementTargets: map[string]string{"backend-a": "target-a"},
			Peers:             map[string]config.PeerGrant{"node-b": {Token: strings.Repeat("b", 32), ManageSettings: true}},
		},
		management: &config.ManagementConfig{
			Targets:        map[string]config.ManagementTarget{},
			DelegatedStore: &config.DelegatedStoreConfig{GrantDirectory: grantDir},
		},
		pairingStore: store,
		auditStore:   audit,
	})
	if _, _, _, _, ok := reloader.authorizeOwnerGrantTarget(response, grantReq); ok {
		t.Fatal("no management target should not authorize")
	}

	// Valid authorization.
	reloader.state.Store(&reloaderState{
		peer:         peer,
		management:   management,
		pairingStore: store,
		auditStore:   audit,
	})
	targetID, dir, gotTargetDir, gotTargetFile, ok := reloader.authorizeOwnerGrantTarget(response, grantReq)
	if !ok || targetID != "target-a" || dir != grantDir || gotTargetDir != targetDir || gotTargetFile != "config.yaml" {
		t.Fatalf("valid authorization = %q, %q, %q, %q, %v", targetID, dir, gotTargetDir, gotTargetFile, ok)
	}
}

// TestValidateOwnerGrantModels covers model ID validation: invalid model ID,
// duplicate model ID, and model not safely manageable on the target.
func TestValidateOwnerGrantModels(t *testing.T) {
	root := t.TempDir()
	targetDir := filepath.Join(root, "target")
	if err := os.Mkdir(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "config.yaml"), []byte("models:\n  model:\n    cmd: llama-server -c 1024\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Valid model passes.
	response := httptest.NewRecorder()
	if !validateOwnerGrantModels(response, targetDir, "config.yaml", "target-a", []string{"model"}) {
		t.Fatal("valid model should pass")
	}
	// Invalid model ID.
	response = httptest.NewRecorder()
	if validateOwnerGrantModels(response, targetDir, "config.yaml", "target-a", []string{"invalid!"}) {
		t.Fatal("invalid model ID should fail")
	}
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid model ID status = %d", response.Code)
	}

	// Empty model ID.
	response = httptest.NewRecorder()
	if validateOwnerGrantModels(response, targetDir, "config.yaml", "target-a", []string{""}) {
		t.Fatal("empty model ID should fail")
	}
	if response.Code != http.StatusBadRequest {
		t.Fatalf("empty model ID status = %d", response.Code)
	}

	// Duplicate model ID.
	response = httptest.NewRecorder()
	if validateOwnerGrantModels(response, targetDir, "config.yaml", "target-a", []string{"model", "model"}) {
		t.Fatal("duplicate model ID should fail")
	}
	if response.Code != http.StatusBadRequest {
		t.Fatalf("duplicate model ID status = %d", response.Code)
	}

	// Model not manageable on this target.
	response = httptest.NewRecorder()
	if validateOwnerGrantModels(response, targetDir, "config.yaml", "target-a", []string{"nonexistent"}) {
		t.Fatal("nonexistent model should fail")
	}
	if response.Code != http.StatusBadRequest {
		t.Fatalf("nonexistent model status = %d", response.Code)
	}
}
