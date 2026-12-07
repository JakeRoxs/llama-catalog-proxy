package proxy

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/JakeRoxs/llama-catalog-proxy/internal/config"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/discovery"
	"github.com/JakeRoxs/llama-catalog-proxy/internal/identity"
)

const adminOnboardingPath = "/admin/api/v1/federation/onboarding"

const (
	// adminOnboardingDiscoveryTimeout is the fixed mDNS browse window for the
	// onboarding discovery endpoint. Candidates are untrusted hints only.
	adminOnboardingDiscoveryTimeout = 3 * time.Second
	// adminOnboardingDiscoveryTimeoutCeiling bounds any configured browse
	// window; discovery.Browse independently rejects values above this.
	adminOnboardingDiscoveryTimeoutCeiling = 30 * time.Second
)

// adminOnboardingDiscoverySlots caps concurrent onboarding discovery runs to a
// single in-flight browse so the admin endpoint cannot stack mDNS queries.
var adminOnboardingDiscoverySlots = make(chan struct{}, 1)

// serveAdminOnboarding handles the read-only federation onboarding BFF routes.
// Every route requires the administer_federation role and rejects query
// parameters so no interface or timeout can be injected through the request.
func (r *Reloader) serveAdminOnboarding(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if req.Method != http.MethodGet || req.URL.RawPath != "" || req.URL.ForceQuery || req.URL.RawQuery != "" {
		http.Error(w, "invalid onboarding request", http.StatusBadRequest)
		return
	}
	subject, ok := r.adminAuth.RequireRole(req, "administer_federation")
	if !ok {
		r.auditDeniedAdminRole(req)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	req = withAdminAuditPrincipal(req, subject, "administer_federation")
	if r.dispatchOnboardingRoutes(w, req) {
		return
	}
	w.Header().Set("Allow", "GET")
	http.NotFound(w, req)
}

// dispatchOnboardingRoutes routes onboarding subpaths. It returns true when a
// route was handled; the caller is responsible for the 404 default.
func (r *Reloader) dispatchOnboardingRoutes(w http.ResponseWriter, req *http.Request) bool {
	switch {
	case req.URL.Path == adminOnboardingPath+"/discovery" && req.Method == http.MethodGet:
		r.serveAdminOnboardingDiscovery(w, req)
		return true
	case strings.HasPrefix(req.URL.Path, adminOnboardingPath+"/plan/") && req.Method == http.MethodGet:
		r.serveAdminOnboardingPlan(w, req, strings.TrimPrefix(req.URL.Path, adminOnboardingPath+"/plan/"))
		return true
	default:
		return false
	}
}

// serveAdminOnboardingDiscovery returns bounded, explicitly untrusted mDNS
// candidates for onboarding. Settings come exclusively from the loaded peer
// configuration; the request contributes nothing beyond authentication. It
// never pairs, grants, or refreshes peers.
func (r *Reloader) serveAdminOnboardingDiscovery(w http.ResponseWriter, req *http.Request) {
	r.serveAdminOnboardingDiscoveryWithBrowse(w, req, discovery.Browse)
}

func (r *Reloader) serveAdminOnboardingDiscoveryWithBrowse(w http.ResponseWriter, req *http.Request,
	browse func(context.Context, discovery.Settings, time.Duration) (discovery.CandidateResult, error)) {
	state := r.state.Load()
	if state == nil || state.peer == nil || state.peer.Discovery == nil || !state.peer.Discovery.Enabled ||
		state.peer.FederationID == "" || len(state.peer.FederationID) > 241 || !identity.ValidNodeID(state.peer.NodeID) {
		// Fail closed: discovery requires a fully configured federation identity.
		http.Error(w, "peer discovery unavailable", http.StatusServiceUnavailable)
		return
	}
	select {
	case adminOnboardingDiscoverySlots <- struct{}{}:
		defer func() { <-adminOnboardingDiscoverySlots }()
	default:
		http.Error(w, "peer discovery busy", http.StatusServiceUnavailable)
		return
	}
	transaction, err := r.beginAdminAudit(req, "federation.onboarding.discovery", state.peer.NodeID, "", "")
	if err != nil {
		http.Error(w, errAuditStoreUnavailable, http.StatusServiceUnavailable)
		return
	}
	timeout := min(adminOnboardingDiscoveryTimeout, adminOnboardingDiscoveryTimeoutCeiling)
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	defer cancel()
	candidates, err := browse(ctx, discovery.Settings{
		NodeID: state.peer.NodeID, FederationID: state.peer.FederationID,
		Interface: state.peer.Discovery.Interface, AdvertiseURL: state.peer.Discovery.AdvertiseURL,
	}, timeout)
	if !r.finishAdminMutation(w, transaction, err, state.peer.NodeID, "", "") {
		return
	}
	if err != nil {
		http.Error(w, "peer discovery unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(r.logger, w, http.StatusOK, map[string]any{
		"state": "available", "untrusted": true, "truncated": candidates.Truncated,
		"candidates": candidates.Candidates,
	})
}

// serveAdminOnboardingPlan returns the redacted handoff summary for one
// configured peer. Unknown or malformed peer IDs fail closed; the response
// mirrors `peer config plan` scope/direction/configured flags without any
// endpoint URL, token, or certificate-path value.
func (r *Reloader) serveAdminOnboardingPlan(w http.ResponseWriter, req *http.Request, nodeID string) {
	if strings.Contains(nodeID, "/") || !identity.ValidNodeID(nodeID) {
		http.Error(w, errInvalidNodeID, http.StatusBadRequest)
		return
	}
	state := r.state.Load()
	if state == nil || state.peer == nil {
		http.Error(w, errPairingUnavailable, http.StatusServiceUnavailable)
		return
	}
	grant, known := state.peer.Peers[nodeID]
	if !known || nodeID == state.peer.NodeID {
		http.Error(w, "peer not found", http.StatusNotFound)
		return
	}
	transaction, err := r.beginAdminAudit(req, "federation.onboarding.plan", nodeID, "", "")
	if err != nil {
		http.Error(w, errAuditStoreUnavailable, http.StatusServiceUnavailable)
		return
	}
	plan := newAdminPeerHandoffPlan(nodeID, grant, state.peer.NodeID)
	if !r.finishAdminMutation(w, transaction, nil, nodeID, "", "") {
		return
	}
	writeJSON(r.logger, w, http.StatusOK, map[string]any{"state": "available", "plan": plan})
}

// adminPeerHandoffPlan is the secret-free per-peer summary. It carries only
// scope names, direction, and configured flags; token values, URLs, and
// CA/CRL paths never appear.
type adminPeerHandoffPlan struct {
	NodeID                    string   `json:"node_id"`
	Direction                 string   `json:"direction"`
	InboundScopes             []string `json:"inbound_scopes"`
	OutboundScopes            []string `json:"outbound_scopes"`
	OutboundURLConfigured     bool     `json:"outbound_url_configured"`
	InboundTokenConfigured    bool     `json:"inbound_token_configured"`
	OutboundTokenConfigured   bool     `json:"outbound_token_configured"`
	OutboundCATrustConfigured bool     `json:"outbound_ca_trust_configured"`
	OutboundCRLConfigured     bool     `json:"outbound_crl_configured"`
	Handoff                   []string `json:"handoff"`
}

// newAdminPeerHandoffPlan mirrors the CLI peer config plan for a single peer
// grant. nodeID is the peer's identity (the map key); localNodeID builds the
// conditional handoff messages.
func newAdminPeerHandoffPlan(nodeID string, grant config.PeerGrant, localNodeID string) adminPeerHandoffPlan {
	return adminPeerHandoffPlan{
		NodeID:                    nodeID,
		OutboundURLConfigured:     grant.URL != "",
		InboundTokenConfigured:    grant.Token != "",
		OutboundTokenConfigured:   grant.OutboundToken != "",
		OutboundCATrustConfigured: grant.CAFile != "",
		OutboundCRLConfigured:     grant.CRLFile != "",
		InboundScopes:             adminPeerInboundScopes(grant),
		OutboundScopes:            adminPeerOutboundScopes(grant),
		Direction:                 adminPeerDirection(grant),
		Handoff:                   adminPeerHandoff(grant, localNodeID),
	}
}

// adminPeerInboundScopes returns the inbound scope list in canonical order:
// configured capability scopes first, then path_access when any path access
// entries are present.
func adminPeerInboundScopes(grant config.PeerGrant) []string {
	scopes := make([]string, 0, 5)
	scopes = appendAdminPeerScope(scopes, grant.CatalogRead, "catalog_read")
	scopes = appendAdminPeerScope(scopes, grant.DiagnosticsRead, "diagnostics_read")
	scopes = appendAdminPeerScope(scopes, grant.Inference, "inference")
	scopes = appendAdminPeerScope(scopes, grant.ManageSettings, "manage_settings")
	if len(grant.PathAccess) > 0 {
		scopes = append(scopes, "path_access")
	}
	return scopes
}

// adminPeerOutboundScopes returns the outbound scope list in canonical order:
// configured route scopes first, then route_paths when any route paths are
// present.
func adminPeerOutboundScopes(grant config.PeerGrant) []string {
	scopes := make([]string, 0, 4)
	scopes = appendAdminPeerScope(scopes, grant.RouteInference, "route_inference")
	scopes = appendAdminPeerScope(scopes, grant.RouteManagement, "route_management")
	if len(grant.RoutePaths) > 0 {
		scopes = append(scopes, "route_paths")
	}
	return scopes
}

// adminPeerDirection returns the peer coupling direction: bidirectional when
// both a URL and a token are configured, outbound when only a URL, inbound
// when only a token, and unconfigured otherwise.
func adminPeerDirection(grant config.PeerGrant) string {
	switch {
	case grant.URL != "" && grant.Token != "":
		return "bidirectional"
	case grant.URL != "":
		return "outbound"
	case grant.Token != "":
		return "inbound"
	default:
		return "unconfigured"
	}
}

// adminPeerHandoff returns the conditional handoff messages in canonical
// order: inbound-token match, outbound-token match, bidirectional token
// confirmation, and the trust verification reminder. Messages reference
// configuration key names only, never values.
func adminPeerHandoff(grant config.PeerGrant, localNodeID string) []string {
	handoff := make([]string, 0, 3)
	if grant.Token != "" {
		handoff = append(handoff,
			"remote peers."+localNodeID+".outbound_token must match this node's inbound token; provide this node's HTTPS peer URL out of band")
	}
	if grant.URL != "" {
		handoff = append(handoff,
			"remote peers."+localNodeID+".token must match this node's outbound token")
	}
	if grant.URL != "" && grant.Token != "" {
		handoff = append(handoff,
			"bidirectional operation requires two distinct tokens, one per direction; confirm the remote grant independently")
	}
	handoff = append(handoff,
		"pairing membership does not grant these scopes; verify trust, firewall reachability, and remote authorization separately")
	return handoff
}

func appendAdminPeerScope(scopes []string, enabled bool, name string) []string {
	if enabled {
		return append(scopes, name)
	}
	return scopes
}
