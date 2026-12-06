package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/auditlog"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/modelconfig"
)

const macroSecretSentinel = "sk-literal-macro-secret"

func setupMacroMetadataReloader(t *testing.T) (*Reloader, *auditlog.Store) {
	t.Helper()
	logger := discardLogger()
	auth, err := newAdminAuth(&config.ManagementUIConfig{
		IssuerURL: "https://identity.example", ClientID: "catalog", ClientSecret: strings.Repeat("c", 32),
		RedirectURL: "https://catalog.example/admin/auth/callback",
		RoleGroups:  map[string][]string{"view": {"viewers"}, "configure_models": {"model-operators"}},
	}, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	auth.sessions["viewer"] = adminSession{subject: "viewer", roles: []string{"view"}, csrf: "viewer-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	auth.sessions["operator"] = adminSession{subject: "operator", roles: []string{"configure_models"}, csrf: "operator-csrf", lastSeen: now, expiresAt: now.Add(time.Hour)}
	audit := newTestAuditStore(t, "node-a")
	directory := t.TempDir()
	source := "macros:\n" +
		"  secret: '" + macroSecretSentinel + "'\n" +
		"  token: '${env.HIDDEN_TOKEN}'\n" +
		"logLevel: '${secret}'\n" +
		"models:\n" +
		"  model-a:\n" +
		"    macros:\n" +
		"      secret: 'override-secret-value'\n" +
		"    cmd: 'server ${secret}'\n"
	if err := os.WriteFile(filepath.Join(directory, "config.yaml"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	reloader := &Reloader{logger: logger, adminAuth: auth, auditStore: audit, managementSlots: make(chan struct{}, 1)}
	reloader.state.Store(&reloaderState{
		peer:       &config.PeerConfig{NodeID: "node-a"},
		management: &config.ManagementConfig{Targets: map[string]config.ManagementTarget{"target-a": {Directory: directory, Filename: "config.yaml"}}},
	})
	return reloader, audit
}

func macroMetadataRequest(session, csrf, target string) *http.Request {
	body := `{"target_id":"` + target + `","model_id":"model-a"}`
	req := httptest.NewRequest(http.MethodPost, "https://catalog.example/admin/api/v1/management/settings/macros", strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: session})
	req.Header.Set("Origin", "https://catalog.example")
	req.Header.Set("Content-Type", "application/json")
	if csrf != "" {
		req.Header.Set(adminCSRFHeader, csrf)
	}
	return req
}

func TestAdminMacroMetadataRouteEnforcesRoleAndCSRF(t *testing.T) {
	reloader, _ := setupMacroMetadataReloader(t)
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, macroMetadataRequest("viewer", "viewer-csrf", "target-a"))
	if response.Code != http.StatusForbidden {
		t.Fatalf("view-only role status = %d", response.Code)
	}
	response = httptest.NewRecorder()
	reloader.ServeHTTP(response, macroMetadataRequest("operator", "", "target-a"))
	if response.Code != http.StatusForbidden {
		t.Fatalf("missing-CSRF status = %d", response.Code)
	}
	response = httptest.NewRecorder()
	reloader.ServeHTTP(response, macroMetadataRequest("operator", "wrong-csrf", "target-a"))
	if response.Code != http.StatusForbidden {
		t.Fatalf("incorrect-CSRF status = %d", response.Code)
	}
	hostileOrigin := macroMetadataRequest("operator", "operator-csrf", "target-a")
	hostileOrigin.Header.Set("Origin", "https://attacker.example")
	response = httptest.NewRecorder()
	reloader.ServeHTTP(response, hostileOrigin)
	if response.Code != http.StatusForbidden {
		t.Fatalf("hostile-origin status = %d", response.Code)
	}
}

func macroMetadataRequestWithBody(session, csrf, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "https://catalog.example/admin/api/v1/management/settings/macros", strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: session})
	req.Header.Set("Origin", "https://catalog.example")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(adminCSRFHeader, csrf)
	return req
}

