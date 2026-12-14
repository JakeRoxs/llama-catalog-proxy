package proxy

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRouteRequestPreservesPrefixedBackendAlias(t *testing.T) {
	body := `{"model":"site-b/chat-alias","messages":[]}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h := &Handler{
		defaultBackend: "site-a",
		maxJSONBody:    1024,
		modelRoutes:    []route{{backendID: "site-b", prefix: "site-b/"}},
	}

	backend, rewritten, err := h.routeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if backend != "site-b" || !rewritten {
		t.Fatalf("route result = backend %q rewritten %v", backend, rewritten)
	}
	var routed struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(req.Body).Decode(&routed); err != nil {
		t.Fatal(err)
	}
	if routed.Model != "chat-alias" {
		t.Fatalf("upstream model = %q", routed.Model)
	}
}