func TestAdminMacroMetadataRouteRejectsInvalidInput(t *testing.T) {
	reloader, _ := setupMacroMetadataReloader(t)
	tests := []struct {
		name string
		req  *http.Request
	}{
		{"query string", func() *http.Request {
			req := macroMetadataRequest("operator", "operator-csrf", "target-a")
			req.URL.RawQuery = "target_id=target-a"
			return req
		}()},
		{"unknown field", macroMetadataRequestWithBody("operator", "operator-csrf", `{"target_id":"target-a","model_id":"model-a","extra":1}`)},
		{"missing fields", macroMetadataRequestWithBody("operator", "operator-csrf", `{"model_id":"model-a"}`)},
		{"wrong content type", func() *http.Request {
			req := macroMetadataRequestWithBody("operator", "operator-csrf", `{"target_id":"target-a","model_id":"model-a"}`)
			req.Header.Set("Content-Type", "text/plain")
			return req
		}()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			reloader.ServeHTTP(response, tc.req)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("invalid input status = %d body = %q", response.Code, response.Body.String())
			}
		})
	}
}

func TestAdminMacroMetadataRouteUnknownTarget(t *testing.T) {
	reloader, _ := setupMacroMetadataReloader(t)
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, macroMetadataRequest("operator", "operator-csrf", "not-configured"))
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown target status = %d", response.Code)
	}
}

func TestAdminMacroMetadataRouteFailsClosedWithoutAuditStore(t *testing.T) {
	reloader, _ := setupMacroMetadataReloader(t)
	reloader.auditStore = nil
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, macroMetadataRequest("operator", "operator-csrf", "target-a"))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("no audit store status = %d body = %q", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), auditStoreUnavailableMsg) {
		t.Fatalf("audit unavailability not reported: %q", response.Body.String())
	}
}

func TestAdminMacroMetadataRouteReturnsDependenciesAndUseSites(t *testing.T) {
	reloader, audit := setupMacroMetadataReloader(t)
	response := httptest.NewRecorder()
	reloader.ServeHTTP(response, macroMetadataRequest("operator", "operator-csrf", "target-a"))
	if response.Code != http.StatusOK {
		t.Fatalf("macro metadata status = %d body = %q", response.Code, response.Body.String())
	}
	body := response.Body.String()
	if strings.Contains(body, macroSecretSentinel) || strings.Contains(body, "override-secret-value") {
		t.Fatalf("declaration value leaked: %s", body)
	}
	var snapshot modelconfig.MacroMetadataSnapshot
	if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.TargetID != "target-a" || snapshot.ModelID != "model-a" ||
		snapshot.Coverage != modelconfig.MacroMetadataCoverageDependenciesAndUseSites || len(snapshot.Definitions) != 3 {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	if len(snapshot.Definitions[0].UseSites) != 1 ||
		snapshot.Definitions[0].UseSites[0].Scope != "global" ||
		snapshot.Definitions[0].UseSites[0].Path != "logLevel" {
		t.Fatalf("global macro use site mismatch: %+v", snapshot.Definitions[0].UseSites)
	}
	if len(snapshot.Definitions[2].UseSites) != 1 ||
		snapshot.Definitions[2].UseSites[0].Scope != "model" ||
		snapshot.Definitions[2].UseSites[0].Path != "cmd" {
		t.Fatalf("model macro use site mismatch: %+v", snapshot.Definitions[2].UseSites)
	}
	events, err := audit.ListRecent(20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Action == "settings.macro.read" && event.PrincipalType == "oidc" &&
			event.VerifiedUserSubject == "operator" && event.UserIdentityState == "verified_local" &&
			event.TargetID == "target-a" && event.ModelID == "model-a" && event.Outcome == "succeeded" {
			found = true
		}
	}
	if !found {
		t.Fatalf("settings.macro.read audit event missing: %+v", events)
	}
}
