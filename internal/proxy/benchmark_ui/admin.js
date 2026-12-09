const byId = (id) => document.getElementById(id);
let csrfToken = "";
let remoteOwner = null;
let remoteGrants = [];
let remoteGrant = null;
let remoteSnapshot = null;
let remotePreview = null;
let remoteSettings = null;
let remoteProposal = null;

async function adminApi(path, options = {}) {
  const response = await fetch(path, { credentials: "same-origin", cache: "no-store", ...options });
  if (!response.ok) {
    let errorMessage;
    if (response.status === 401) {
      errorMessage = "Sign-in required";
    } else if (response.status === 403) {
      errorMessage = "Permission denied";
    } else {
      errorMessage = `Request failed (${response.status})`;
    }
    const error = new Error(errorMessage);
    error.status = response.status;
    throw error;
  }
  if (response.status === 204) return null;
  return response.json();
}

function setNoticeState(elementID, message, isError) {
  const notice = byId(elementID);
  notice.textContent = message;
  notice.classList.toggle("notice-error", isError);
  notice.hidden = !message;
}

function pairingNotice(message, isError = false) {
  setNoticeState("pairing-notice", message, isError);
}

async function pairingRequest(path, method, body) {
  const resolvedMethod = method === undefined ? "GET" : method;
  const options = { method: resolvedMethod };
  if (resolvedMethod !== "GET") {
    options.headers = { "X-Llama-Catalog-CSRF": csrfToken };
    if (body !== undefined) {
      options.headers["Content-Type"] = "application/json";
      options.body = JSON.stringify(body);
    }
  }
  return adminApi(path, options);
}

function peerBadge(status) {
  const span = document.createElement("span");
  let peerStateClass = "";
  if (status === "fresh") {
    peerStateClass = "fresh";
  } else if (status === "stale") {
    peerStateClass = "stale";
  }
  span.className = `peer-state ${peerStateClass}`;
  const dot = document.createElement("span");
  dot.className = "dot";
  span.append(dot, document.createTextNode(status));
  return span;
}

function renderOverview(data) {
  byId("node-id").textContent = data.node_id || "standalone";
  byId("model-count").textContent = String(data.models.length);
  byId("peer-count").textContent = String(data.peers.length);
  byId("snapshot-at").textContent = new Date(data.updated_at).toLocaleTimeString();
  renderRequestSummary(data);
  renderModels(data.models);
  renderPeers(data.peers);
  renderFederationPolicy(data.federation_policy);
}

function renderRequestSummary(data) {
  const requestSummary = data.request_summary;
  const summaryAvailable = data.request_summary_state === "available" && requestSummary;
  byId("request-count").textContent = summaryAvailable ? String(requestSummary.count) : "Unknown";
  renderRequestSummaryState(summaryAvailable, data.request_summary_state);
  const duration = summaryAvailable ? requestSummary.duration_ms : null;
  byId("request-p50").textContent = duration && typeof duration.p50 === "number" ? `${Math.round(duration.p50)} ms` : "Unknown";
  byId("duration-samples").textContent = duration && typeof duration.sample_count === "number" ? `${duration.sample_count} samples` : "Sample count unknown";
  renderRequestOutcomes(data, summaryAvailable, requestSummary);
}

function renderRequestSummaryState(summaryAvailable, requestSummaryState) {
  if (summaryAvailable) {
    byId("request-summary-state").textContent = "Aggregated history";
  } else if (requestSummaryState === "not_configured") {
    byId("request-summary-state").textContent = "Diagnostics API not configured";
  } else {
    byId("request-summary-state").textContent = "Request history unavailable";
  }
}

function renderRequestOutcomes(data, summaryAvailable, requestSummary) {
  const outcomes = byId("request-outcomes");
  outcomes.replaceChildren();
  if (!summaryAvailable) {
    const unknown = document.createElement("p");
    unknown.className = "empty";
    unknown.textContent = data.request_summary_state === "not_configured" ? "Unknown until diagnostics API and bounded request history are enabled." : "Request history is unavailable.";
    outcomes.append(unknown);
  } else {
    const entries = Object.entries(requestSummary.outcomes || {}).sort(([a], [b]) => a.localeCompare(b));
    if (entries.length === 0) {
      const empty = document.createElement("p");
      empty.className = "empty";
      empty.textContent = "No requests recorded in this window.";
      outcomes.append(empty);
    } else {
      for (const [status, count] of entries) {
        const row = document.createElement("div");
        row.className = "outcome";
        const label = document.createElement("span");
        label.textContent = status;
        const value = document.createElement("strong");
        value.textContent = String(count);
        row.append(label, value);
        outcomes.append(row);
      }
    }
  }
}



function renderModels(models) {
  const container = byId("models");
  container.replaceChildren();
  byId("models-empty").hidden = models.length !== 0;
  for (const model of models) {
    const row = document.createElement("tr");
    const id = document.createElement("td");
    const owner = document.createElement("td");
    id.textContent = model.id;
    owner.textContent = model.owned_by || "unknown";
    row.append(id, owner);
    container.append(row);
  }
}

function renderPeers(peers) {
  const container = byId("peers");
  container.replaceChildren();
  byId("peers-empty").hidden = peers.length !== 0;
  for (const peer of peers) {
    const row = document.createElement("div");
    row.className = "peer";
    const name = document.createElement("span");
    name.className = "peer-name";
    name.textContent = peer.node_id;
    const evidence = document.createElement("span");
    evidence.className = "peer-meta";
    const scopes = (peer.configured_scopes || []).join(", ") || "none";
    evidence.textContent = `Identity ${peer.identity_state || "unknown"}; scopes ${peer.authorization_state || "unknown"} (${scopes}); model readiness ${peer.model_readiness_state || "unknown"}`;
    row.append(name, peerBadge(peer.status), evidence);
    container.append(row);
  }
}



function renderFederationPolicy(policy) {
  const state = byId("federation-policy-state");
  const rows = byId("federation-policy");
  rows.replaceChildren();
  if (!policy || policy.state === "not_configured") {
    state.textContent = "No federation CRL policy is configured.";
    return;
  }
  if (policy.state === "fresh") {
    state.textContent = "Configured CRLs are within their freshness limits; mTLS requests fail closed when they expire.";
  } else if (policy.state === "stale") {
    state.textContent = "A CRL is stale; affected mTLS requests are being rejected.";
  } else {
    state.textContent = "Federation CRL policy is unavailable.";
  }
  const addRow = (direction, entry) => {
    const row = document.createElement("tr");
    const directionCell = document.createElement("td");
    const statusCell = document.createElement("td");
    const updatedCell = document.createElement("td");
    const expiresCell = document.createElement("td");
    const ageCell = document.createElement("td");
    directionCell.textContent = direction;
    statusCell.textContent = entry.state;
    updatedCell.textContent = entry.updated_at ? new Date(entry.updated_at).toLocaleString() : "unknown";
    expiresCell.textContent = entry.expires_at ? new Date(entry.expires_at).toLocaleString() : "unknown";
    ageCell.textContent = entry.max_age_seconds < 3600 ? `${Math.round(entry.max_age_seconds / 60)} min` : `${Math.round(entry.max_age_seconds / 3600)} h`;
    row.append(directionCell, statusCell, updatedCell, expiresCell, ageCell);
    rows.append(row);
  };
  if (policy.client_crl) addRow("Inbound clients", policy.client_crl);
  for (const peer of policy.peer_crls || []) addRow(`Outbound: ${peer.node_id}`, peer);
}

function renderRecentRequests(data) {
  const list = byId("activity");
  list.replaceChildren();
  const state = byId("activity-state");
  if (data.state === "not_configured") {
    state.textContent = "Unknown until bounded request history is enabled.";
  } else if (data.state !== "available") {
    state.textContent = "Request history is unavailable.";
  } else if (data.events.length === 0) {
    state.textContent = "No requests recorded in this window.";
  } else {
    state.textContent = `${data.events.length} recent request records.`;
  }
  for (const event of data.events) {
    const row = document.createElement("tr");
    const time = document.createElement("td");
    const backend = document.createElement("td");
    const status = document.createElement("td");
    const duration = document.createElement("td");
    time.textContent = new Date(event.time).toLocaleTimeString();
    backend.textContent = event.backend_id;
    status.textContent = event.status || "unknown";
    duration.textContent = typeof event.duration_ms === "number" ? `${Math.round(event.duration_ms)} ms` : "unknown";
    row.append(time, backend, status, duration);
    list.append(row);
  }
}

// Panel-local failure state for the optional recent-requests call. It replaces
// any previously rendered rows so a failed refresh never shows stale activity.
function renderRecentRequestsUnavailable() {
  byId("activity").replaceChildren();
  byId("activity-state").textContent = "Recent requests unavailable.";
}

// Recent requests is optional: the dashboard must render overview and the
// remaining panels without waiting for it, and a rejection or a pending
// response must never fail the dashboard. Each loadDashboard assigns a
// generation; only the newest generation may render, so overlapping refreshes
// and post-signout stragglers are discarded.
let recentRequestsGeneration = 0;

async function loadRecentRequests(generation) {
  try {
    const data = await adminApi("/admin/api/v1/recent-requests");
    if (generation !== recentRequestsGeneration) return;
    renderRecentRequests(data);
  } catch {
    if (generation !== recentRequestsGeneration) return;
    renderRecentRequestsUnavailable();
  }
}

// Section navigation. Each admin view is a wrapper section with id
// `admin-view-<key>` plus a nav link `admin-nav-<key>` whose href is
// `#<key>`. Exactly one view is visible; the active link carries
// aria-current="page". Role gates mirror the per-panel gates and the
// backend contract: owner-review needs administer_federation, model-settings
// and ingestion need configure_models, and the remaining sections need the
// baseline view role. Empty, unknown, or unauthorized hashes fall back to
// overview. Navigation only toggles visibility; it never refetches, so
// back/forward, deep links, and bookmarks preserve form state.
const adminViewKeys = new Set(["overview", "requests", "federation", "owner-review", "model-settings", "ingestion"]);
const adminViewRoles = {
  overview: ["view"],
  requests: ["view"],
  federation: ["view"],
  "owner-review": ["administer_federation"],
  "model-settings": ["configure_models"],
  ingestion: ["configure_models"],
};
let adminViewRolesActive = [];

function adminViewAllowed(key, roles) {
  return (adminViewRoles[key] || []).every((role) => roles.includes(role));
}

function adminViewFromHash(roles) {
  const key = (location.hash || "").replace(/^#/, "");
  if (adminViewKeys.has(key) && adminViewAllowed(key, roles)) return key;
  return adminViewAllowed("overview", roles) ? "overview" : "";
}

function applyAdminViewNavigation() {
  const roles = adminViewRolesActive;
  const active = adminViewFromHash(roles);
  for (const key of adminViewKeys) {
    const link = byId(`admin-nav-${key}`);
    const view = byId(`admin-view-${key}`);
    link.hidden = !adminViewAllowed(key, roles);
    if (key === active) link.setAttribute("aria-current", "page");
    else link.removeAttribute("aria-current");
    view.hidden = key !== active;
  }
}

async function loadDashboard() {
  byId("load-error").hidden = true;
  recentRequestsGeneration += 1;
  const generation = recentRequestsGeneration;
  const session = await adminApi("/admin/api/v1/session");
  if (!session.roles.includes("view")) {
    adminViewRolesActive = [];
    byId("login-panel").hidden = true;
    byId("dashboard").hidden = true;
    byId("denied-panel").hidden = false;
    byId("csrf-logout").value = session.csrf_token;
    byId("csrf-signout").value = session.csrf_token;
    return;
  }
  byId("login-panel").hidden = true;
  byId("denied-panel").hidden = true;
  byId("dashboard").hidden = false;
  byId("signed-in-as").textContent = session.subject;
  csrfToken = session.csrf_token;
  byId("csrf-signout").value = session.csrf_token;
  adminViewRolesActive = session.roles;
  applyAdminViewNavigation();
  const overview = await adminApi("/admin/api/v1/overview");
  renderOverview(overview);
  void loadRecentRequests(generation);
  await loadPairing(session.roles);
  loadOwnerReview(session.roles);
  loadOnboarding(session.roles);
  loadRemoteSettings(session.roles);
}

async function loadPairing(roles) {
  const panel = byId("pairing-panel");
  const allowed = roles.includes("administer_federation");
  panel.hidden = !allowed;
  if (!allowed) return;
  try {
    const [members, invitations, grants, catalogGrants, inferenceGrants, audit] = await Promise.all([
      pairingRequest("/admin/api/v1/federation/members"),
      pairingRequest("/admin/api/v1/federation/invitations"),
      pairingRequest("/admin/api/v1/federation/grants").catch(() => null),
      pairingRequest("/admin/api/v1/federation/catalog-grants").catch(() => null),
      pairingRequest("/admin/api/v1/federation/inference-grants").catch(() => null),
      pairingRequest("/admin/api/v1/audit/events?limit=50").catch(() => null),
    ]);
    renderPairing(members, invitations, grants, catalogGrants, inferenceGrants, audit);
  } catch {
    pairingNotice("Pairing state is unavailable on this node.", true);
  }
}

// Owner-side delegated review panel: this node's local delegated store.
// Reviewing records that an unknown outcome was reviewed; it never resolves
// the outcome and never authorizes a retry or re-send.
let ownerReviewCandidates = [];
let ownerReviewChecked = [];
let ownerReviewOperation = null;

function loadOwnerReview(roles) {
  byId("owner-review-panel").hidden = !roles.includes("administer_federation");
}

function ownerReviewNotice(message, isError = false) {
  setNoticeState("owner-review-notice", message, isError);
}

// ownerReviewIDPattern accepts the opaque 32-character lowercase hex IDs used for
// proposals and operations. Anything else fails closed client-side so a
// malformed ID never reaches the server.
const ownerReviewIDPattern = /^[0-9a-f]{32}$/;

function ownerReviewIDs() {
  const proposalID = byId("owner-review-proposal-id").value.trim();
  const operationID = byId("owner-review-operation-id").value.trim();
  if (!ownerReviewIDPattern.test(proposalID) || !ownerReviewIDPattern.test(operationID)) {
    ownerReviewNotice("Proposal ID and operation ID must each be 32 lowercase hex characters.", true);
    return null;
  }
  return { proposalID, operationID };
}

function ownerReviewTime(value) {
  if (!value) return "unknown";
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "unknown" : date.toLocaleString();
}

async function loadOwnerReviewCandidates() {
  byId("owner-review-load").disabled = true;
  ownerReviewNotice("Loading expired orphan candidates…", false);
  try {
    const result = await pairingRequest("/admin/api/v1/management/owner/proposals");
    ownerReviewCandidates = result.eligible || [];
    renderOwnerReviewCandidates();
    ownerReviewNotice(ownerReviewCandidates.length === 0
      ? "No expired orphan reviews. Cleanup remains an explicit separate action."
      : `${ownerReviewCandidates.length} expired orphan candidate(s) loaded. Select and confirm explicitly; cleanup never retries a mutation.`, false);
  } catch {
    ownerReviewCandidates = [];
    renderOwnerReviewCandidates();
    ownerReviewNotice("Cleanup candidates are unavailable. Nothing was changed.", true);
  } finally {
    byId("owner-review-load").disabled = false;
  }
}

function renderOwnerReviewCandidates() {
  const rows = byId("owner-review-candidates");
  rows.replaceChildren();
  ownerReviewChecked = [];
  byId("owner-review-candidates-empty").hidden = ownerReviewCandidates.length !== 0;
  for (const candidate of ownerReviewCandidates) {
    const row = document.createElement("tr");
    const select = document.createElement("td");
    const checkbox = document.createElement("input");
    checkbox.type = "checkbox";
    select.append(checkbox);
    ownerReviewChecked.push({ candidate, checkbox });
    const cells = [
      candidate.proposal_id,
      candidate.requester_node_id,
      candidate.backend_id,
      candidate.model_id,
      ownerReviewTime(candidate.expires_at),
    ].map((value) => {
      const cell = document.createElement("td");
      cell.textContent = value;
      return cell;
    });
    row.append(select, ...cells);
    rows.append(row);
  }
  byId("owner-review-cleanup-confirm").checked = false;
}

async function cleanupOwnerReviewCandidates() {
  const selected = ownerReviewChecked.filter((entry) => entry.checkbox.checked).map((entry) => entry.candidate.proposal_id);
  if (selected.length === 0 || selected.some((id) => !ownerReviewIDPattern.test(id))) {
    ownerReviewNotice("Select at least one candidate with a valid proposal ID, then confirm.", true);
    return;
  }
  if (!byId("owner-review-cleanup-confirm").checked) {
    ownerReviewNotice("Explicit per-selection confirmation is required before cleanup.", true);
    return;
  }
  byId("owner-review-cleanup").disabled = true;
  let cleanupNotice;
  try {
    const result = await pairingRequest("/admin/api/v1/management/owner/proposals/cleanup", "POST", { proposal_ids: selected });
    const removed = (result.removed || []).filter((id) => typeof id === "string").length;
    cleanupNotice = [`Cleanup removed ${removed} of ${selected.length} selected expired orphan review(s). Nothing was retried or re-sent.`, false];
  } catch {
    cleanupNotice = ["Cleanup outcome may be unknown. Reload candidates before acting again; no retry was sent.", true];
  } finally {
    byId("owner-review-cleanup").disabled = false;
  }
  await loadOwnerReviewCandidates();
  ownerReviewNotice(...cleanupNotice);
}

function ownerReviewOperationPath(proposalID, operationID, suffix) {
  return `/admin/api/v1/management/owner/operations/${encodeURIComponent(proposalID)}/${encodeURIComponent(operationID)}${suffix || ""}`;
}

async function inspectOwnerReviewOperation() {
  const ids = ownerReviewIDs();
  if (!ids) return;
  ownerReviewNotice("Inspecting this exact operation; nothing is retried automatically.", false);
  try {
    const record = await pairingRequest(ownerReviewOperationPath(ids.proposalID, ids.operationID));
    ownerReviewOperation = record;
    renderOwnerReviewOperation();
    ownerReviewNotice(`Operation ${record.operation_id || "unknown"} loaded. The recorded outcome is ${record.outcome || "unknown"}; inspecting it sends no retry.`, false);
  } catch {
    ownerReviewOperation = null;
    byId("owner-review-operation").hidden = true;
    ownerReviewNotice("Operation lookup failed, its outcome is unknown, or the IDs do not match this owner node.", true);
  }
}

function renderOwnerReviewOperation() {
  const record = ownerReviewOperation;
  if (!record) return;
  byId("owner-review-operation").hidden = false;
  const reviewStatus = record.reviewed_at ? `recorded ${ownerReviewTime(record.reviewed_at)}` : "not reviewed";
  byId("owner-review-operation-title").textContent =
    `Operation ${record.operation_id || "unknown"} · proposal ${record.proposal_id || "unknown"} · outcome ${record.outcome || "unknown"} · ` +
    `review ${reviewStatus}`;
  const content = byId("owner-review-operation-content");
  content.replaceChildren();
  smallNoteParagraph(content, `Requester ${record.requester_node_id || "unknown"}; caller scope ${record.caller_scope || "unknown"}; backend ${record.backend_id || "unknown"}; target ${record.target_id || "unknown"}; model ${record.model_id || "unknown"}; review revision ${record.review_revision || "unknown"}.`);
  smallNoteParagraph(content, `Proposal expired ${ownerReviewTime(record.proposal_expires_at)}; accepted ${ownerReviewTime(record.accepted_at)}; finished ${record.finished_at ? ownerReviewTime(record.finished_at) : "not finished"}; reviewed ${record.reviewed_at ? ownerReviewTime(record.reviewed_at) : "not reviewed"}.`);
  // Review is offered only for an unknown, not-yet-reviewed outcome. It records
  // the review; it never resolves the outcome or enables a retry.
  const reviewable = record.outcome === "unknown" && !record.reviewed_at;
  byId("owner-review-review-controls").hidden = !reviewable;
  byId("owner-review-ack-review").checked = false;
  byId("owner-review-ack-no-retry").checked = false;
}

async function reviewOwnerReviewOperation() {
  if (!ownerReviewOperation || byId("owner-review-review-controls").hidden) return;
  if (!byId("owner-review-ack-review").checked || !byId("owner-review-ack-no-retry").checked) {
    ownerReviewNotice("Both the review and the no-retry acknowledgements are required.", true);
    return;
  }
  byId("owner-review-submit").disabled = true;
  try {
    const record = await pairingRequest(ownerReviewOperationPath(ownerReviewOperation.proposal_id, ownerReviewOperation.operation_id, "/review"), "POST", {
      acknowledge_review: true, acknowledge_no_retry: true,
    });
    ownerReviewOperation = record;
    renderOwnerReviewOperation();
    ownerReviewNotice("Review recorded. The outcome remains unknown; this does not resolve it and no retry was sent.", false);
  } catch {
    ownerReviewNotice("Review outcome may be unknown. Inspect this operation again before acting; no retry was sent.", true);
  } finally {
    byId("owner-review-submit").disabled = false;
  }
}

// Federation onboarding panel: read-only discovery and handoff-plan guidance.
// Discovery candidates are untrusted mDNS hints; nothing here pairs, grants,
// or writes configuration. Manual PKI checkpoints stay outside this wizard.
let onboardingCandidates = [];
let onboardingSelected = null;

function loadOnboarding(roles) {
  byId("onboarding-panel").hidden = !roles.includes("administer_federation");
}

function onboardingNotice(message, isError = false) {
  setNoticeState("onboarding-notice", message, isError);
}

// onboardingNodeIDPattern mirrors identity.ValidNodeID so malformed IDs fail
// closed client-side and never reach the plan route.
const onboardingNodeIDPattern = /^[A-Za-z0-9._~-]{1,128}$/;

function onboardingAdvertisedURL(candidate) {
  if (typeof candidate.peer_url !== "string" || !candidate.peer_url) return "unknown";
  return typeof candidate.port === "number" ? `${candidate.peer_url}:${candidate.port}` : candidate.peer_url;
}

async function loadOnboardingDiscovery() {
  byId("onboarding-discover").disabled = true;
  onboardingNotice("Discovering peer candidates; results are untrusted hints only.", false);
  try {
    const result = await pairingRequest("/admin/api/v1/federation/onboarding/discovery");
    onboardingCandidates = (result.candidates || []).filter((candidate) => candidate && typeof candidate === "object");
    renderOnboardingCandidates();
    byId("onboarding-truncated").hidden = result.truncated !== true;
    onboardingNotice(onboardingCandidates.length === 0
      ? "No peer candidates discovered. This is not proof no peers exist; check discovery configuration."
      : `${onboardingCandidates.length} untrusted candidate(s) discovered. Select one deliberately before using it.`, result.truncated === true);
  } catch {
    onboardingCandidates = [];
    onboardingSelected = null;
    byId("onboarding-candidates").replaceChildren();
    byId("onboarding-candidates-empty").hidden = true;
    byId("onboarding-truncated").hidden = true;
    byId("onboarding-selection").hidden = true;
    onboardingNotice("Peer discovery is unavailable or busy. Nothing was changed.", true);
  } finally {
    byId("onboarding-discover").disabled = false;
  }
}

function renderOnboardingCandidates() {
  const rows = byId("onboarding-candidates");
  rows.replaceChildren();
  byId("onboarding-candidates-empty").hidden = onboardingCandidates.length !== 0;
  for (const candidate of onboardingCandidates) {
    const row = document.createElement("tr");
    const node = document.createElement("td");
    const federation = document.createElement("td");
    const url = document.createElement("td");
    const trust = document.createElement("td");
    const action = document.createElement("td");
    node.textContent = candidate.node_id;
    federation.textContent = candidate.federation_id;
    url.textContent = onboardingAdvertisedURL(candidate);
    const badge = document.createElement("span");
    badge.className = "peer-state";
    badge.textContent = "untrusted";
    trust.append(badge);
    const select = document.createElement("button");
    select.type = "button";
    select.className = "button quiet";
    select.textContent = "Select";
    select.addEventListener("click", () => selectOnboardingCandidate(candidate));
    action.append(select);
    row.append(node, federation, url, trust, action);
    rows.append(row);
  }
}

// selectOnboardingCandidate is the deliberate user selection gate: candidate
// data is only shown from the loaded discovery list, never from DOM state.
function selectOnboardingCandidate(candidate) {
  if (!candidate || !onboardingCandidates.includes(candidate)) return;
  onboardingSelected = candidate;
  byId("onboarding-selection").hidden = false;
  byId("onboarding-selection-summary").textContent =
    `Node ${candidate.node_id} in federation ${candidate.federation_id}; advertised URL ${onboardingAdvertisedURL(candidate)}. ` +
    "Not authenticated until mTLS pairing completes.";
}

function useOnboardingCandidateForPlan() {
  if (!onboardingSelected || typeof onboardingSelected.node_id !== "string") return;
  byId("onboarding-plan-node").value = onboardingSelected.node_id;
  onboardingNotice("Node ID copied into the handoff-plan form. Load the plan explicitly; nothing was paired or granted.", false);
}

function onboardingConfigured(value) {
  if (value === true) return "configured";
  if (value === false) return "not configured";
  return "unknown";
}

function renderOnboardingPlan(nodeID, plan) {
  byId("onboarding-plan").hidden = false;
  byId("onboarding-plan-title").textContent =
    `Peer ${plan.node_id || nodeID} · direction ${plan.direction || "unknown"}`;
  const content = byId("onboarding-plan-content");
  content.replaceChildren();
  smallNoteParagraph(content, `Inbound scopes: ${macroNameList(plan.inbound_scopes)}. Outbound scopes: ${macroNameList(plan.outbound_scopes)}.`);
  smallNoteParagraph(content,
    `Configured — outbound URL: ${onboardingConfigured(plan.outbound_url_configured)}; ` +
    `inbound token: ${onboardingConfigured(plan.inbound_token_configured)}; ` +
    `outbound token: ${onboardingConfigured(plan.outbound_token_configured)}; ` +
    `CA trust: ${onboardingConfigured(plan.outbound_ca_trust_configured)}; ` +
    `CRL: ${onboardingConfigured(plan.outbound_crl_configured)}.`);
  for (const message of Array.isArray(plan.handoff) ? plan.handoff : []) {
    if (typeof message === "string") smallNoteParagraph(content, message);
  }
  smallNoteParagraph(content, "Manual checkpoints outside this wizard: CA/CSR issuance, private-key generation and installation, CRL refresh, and remote service restart.");
}

async function loadOnboardingPlan() {
  const nodeID = byId("onboarding-plan-node").value.trim();
  byId("onboarding-plan").hidden = true;
  byId("onboarding-plan-content").replaceChildren();
  byId("onboarding-plan-missing").hidden = true;
  if (!onboardingNodeIDPattern.test(nodeID)) {
    onboardingNotice("A valid peer node ID is required (letters, digits, . _ ~ -, at most 128 characters).", true);
    return;
  }
  byId("onboarding-plan-load").disabled = true;
  try {
    const result = await pairingRequest(`/admin/api/v1/federation/onboarding/plan/${encodeURIComponent(nodeID)}`);
    renderOnboardingPlan(nodeID, result.plan || {});
    onboardingNotice(`Handoff plan for ${nodeID} loaded. It lists directions and scopes only; token values, endpoints, and certificate paths are never shown.`, false);
  } catch (error) {
    if (error.status === 404) {
      byId("onboarding-plan-missing").hidden = false;
      onboardingNotice("No handoff plan for this node yet. It becomes available after the peer configuration is prepared; plan data is never inferred.", true);
    } else {
      onboardingNotice("Handoff plan is unavailable for this node. Nothing was changed.", true);
    }
  } finally {
    byId("onboarding-plan-load").disabled = false;
  }
}

function loadRemoteSettings(roles) {
  const panel = byId("remote-settings-panel");
  panel.hidden = !roles.includes("configure_models");
  loadAB(roles);
  loadIngestion(roles);
  loadMacros(roles);
}

function loadAB(roles) {
  byId("ab-panel").hidden = !roles.includes("configure_models");
}

let abWorkflows = [];
let abSelectedID = "";

function abNotice(message, isError = false) {
  setNoticeState("ab-notice", message, isError);
}

function abSelectedState() {
  return abWorkflows.find((workflow) => workflow.workflow_id === abSelectedID) || null;
}

async function loadABWorkflows() {
  try {
    const result = await pairingRequest("/admin/api/v1/management/ab/workflows");
    abWorkflows = result.workflows || [];
    if (abSelectedID && !abWorkflows.some((workflow) => workflow.workflow_id === abSelectedID)) abSelectedID = "";
    renderABList();
    abNotice(abWorkflows.length === 0 ? "No A/B workflows recorded." : `${abWorkflows.length} workflow(s) loaded. Inspect one before acting; nothing is retried automatically.`, false);
  } catch {
    abNotice("A/B workflow state is unavailable. Nothing was changed.", true);
  }
}

function abPhaseLabel(state) {
  return state.review === "ok" ? state.phase : "needs_review";
}

// abAppliedOutcomeInspection reports why an applied workflow needs manual
// inspection: the recorded outcome must be "written" and a backup must exist
// before any confirm/restore/cancel action is offered. A non-written outcome
// (unknown or not_written) or a missing backup ID means zero actions.
function abAppliedOutcomeInspection(state) {
  const snapshot = state.snapshot || {};
  const outcome = state.outcome || snapshot.outcome || "";
  if (outcome !== "written") return `Applied outcome "${outcome || "unknown"}" is not a written configuration. Inspect the journal record before any action; nothing is retried automatically.`;
  if (!snapshot.backup_id) return "Applied outcome is written but no backup is recorded. Inspect the journal record before any action; nothing is retried automatically.";
  return null;
}

// abAllowedActions mirrors the backend phase guards so the UI only offers
// legal actions; needs_review (any non-ok review) offers none. An applied
// workflow additionally requires a written outcome with a recorded backup.
function abAllowedActions(state) {
  if (state?.review !== "ok") return [];
  switch (state.phase) {
    case "open": return ["propose", "cancel"];
    case "proposed": return ["apply", "cancel"];
    case "applied": return abAppliedOutcomeInspection(state) ? [] : ["confirm", "restore", "cancel"];
    case "confirmed": return ["measure", "restore", "cancel"];
    case "measured": return ["restore", "cancel"];
    default: return [];
  }
}

function renderABList() {
  const rows = byId("ab-workflows");
  rows.replaceChildren();
  byId("ab-workflows-empty").hidden = abWorkflows.length !== 0;
  for (const state of abWorkflows) {
    const row = document.createElement("tr");
    const id = document.createElement("td");
    const phase = document.createElement("td");
    const review = document.createElement("td");
    const inspect = document.createElement("button");
    id.textContent = state.workflow_id;
    phase.textContent = abPhaseLabel(state);
    review.textContent = state.review;
    inspect.type = "button";
    inspect.className = "button quiet";
    inspect.textContent = "Inspect";
    inspect.addEventListener("click", () => selectABWorkflow(state.workflow_id));
    const action = document.createElement("td");
    action.append(inspect);
    row.append(id, phase, review, action);
    rows.append(row);
  }
}

function selectABWorkflow(workflowID) {
  abSelectedID = workflowID;
  const state = abSelectedState();
  if (!state) {
    byId("ab-detail").hidden = true;
    return;
  }
  byId("ab-detail").hidden = false;
  renderABDetail(state);
}

function smallNoteParagraph(parent, text) {
  const p = document.createElement("p");
  p.className = "small-note";
  p.textContent = text;
  parent.append(p);
}

function renderABDetail(state) {
  byId("ab-detail-title").textContent = `${state.workflow_id} · phase ${abPhaseLabel(state)} · sequence ${state.sequence} · review ${state.review}`;
  const content = byId("ab-detail-content");
  content.replaceChildren();
  abRecordParagraphs(content, state.snapshot || {});
  abReviewParagraphs(content, state);
  renderABActionVisibility(state);
}

function abRecordParagraphs(content, snapshot) {
  if (snapshot.target_id || snapshot.model_id) {
    smallNoteParagraph(content, `Bound identity (immutable): target ${snapshot.target_id || "unknown"}, model ${snapshot.model_id || "unknown"}. Proposals reuse this binding.`);
  }
  if (snapshot.comparison_id) smallNoteParagraph(content, `Comparison: ${snapshot.comparison_id}. Each variant is confirmed independently.`);
  if (snapshot.proposal_id) smallNoteParagraph(content, `Proposal: ${snapshot.proposal_id}; revision ${snapshot.revision || "unknown"}.`);
  if (snapshot.backup_id) smallNoteParagraph(content, `Backup: ${snapshot.backup_id}.`);
  if (snapshot.outcome) smallNoteParagraph(content, `Recorded configuration outcome: ${snapshot.outcome}.`);
  if (snapshot.restore_outcome) smallNoteParagraph(content, `Recorded restore outcome: ${snapshot.restore_outcome}.`);
  if (snapshot.activation) {
    const confirmedAt = snapshot.operator_confirmed_at ? ` at ${new Date(snapshot.operator_confirmed_at).toLocaleString()}` : "";
    smallNoteParagraph(content, `Activation: ${snapshot.activation}${confirmedAt}. Operator confirmation is not verification; effective runtime settings remain unknown.`);
  }
  if (snapshot.baseline_run_id) smallNoteParagraph(content, `Baseline run: ${snapshot.baseline_run_id}.`);
  if (snapshot.candidate_run_id) smallNoteParagraph(content, `Candidate run: ${snapshot.candidate_run_id}.`);
  abVariantDiffTable(content, snapshot.variant_diff || []);
  for (const limitation of snapshot.limitations || []) smallNoteParagraph(content, limitation);
}

function abVariantDiffTable(content, diff) {
  if (diff.length === 0) return;
  smallNoteParagraph(content, "Variant diff (configured values, not runtime verification):");
  const tableEl = document.createElement("table");
  const head = document.createElement("tr");
  for (const label of ["Setting", "Before", "After"]) {
    const th = document.createElement("th");
    th.textContent = label;
    head.append(th);
  }
  tableEl.append(head);
  for (const change of diff) {
    const row = document.createElement("tr");
    for (const value of [change.setting, change.before, change.after]) {
      const cell = document.createElement("td");
      cell.textContent = value;
      row.append(cell);
    }
    tableEl.append(row);
  }
  const wrap = document.createElement("div");
  wrap.className = "table-wrap";
  wrap.append(tableEl);
  content.append(wrap);
}

function abReviewParagraphs(content, state) {
  if (state.review !== "ok") {
    smallNoteParagraph(content, "This workflow requires review. Inspect the journal record before any action; no action is retried automatically.");
  }
  if (state.phase === "needs_review") {
    smallNoteParagraph(content, "Stop and inspect: this workflow is in needs_review with outcome " + (state.outcome || state.snapshot?.outcome || "unknown") + ". No action is offered and nothing is retried automatically; review the journal record before proceeding.");
  }
  if (state.phase === "applied") {
    const inspection = abAppliedOutcomeInspection(state);
    if (inspection) smallNoteParagraph(content, inspection);
  }
}

function renderABActionVisibility(state) {
  const allowed = abAllowedActions(state);
  byId("ab-propose-form").hidden = !allowed.includes("propose");
  byId("ab-apply-controls").hidden = !allowed.includes("apply");
  byId("ab-confirm-controls").hidden = !allowed.includes("confirm");
  byId("ab-measure-controls").hidden = !allowed.includes("measure");
  byId("ab-restore-controls").hidden = !allowed.includes("restore");
  byId("ab-cancel").hidden = !allowed.includes("cancel");
  for (const id of ["ab-ack-review", "ab-ack-disruption", "ab-ack-exclusive", "ab-confirm-check", "ab-restore-review", "ab-restore-disruption", "ab-restore-exclusive"]) byId(id).checked = false;
  byId("ab-apply").disabled = false;
  byId("ab-restore").disabled = false;
}

// abFlashAttnValues / abCacheTypeValues mirror the backend enum validators
// exactly (case-sensitive). Anything else fails closed.
const abFlashAttnValues = new Set(["on", "off", "auto"]);
const abCacheTypeValues = new Set(["f32", "f16", "bf16", "q8_0", "q4_0", "q4_1", "iq4_nl", "q5_0", "q5_1"]);

function abEnumSetting(inputID, allowedValues, message) {
  const value = byId(inputID).value;
  if (!value) return null;
  if (!allowedValues.has(value)) throw new Error(message);
  return value;
}

function abIntSetting(inputID, min, max, label) {
  const text = byId(inputID).value.trim();
  if (!text) return null;
  if (!/^-?\d+$/.test(text)) throw new Error(`${label} must be an integer.`);
  const value = Number(text);
  if (!Number.isSafeInteger(value) || value < min || value > max) throw new Error(`${label} must be between ${min} and ${max}.`);
  return value;
}

// abSettingsFromForm builds the typed settings body. Only supported keys are
// serialized, only set values are included, and GPU offload symbols (auto/all)
// are passed through as exact strings — never coerced to numbers.
function abSettingsFromForm() {
  const settings = {};
  for (const [inputID, property, min, max, label] of [
    ["ab-setting-context", "context_size", 0, 2147483647, "Context size"],
    ["ab-setting-fit-context", "fit_context", 0, 2147483647, "Fit context"],
    ["ab-setting-fit-target", "fit_target", 0, 2147483647, "Fit target"],
    ["ab-setting-cache-ram", "cache_ram", -1, 2147483647, "Cache RAM"],
    ["ab-setting-batch", "batch", 1, 4096, "Batch size"],
    ["ab-setting-ubatch", "ubatch", 1, 4096, "Ubatch size"],
  ]) {
    const value = abIntSetting(inputID, min, max, label);
    if (value !== null) settings[property] = value;
  }
  abParallelSetting(settings);
  abFitSetting(settings);
  const flashAttn = abEnumSetting("ab-setting-flash-attn", abFlashAttnValues, "Flash attention must be on, off, or auto.");
  if (flashAttn !== null) settings.flash_attn = flashAttn;
  const cacheTypeK = abEnumSetting("ab-setting-cache-type-k", abCacheTypeValues, "Unsupported cache type K.");
  if (cacheTypeK !== null) settings.cache_type_k = cacheTypeK;
  const cacheTypeV = abEnumSetting("ab-setting-cache-type-v", abCacheTypeValues, "Unsupported cache type V.");
  if (cacheTypeV !== null) settings.cache_type_v = cacheTypeV;
  abGpuOffloadSetting(settings);
  if (Object.keys(settings).length === 0) throw new Error("Set at least one supported setting.");
  return settings;
}

function abParallelSetting(settings) {
  const parallel = abIntSetting("ab-setting-parallel", -1, 2147483647, "Parallel slots");
  if (parallel === null) return;
  if (parallel !== -1 && parallel < 1) throw new Error("Parallel slots must be -1 (auto) or at least 1.");
  settings.parallel = parallel;
}

function abFitSetting(settings) {
  const fit = byId("ab-setting-fit").value;
  if (fit === "on") settings.fit = true;
  if (fit === "off") settings.fit = false;
}

function abGpuOffloadSetting(settings) {
  const gpuOffload = byId("ab-setting-gpu-offload").value.trim();
  if (!gpuOffload) return;
  if (gpuOffload === "auto" || gpuOffload === "all") {
    settings.gpu_offload = gpuOffload;
    return;
  }
  settings.gpu_offload = abIntSetting2(gpuOffload, "GPU offload", -1, 2147483647);
}

function abIntSetting2(text, label, min, max) {
  if (!/^-?\d+$/.test(text)) throw new Error(`${label} must be auto, all, or an integer.`);
  const value = Number(text);
  if (!Number.isSafeInteger(value) || value < min || value > max) throw new Error(`${label} must be -1 or more (at most 2147483647).`);
  return text;
}

async function abActionRequest(state, action, body) {
  return pairingRequest(`/admin/api/v1/management/ab/workflows/${encodeURIComponent(state.workflow_id)}/${action}`, "POST", body);
}

// finishABAction reloads workflow state, re-selects the acting workflow, and
// reports the outcome; every A/B action ends with this exact sequence.
async function finishABAction(state, outcome) {
  await loadABWorkflows();
  selectABWorkflow(state.workflow_id);
  abNotice(...outcome);
}

async function createABWorkflow(event) {
  event.preventDefault();
  const body = {
    target_id: byId("ab-target").value.trim(),
    model_id: byId("ab-model").value.trim(),
  };
  const comparison = byId("ab-comparison").value.trim();
  // The backend only accepts the exact pattern abc-[0-9a-f]{32}; fail closed
  // client-side so a malformed ID never reaches the server.
  if (comparison && !/^abc-[0-9a-f]{32}$/.test(comparison)) {
    abNotice("Comparison ID must match abc- followed by 32 lowercase hex characters.", true);
    return;
  }
  if (comparison) body.comparison_id = comparison;
  try {
    await pairingRequest("/admin/api/v1/management/ab/workflows", "POST", body);
    byId("ab-target").value = "";
    byId("ab-model").value = "";
    byId("ab-comparison").value = "";
    abNotice("Workflow created in the open phase. Load A/B state to inspect it.", false);
  } catch {
    abNotice("Workflow creation failed or its outcome is unknown. Load A/B state before retrying.", true);
  }
  await loadABWorkflows();
}

async function proposeABSettings(event) {
  event.preventDefault();
  const state = abSelectedState();
  if (!state) return;
  const snapshot = state.snapshot || {};
  // The propose body reuses the workflow's persisted identity; editable DOM
  // fields are never trusted for target/model.
  if (!snapshot.target_id || !snapshot.model_id) {
    abNotice("Workflow identity (target/model) is not persisted in the snapshot. Inspect the workflow before proposing.", true);
    return;
  }
  let settings;
  try {
    settings = abSettingsFromForm();
  } catch (error) {
    abNotice(error.message, true);
    return;
  }
  let outcome = null;
  try {
    await abActionRequest(state, "propose", {
      target_id: snapshot.target_id,
      model_id: snapshot.model_id,
      settings,
    });
    outcome = ["Typed change proposed. Inspect the workflow again and review the diff before applying.", false];
  } catch {
    outcome = ["Proposal failed or its outcome is unknown. Inspect the workflow state before retrying.", true];
  }
  await finishABAction(state, outcome);
}

function requireABWorkflowAcknowledgments(prefix, action) {
  const acknowledged = ["review", "disruption", "exclusive"]
    .every((name) => byId(`${prefix}-${name}`).checked);
  if (!acknowledged) {
    abNotice(`All three ${action} acknowledgments are required.`, true);
  }
  return acknowledged;
}

async function applyABWorkflow() {
  const state = abSelectedState();
  if (!state || !abAllowedActions(state).includes("apply")) return;
  if (!requireABWorkflowAcknowledgments("ab-ack", "apply")) return;
  byId("ab-apply").disabled = true;
  let outcome = null;
  try {
    const result = await abActionRequest(state, "apply", {
      acknowledge_review: true, acknowledge_disruption: true, acknowledge_exclusive_window: true,
    });
    if (result.outcome === "written") {
      outcome = ["Applied. This is not proof of runtime effectiveness; confirm the activation separately.", false];
    } else {
      outcome = [`Apply outcome: ${result.outcome}. Inspect this workflow before any retry; no retry was sent.`, true];
    }
  } catch {
    outcome = ["Apply outcome may be unknown. Inspect this workflow before any retry; no retry was sent.", true];
  }
  await finishABAction(state, outcome);
}

async function confirmABWorkflow() {
  const state = abSelectedState();
  if (!state || !abAllowedActions(state).includes("confirm")) return;
  if (!byId("ab-confirm-check").checked) {
    abNotice("Explicit activation confirmation is required.", true);
    return;
  }
  let outcome = null;
  try {
    await abActionRequest(state, "confirm", { confirm_activation: true });
    outcome = ["Activation recorded as operator confirmed. Effective runtime settings remain unknown.", false];
  } catch {
    outcome = ["Confirmation outcome may be unknown. Inspect this workflow before retrying.", true];
  }
  await finishABAction(state, outcome);
}

async function measureABWorkflow() {
  const state = abSelectedState();
  if (!state || !abAllowedActions(state).includes("measure")) return;
  const baseline = byId("ab-baseline-run").value.trim();
  const candidate = byId("ab-candidate-run").value.trim();
  if (!baseline || !candidate) {
    abNotice("Both run IDs are required.", true);
    return;
  }
  let outcome = null;
  try {
    await abActionRequest(state, "measure", { baseline_run_id: baseline, candidate_run_id: candidate });
    outcome = ["Measurement recorded against existing run reports. No benchmark jobs were launched.", false];
  } catch {
    outcome = ["Measurement could not be recorded. Inspect the workflow state before retrying.", true];
  }
  await finishABAction(state, outcome);
}

async function restoreABWorkflow() {
  const state = abSelectedState();
  if (!state || !abAllowedActions(state).includes("restore")) return;
  if (!requireABWorkflowAcknowledgments("ab-restore", "restore")) return;
  byId("ab-restore").disabled = true;
  let outcome = null;
  try {
    const result = await abActionRequest(state, "restore", {
      acknowledge_review: true, acknowledge_disruption: true, acknowledge_exclusive_window: true,
    });
    if (result.restore_outcome === "written") {
      outcome = ["Restored. Inspect the workflow to confirm completion.", false];
    } else {
      outcome = [`Restore outcome: ${result.restore_outcome}. The workflow may need review; no retry was sent.`, true];
    }
  } catch {
    outcome = ["Restore outcome may be unknown. Inspect this workflow before any retry; no retry was sent.", true];
  }
  await finishABAction(state, outcome);
}

async function cancelABWorkflow() {
  const state = abSelectedState();
  if (!state || !abAllowedActions(state).includes("cancel")) return;
  let outcome = null;
  try {
    await abActionRequest(state, "cancel", {});
    outcome = ["Workflow canceled.", false];
  } catch {
    outcome = ["Cancel outcome may be unknown. Inspect the workflow state before retrying.", true];
  }
  await finishABAction(state, outcome);
}

function loadIngestion(roles) {
  byId("ingestion-panel").hidden = !roles.includes("configure_models");
}

function ingestionNotice(message, isError = false) {
  setNoticeState("ingestion-notice", message, isError);
}

let ingestionCurrentJob = null;
let ingestionPreviewResult = null;
let ingestionPreviewRequest = null;
let ingestionProposal = null;

async function loadIngestionRecords() {
  try {
    const result = await pairingRequest("/admin/api/v1/management/ingestion/records");
    renderIngestionRecords(result.records || []);
    ingestionNotice("Ingestion records loaded. Records are historical evidence, not current artifact state; nothing was retried.", false);
  } catch {
    ingestionNotice("Ingestion records are unavailable. Nothing was changed.", true);
  }
}

function renderIngestionRecords(records) {
  const rows = byId("ingestion-records");
  rows.replaceChildren();
  byId("ingestion-records-empty").hidden = records.length !== 0;
  for (const record of records) {
    const job = record.job || {};
    const row = document.createElement("tr");
    const id = document.createElement("td");
    const state = document.createElement("td");
    const review = document.createElement("td");
    const acknowledged = document.createElement("td");
    const action = document.createElement("td");
    id.textContent = job.id || "unknown";
    state.textContent = job.state || "unknown";
    review.textContent = record.review_required ? "review required" : "clear";
    acknowledged.textContent = record.acknowledged ? "acknowledged" : "not acknowledged";
    const codes = (job.error_codes || []).join(", ");
    if (codes) state.textContent = `${job.state || "unknown"} (${codes})`;
    if (record.review_required && !record.acknowledged) {
      const ack = document.createElement("button");
      ack.type = "button";
      ack.className = "button quiet";
      ack.textContent = "Acknowledge";
      ack.addEventListener("click", () => acknowledgeIngestionRecord(job.id));
      action.append(ack);
    }
    row.append(id, state, review, acknowledged, action);
    rows.append(row);
  }
}

async function acknowledgeIngestionRecord(recordID) {
  if (!recordID) return;
  if (!byId("ingestion-ack-uncertain").checked) {
    ingestionNotice("Explicit acknowledgment of the uncertain or interrupted outcome is required.", true);
    return;
  }
  try {
    await pairingRequest(`/admin/api/v1/management/ingestion/records/${encodeURIComponent(recordID)}/acknowledge`, "POST", { acknowledge_uncertain_outcome: true });
    byId("ingestion-ack-uncertain").checked = false;
    ingestionNotice("Record acknowledged. Inspect the record list again before starting a new job; nothing was retried.", false);
    await loadIngestionRecords();
  } catch {
    ingestionNotice("Acknowledgment outcome may be unknown. Inspect the record before retrying; no retry was sent.", true);
  }
}

// ingestionJobBody maps the explicit existing-file policy to the exact backend
// body and fails closed when a required authorization is missing. Adoption
// carries the filename only; URL, repository, and revision are stripped.
function ingestionJobBody() {
  const filename = byId("ingestion-filename").value.trim();
  const policy = byId("ingestion-policy").value;
  if (!filename) throw new Error("A GGUF filename is required.");
  const body = {
    source: ingestionJobSource(filename, policy), existing_file: policy,
    allow_download: false, allow_adoption: false, acknowledge_unverified_source: false,
    allow_replacement: false, acknowledge_exclusive_window: false,
  };
  if (policy === "reject") {
    ingestionRejectPolicy(body);
  } else if (policy === "replace") {
    ingestionReplacePolicy(body);
  } else if (policy === "adopt") {
    ingestionAdoptPolicy(body);
  } else {
    throw new Error("An explicit existing-file policy is required.");
  }
  return body;
}

function ingestionJobSource(filename, policy) {
  const source = { filename };
  if (policy === "adopt") return source;
  const url = byId("ingestion-url").value.trim();
  const repository = byId("ingestion-repository").value.trim();
  const revision = byId("ingestion-revision").value.trim();
  if (!url && !repository) throw new Error("Provide an artifact URL or a repository for the download.");
  if (url) source.url = url;
  if (repository) source.repository = repository;
  if (revision) source.revision = revision;
  return source;
}

function ingestionRejectPolicy(body) {
  if (!byId("ingestion-allow-download").checked) throw new Error("Download authorization is required for the reject policy.");
  body.allow_download = true;
}

function ingestionReplacePolicy(body) {
  if (!byId("ingestion-allow-download").checked) throw new Error("Download authorization is required for replacement.");
  if (!byId("ingestion-allow-replace").checked) throw new Error("Replacement authorization is required.");
  if (!byId("ingestion-ack-window").checked) throw new Error("The exclusive-window acknowledgment is required; a replaced artifact is not retained.");
  body.allow_download = true;
  body.allow_replacement = true;
  body.acknowledge_exclusive_window = true;
}

function ingestionAdoptPolicy(body) {
  if (!byId("ingestion-ack-adopt").checked) throw new Error("The unverified-source acknowledgment is required to adopt a local file.");
  body.allow_adoption = true;
  body.acknowledge_unverified_source = true;
}

async function startIngestionJob(event) {
  event.preventDefault();
  let body;
  try {
    body = ingestionJobBody();
  } catch (error) {
    ingestionNotice(error.message, true);
    return;
  }
  try {
    const job = await pairingRequest("/admin/api/v1/management/ingestion/jobs", "POST", body);
    ingestionCurrentJob = job;
    renderIngestionJob(job);
    ingestionNotice(`Job ${job.id} started in state ${job.state}. Refresh status to inspect it; nothing is retried automatically.`, false);
  } catch {
    ingestionNotice("Job start failed or its outcome is unknown. Inspect job status and records before retrying; no retry was sent.", true);
  }
}

function renderIngestionJob(job) {
  byId("ingestion-job").hidden = false;
  byId("ingestion-job-title").textContent = `Job ${job.id || "unknown"} · state ${job.state || "unknown"}`;
  const content = byId("ingestion-job-content");
  content.replaceChildren();
  const source = job.source || {};
  const started = job.started_at ? `Started ${new Date(job.started_at).toLocaleString()}.` : "Started time unknown.";
  const revisionNote = source.revision ? ` @ ${source.revision}` : "";
  smallNoteParagraph(content, `Source: ${source.repository || source.filename || "unknown"}${revisionNote}. ${started}`);
  const result = job.result || {};
  if (result.publication || result.bytes || result.sha256) {
    smallNoteParagraph(content, `Publication ${result.publication || "unknown"}; durability ${result.durability || "unknown"}; ${result.bytes || 0} bytes; sha256 ${result.sha256 || "unknown"}; integrity ${result.integrity || "unknown"}.`);
  }
  const metadata = result.metadata || {};
  if (metadata.name || metadata.architecture || metadata.tensor_count !== undefined) {
    smallNoteParagraph(content, `GGUF metadata: name ${metadata.name || "unknown"}; architecture ${metadata.architecture || "unknown"}; tensors ${metadata.tensor_count ?? "unknown"}; metadata keys ${metadata.metadata_keys ?? "unknown"}.`);
  }
  if ((job.error_codes || []).length > 0) {
    smallNoteParagraph(content, `Error codes: ${job.error_codes.join(", ")}. Inspect before any retry; nothing is retried automatically.`);
  }
  byId("ingestion-cancel-job").hidden = job.state !== "running";
}

async function refreshIngestionJob() {
  try {
    const job = await pairingRequest("/admin/api/v1/management/ingestion/jobs/current");
    ingestionCurrentJob = job;
    renderIngestionJob(job);
    ingestionNotice(`Job ${job.id} state: ${job.state}.`, false);
  } catch {
    ingestionNotice("Current job status is unavailable or no job is known. Inspect records; no retry was sent.", true);
  }
}

async function cancelIngestionJob() {
  if (ingestionCurrentJob?.state !== "running") return;
  try {
    await pairingRequest(`/admin/api/v1/management/ingestion/jobs/${encodeURIComponent(ingestionCurrentJob.id)}/cancel`, "POST");
    ingestionNotice("Cancel requested. Refresh job status to confirm; the job may already be finishing.", false);
    await refreshIngestionJob();
  } catch {
    ingestionNotice("Cancel outcome may be unknown or the job already finished. Refresh job status before retrying.", true);
  }
}

async function previewIngestion(event) {
  event.preventDefault();
  const targetID = byId("ingestion-target").value.trim();
  const modelID = byId("ingestion-model").value.trim();
  const templateID = byId("ingestion-template").value.trim();
  const recordID = byId("ingestion-record").value.trim();
  const executable = byId("ingestion-executable").value.trim();
  if (!targetID || !modelID || !recordID) {
    ingestionNotice("Target ID, model ID, and artifact record ID are required.", true);
    return;
  }
  // The backend record ID pattern is ingest- followed by 32 lowercase hex
  // characters; fail closed client-side so a malformed ID never reaches it.
  if (!/^ingest-[0-9a-f]{32}$/.test(recordID)) {
    ingestionNotice("Artifact record ID must match ingest- followed by 32 lowercase hex characters.", true);
    return;
  }
  const body = { target_id: targetID, model_id: modelID, artifact_record_id: recordID };
  if (templateID) body.template_id = templateID;
  if (executable) body.executable = executable;
  try {
    const result = await pairingRequest("/admin/api/v1/management/creation/preview", "POST", body);
    ingestionPreviewResult = result;
    // Retain the exact preview request: proposal creation must re-send the same
    // command parameters so the backend re-preview digests match.
    ingestionPreviewRequest = body;
    ingestionProposal = null;
    byId("ingestion-proposal").hidden = true;
    byId("ingestion-rollback-panel").hidden = true;
    renderIngestionPreview(result);
    ingestionNotice("Preview validated against the recorded artifact. Review it before creating a proposal.", false);
  } catch {
    ingestionPreviewResult = null;
    ingestionPreviewRequest = null;
    byId("ingestion-preview").hidden = true;
    ingestionNotice("Preview failed or its outcome is unknown. No proposal was created.", true);
  }
}

function renderIngestionPreview(result) {
  const preview = result.preview || {};
  const artifact = result.artifact || {};
  byId("ingestion-preview-summary").textContent = `Target ${preview.target_id || "unknown"}; model ${preview.model_id || "unknown"}; validation ${preview.validation || "unknown"}; review revision ${result.review_revision || "unknown"}.`;
  const content = byId("ingestion-preview-content");
  content.replaceChildren();
  smallNoteParagraph(content, `Artifact ${artifact.record_id || "unknown"}: presence ${artifact.presence || "unknown"}; record match ${artifact.record_match || "unknown"}; integrity ${artifact.integrity || "unknown"}; backend access ${artifact.backend_access || "unknown"}; revision ${artifact.revision || "unknown"}.`);
  const command = preview.command || {};
  const deviceEnvironment = (command.device_environment || []).length > 0 ? `; environment ${command.device_environment.join(", ")}` : "";
  smallNoteParagraph(content, `Command: ${command.command || "unknown"}${deviceEnvironment}.`);
  byId("ingestion-preview").hidden = false;
}

async function createIngestionProposal() {
  if (!ingestionPreviewResult || !ingestionPreviewRequest) return;
  const preview = ingestionPreviewResult.preview || {};
  const artifact = ingestionPreviewResult.artifact || {};
  // The proposal must carry the exact command parameters sent to preview
  // (template id, executable) so the backend re-preview digests match.
  const body = { ...ingestionPreviewRequest };
  body.revision = preview.revision;
  body.artifact_revision = artifact.revision;
  body.review_revision = ingestionPreviewResult.review_revision;
  try {
    ingestionProposal = await pairingRequest("/admin/api/v1/management/creation/proposal", "POST", body);
    byId("ingestion-proposal").hidden = false;
    byId("ingestion-proposal-summary").textContent = `Proposal ${ingestionProposal.id} for ${ingestionProposal.model_id}; validation ${ingestionProposal.validation}. Review before applying.`;
    for (const id of ["ingestion-ack-review", "ingestion-ack-disruption", "ingestion-ack-exclusive"]) byId(id).checked = false;
    ingestionNotice("Proposal created. Re-verify before applying; catalog exposure is only observable after apply and remains point-in-time. Nothing is applied automatically.", false);
  } catch {
    ingestionNotice("Proposal outcome may be unknown. Inspect proposals before retrying; no retry was sent.", true);
  }
}

async function verifyIngestionProposal() {
  if (!ingestionProposal) return;
  try {
    const result = await pairingRequest(`/admin/api/v1/management/creation/proposals/${encodeURIComponent(ingestionProposal.id)}/verify`, "POST");
    ingestionNotice(`Re-verified. Validation ${result.validation || "unknown"}; artifact revision unchanged.`, false);
  } catch {
    ingestionNotice("Verification failed; the proposal may no longer match. No retry was sent.", true);
  }
}

async function checkIngestionCatalog() {
  if (!ingestionProposal) return;
  const backendID = byId("ingestion-backend").value.trim();
  if (!backendID) {
    ingestionNotice("A backend ID is required for the catalog check.", true);
    return;
  }
  try {
    const result = await pairingRequest(`/admin/api/v1/management/creation/proposals/${encodeURIComponent(ingestionProposal.id)}/catalog`, "POST", { backend_id: backendID });
    byId("ingestion-catalog-state").textContent = `Catalog ${result.catalog} at ${new Date(result.observed_at).toLocaleString()}; public model ID ${result.public_model_id}. Upstream freshness, backend relation, loadability, loaded state, and effective settings are unknown.`;
    const link = byId("ingestion-benchmark-link");
    if (result.catalog === "listed_when_checked" && result.public_model_id) {
      link.href = `/benchmark/#model=${encodeURIComponent(result.public_model_id)}`;
      link.hidden = false;
    } else {
      link.href = "";
      link.hidden = true;
    }
    ingestionNotice("Post-apply catalog exposure checked at the moment of the request; this is point-in-time evidence, not readiness or activation.", false);
  } catch {
    byId("ingestion-catalog-state").textContent = "Catalog check unavailable or unresolved. No retry was sent.";
    ingestionNotice("Catalog check failed. Inspect before retrying; no retry was sent.", true);
  }
}

async function applyIngestionProposal() {
  if (!ingestionProposal) return;
  if (!byId("ingestion-ack-review").checked || !byId("ingestion-ack-disruption").checked || !byId("ingestion-ack-exclusive").checked) {
    ingestionNotice("All three apply acknowledgments are required.", true);
    return;
  }
  byId("ingestion-apply").disabled = true;
  try {
    const result = await pairingRequest(`/admin/api/v1/management/creation/proposals/${encodeURIComponent(ingestionProposal.id)}/apply`, "POST", {
      acknowledge_review: true, acknowledge_disruption: true, acknowledge_exclusive_window: true,
    });
    if (result.status === "written") {
      ingestionNotice(`Applied (durability ${result.durability || "unknown"}). This is not proof of runtime effectiveness.`, false);
      if (result.backup_id) {
        byId("ingestion-backup").value = result.backup_id;
        byId("ingestion-rollback-panel").hidden = false;
      }
    } else {
      ingestionNotice(`Apply outcome: ${result.status}. Inspect before any retry; no retry was sent.`, true);
    }
  } catch {
    ingestionNotice("Apply outcome may be unknown. Inspect the proposal and backups before any retry; no retry was sent.", true);
  }
}

async function rollbackIngestion() {
  const backupID = byId("ingestion-backup").value.trim();
  if (!backupID) {
    ingestionNotice("A backup ID is required.", true);
    return;
  }
  if (!byId("ingestion-rb-review").checked || !byId("ingestion-rb-disruption").checked || !byId("ingestion-rb-exclusive").checked) {
    ingestionNotice("All three rollback acknowledgments are required.", true);
    return;
  }
  byId("ingestion-rollback").disabled = true;
  try {
    const result = await pairingRequest(`/admin/api/v1/management/creation/backups/${encodeURIComponent(backupID)}/rollback`, "POST", {
      acknowledge_review: true, acknowledge_disruption: true, acknowledge_exclusive_window: true,
    });
    if (result.status === "written") {
      ingestionNotice("Rolled back. Inspect the configuration to confirm the restore.", false);
    } else {
      ingestionNotice(`Rollback outcome: ${result.status}. Inspect before any retry; no retry was sent.`, true);
    }
  } catch {
    ingestionNotice("Rollback outcome may be unknown. Inspect before any retry; no retry was sent.", true);
  }
}

// The macro viewer is read-only and renders dependency metadata plus a
// path-only use-site list. It is hidden by default, shown only for the
// configure_models role, and never fetches on page load: the single request
// fires only on an explicit user-clicked load. All response fields render
// through textContent; macro values, raw YAML, raw mapping keys, and resolved
// env values are never displayed, and coverage never implies all-model impact.
function loadMacros(roles) {
  byId("macros-panel").hidden = !roles.includes("configure_models");
}

function macroNotice(message, isError = false) {
  setNoticeState("macros-notice", message, isError);
}

async function loadMacroDefinitions(event) {
  event.preventDefault();
  const targetID = byId("macros-target").value.trim();
  const modelID = byId("macros-model").value.trim();
  byId("macros-result").hidden = true;
  byId("macros-use-sites-section").hidden = true;
  byId("macros-use-sites").replaceChildren();
  byId("macros-use-sites-empty").hidden = true;
  byId("macros-definitions").replaceChildren();
  byId("macros-empty").hidden = true;
  byId("macros-meta").textContent = "";
  if (!targetID || !modelID) {
    macroNotice("Both target ID and model ID are required.", true);
    return;
  }
  let result;
  try {
    result = await pairingRequest("/admin/api/v1/management/settings/macros", "POST", { target_id: targetID, model_id: modelID });
  } catch {
    macroNotice("Macro metadata is unavailable for this target and model. Nothing was changed.", true);
    return;
  }
  renderMacroDefinitions(result);
}

function macroCoverageLabel(coverage) {
  if (coverage === "dependencies_and_use_sites") return "coverage: dependencies and use sites";
  if (coverage === "definitions_only") return "coverage: definitions only";
  return "coverage unknown";
}

// macroNameList renders an array of reference names as inert text. Non-array
// input fails closed to "unknown"; empty arrays render as "none". Non-string
// entries are dropped so hostile values can never widen the listing.
function macroNameList(list) {
  if (!Array.isArray(list)) return "unknown";
  const names = list.filter((entry) => typeof entry === "string").map(String);
  return names.length > 0 ? names.join(", ") : "none";
}

// macroOverrideNames collects names of model-scope definitions that carry
// overrides_global === true. A same-name global row is a real declaration but
// not effective for the selected model; its effective/self/forward diagnostics
// render as "overridden by model"/"not effective" instead of "unknown", which
// is reserved for missing or malformed metadata.
function macroOverrideNames(definitions) {
  const names = new Set();
  for (const definition of definitions) {
    if (!definition || typeof definition !== "object") continue;
    if (definition.scope === "model" && definition.overrides_global === true && typeof definition.name === "string") names.add(definition.name);
  }
  return names;
}

function macroText(value) {
  return typeof value === "string" ? value : "unknown";
}

function macroOrder(value) {
  return typeof value === "number" ? String(value) : "unknown";
}

function macroYesNo(value) {
  if (value === undefined) return "unknown";
  return value ? "yes" : "no";
}

function appendMacroRow(rows, cells) {
  const row = document.createElement("tr");
  for (const value of cells) {
    const cell = document.createElement("td");
    cell.textContent = value;
    row.append(cell);
  }
  rows.append(row);
}

function macroDefinitionCells(definition, overrideNames) {
  const shadowed = typeof definition.name === "string" && definition.scope === "global" && overrideNames.has(definition.name);
  const selfReference = typeof definition.self_reference === "boolean" ? definition.self_reference : undefined;
  return [
    macroText(definition.name),
    macroText(definition.scope),
    macroText(definition.type),
    macroOrder(definition.order),
    shadowed ? "overridden by model" : macroOrder(definition.effective_order),
    macroYesNo(definition.overrides_global),
    shadowed ? "not effective" : macroYesNo(selfReference),
    shadowed ? "not effective" : macroNameList(definition.forward_references),
    macroNameList(definition.env_references),
    macroNameList(definition.references),
  ];
}

function renderMacroDefinitions(result) {
  const definitions = Array.isArray(result.definitions) ? result.definitions : [];
  const fullCoverage = result.coverage === "dependencies_and_use_sites";
  const coverage = macroCoverageLabel(result.coverage);
  byId("macros-meta").textContent = `Target ${result.target_id || "unknown"} · Model ${result.model_id || "unknown"} · Revision ${result.revision || "unknown"} · ${coverage}. Coverage covers the shared root and selected model only, not an all-model impact analysis. Values, raw YAML, raw mapping keys, and resolved env values are not shown.`;
  byId("macros-result").hidden = false;
  byId("macros-empty").hidden = definitions.length !== 0;
  const overrideNames = macroOverrideNames(definitions);
  const rows = byId("macros-definitions");
  rows.replaceChildren();
  for (const definition of definitions) {
    if (!definition || typeof definition !== "object") continue;
    appendMacroRow(rows, macroDefinitionCells(definition, overrideNames));
  }
  renderMacroUseSites(definitions, fullCoverage);
  macroNotice(`${definitions.length} macro definition(s) loaded. Read-only; metadata only.`, false);
}

// renderMacroUseSites lists path-only use sites per macro. The section appears
// only when the API reports dependencies_and_use_sites coverage; env reference
// names are shown only when the API actually returns them.
function renderMacroUseSites(definitions, fullCoverage) {
  const section = byId("macros-use-sites-section");
  section.hidden = !fullCoverage || definitions.length === 0;
  if (section.hidden) return;
  const rows = byId("macros-use-sites");
  rows.replaceChildren();
  let siteCount = 0;
  for (const definition of definitions) {
    siteCount += appendMacroUseSites(rows, definition);
  }
  byId("macros-use-sites-empty").hidden = siteCount !== 0;
}

function appendMacroUseSites(rows, definition) {
  if (!definition || typeof definition !== "object" || !Array.isArray(definition.use_sites)) return 0;
  let count = 0;
  for (const site of definition.use_sites) {
    if (!site || typeof site !== "object") continue;
    appendMacroRow(rows, [
      macroText(definition.name),
      macroText(site.scope),
      macroText(site.path),
      macroNameList(site.references),
      macroNameList(site.env_references),
    ]);
    count += 1;
  }
  return count;
}

function remoteSettingsNotice(message, isError = false) {
  setNoticeState("remote-settings-notice", message, isError);
}

async function loadRemoteGrants(event) {
  event.preventDefault();
  const ownerID = byId("remote-owner-id").value.trim();
  if (!ownerID) {
    remoteSettingsNotice("Enter the owner node ID.", true);
    return;
  }
  resetRemoteSettings();
  try {
    const result = await pairingRequest(`/admin/api/v1/management/grants?owner_node_id=${encodeURIComponent(ownerID)}`);
    remoteOwner = result.owner;
    remoteGrants = result.grants || [];
    remoteGrant = null;
    remoteSnapshot = null;
    remotePreview = null;
    remoteProposal = null;
    const select = byId("remote-grant-select");
    select.replaceChildren();
    for (const grant of remoteGrants) {
      const option = document.createElement("option");
      option.value = grant.id;
      option.textContent = `${grant.backend_id} / ${grant.target_id}: ${ownerGrantScopeLabel(grant)} (${ownerGrantExpiryLabel(grant)})`;
      select.append(option);
    }
    byId("remote-grant-selection").hidden = remoteGrants.length === 0;
    byId("remote-settings-form").hidden = true;
    byId("remote-settings-current").hidden = true;
    byId("remote-settings-preview").hidden = true;
    byId("remote-settings-review").hidden = true;
    byId("remote-operation").hidden = true;
    if (remoteGrants.length === 0) {
      remoteSettingsNotice("The owner has no active target/model grant for this node.", true);
      return;
    }
    populateRemoteModels();
    remoteSettingsNotice(`${remoteGrants.length} active owner grant(s) loaded. No settings have been changed.`);
  } catch {
    remoteSettingsNotice("Could not load owner grants. Check the peer, route permission, and current CRL policy.", true);
  }
}

function resetRemoteSettings() {
  remoteOwner = null;
  remoteGrants = [];
  remoteGrant = null;
  remoteSnapshot = null;
  remotePreview = null;
  remoteSettings = null;
  remoteProposal = null;
  byId("remote-grant-selection").hidden = true;
  resetRemoteSettingsForm();
}

// resetRemoteSettingsForm clears every typed input and hides every result
// pane, so a new grant load or model change always starts from a blank form.
function resetRemoteSettingsForm() {
  byId("remote-settings-current").hidden = true;
  byId("remote-settings-form").hidden = true;
  byId("remote-settings-preview").hidden = true;
  byId("remote-settings-review").hidden = true;
  byId("remote-operation").hidden = true;
  byId("remote-create-proposal").disabled = false;
  byId("remote-recover-proposal").hidden = true;
  byId("remote-apply").disabled = false;
  byId("remote-model-id").value = "";
  byId("remote-model-id").hidden = true;
  byId("remote-model-note").hidden = true;
  byId("remote-model-select").hidden = false;
  for (const id of ["setting-context", "setting-fit-context", "setting-fit-target", "setting-cache-ram"]) byId(id).value = "";
  byId("setting-fit").value = "";
  for (const id of ["ack-review", "ack-disruption", "ack-exclusive"]) byId(id).checked = false;
}

function populateRemoteModels() {
  const select = byId("remote-grant-select");
  remoteGrant = remoteGrants.find((grant) => grant.id === select.value) || remoteGrants[0] || null;
  if (!remoteGrant) return;
  select.value = remoteGrant.id;
  remoteSnapshot = null;
  remotePreview = null;
  remoteProposal = null;
  resetRemoteSettingsForm();
  const models = byId("remote-model-select");
  const modelInput = byId("remote-model-id");
  const modelNote = byId("remote-model-note");
  models.replaceChildren();
  if (isAllModelsGrant(remoteGrant)) {
    // An all-model grant has no enumerable model list: the requester types
    // the exact model ID. The wildcard itself is never submitted.
    models.hidden = true;
    modelInput.hidden = false;
    modelInput.value = "";
    modelNote.hidden = false;
    return;
  }
  models.hidden = false;
  modelInput.hidden = true;
  modelInput.value = "";
  modelNote.hidden = true;
  for (const modelID of remoteGrant.model_ids) {
    const option = document.createElement("option");
    option.value = modelID;
    option.textContent = modelID;
    models.append(option);
  }
  models.value = remoteGrant.model_ids[0] || "";
}

// remoteModelSelection returns the model ID for the selected grant. A finite
// grant uses its dropdown; an all-model grant uses the typed ID and never
// submits the wildcard. Returns null when no valid selection exists.
function remoteModelSelection() {
  if (!remoteGrant) return null;
  if (isAllModelsGrant(remoteGrant)) {
    const typed = byId("remote-model-id").value.trim();
    if (!typed || typed === "*") return null;
    return typed;
  }
  const selected = byId("remote-model-select").value;
  return selected || null;
}

async function loadRemoteSnapshot() {
  if (!remoteOwner || !remoteGrant) return;
  const modelID = remoteModelSelection();
  if (!modelID) {
    remoteSettingsNotice("Enter the exact model ID covered by this all-model grant; the wildcard is never submitted.", true);
    return;
  }
  try {
    const result = await pairingRequest("/admin/api/v1/management/settings/snapshot", "POST", {
      owner_node_id: remoteOwner.node_id, backend_id: remoteGrant.backend_id,
      target_id: remoteGrant.target_id, model_id: modelID,
    });
    remoteOwner = result.owner;
    remoteSnapshot = result.snapshot;
    const settings = remoteSnapshot.settings || {};
    byId("remote-settings-current").textContent = `Configured values on ${remoteSnapshot.target_id} / ${remoteSnapshot.model_id}: ` +
      `context=${settings.context_size ?? "unknown"}, fit=${settings.fit ?? "unknown"}, ` +
      `fit_context=${settings.fit_context ?? "unknown"}, fit_target=${settings.fit_target ?? "unknown"}, ` +
      `cache_ram=${settings.cache_ram ?? "unknown"}. These are configured values, not runtime verification.`;
    byId("remote-settings-current").hidden = false;
    byId("remote-settings-form").hidden = false;
    byId("remote-settings-preview").hidden = true;
    byId("remote-settings-review").hidden = true;
    byId("remote-operation").hidden = true;
    byId("remote-apply").disabled = false;
    byId("ack-review").checked = false;
    byId("ack-disruption").checked = false;
    byId("ack-exclusive").checked = false;
    byId("remote-create-proposal").disabled = false;
    byId("remote-recover-proposal").hidden = true;
    remoteProposal = null;
    remoteSettingsNotice("Typed snapshot loaded. Blank fields preserve their current values.");
  } catch {
    remoteSettingsNotice("Could not read the typed target snapshot.", true);
  }
}

function settingsFromRemoteForm() {
  const settings = {};
  for (const [inputID, property] of [["setting-context", "context_size"], ["setting-fit-context", "fit_context"], ["setting-fit-target", "fit_target"], ["setting-cache-ram", "cache_ram"]]) {
    const text = byId(inputID).value.trim();
    if (!text) continue;
    const value = Number(text);
    if (!Number.isSafeInteger(value) || value < 0 || value > 2147483647) throw new Error("Settings must be non-negative 32-bit integers.");
    settings[property] = value;
  }
  const fit = byId("setting-fit").value;
  if (fit === "on") settings.fit = true;
  if (fit === "off") settings.fit = false;
  if (Object.keys(settings).length === 0) throw new Error("Set at least one supported setting.");
  return settings;
}

function renderRemoteChanges(preview) {
  const rows = byId("remote-preview-changes");
  rows.replaceChildren();
  for (const change of preview.changes || []) {
    const row = document.createElement("tr");
    for (const value of [change.setting, change.before, change.after]) {
      const cell = document.createElement("td");
      cell.textContent = value;
      row.append(cell);
    }
    rows.append(row);
  }
  byId("remote-preview-revision").textContent = `Target ${preview.target_id} / ${preview.model_id}; revision ${preview.revision}; ${preview.validation}.`;
}

async function previewRemoteSettings(event) {
  event.preventDefault();
  if (!remoteOwner || !remoteGrant || !remoteSnapshot) {
    remoteSettingsNotice("Load an active grant and settings snapshot first.", true);
    return;
  }
  try {
    remoteSettings = settingsFromRemoteForm();
    const result = await pairingRequest("/admin/api/v1/management/settings/preview", "POST", {
      owner_node_id: remoteOwner.node_id, backend_id: remoteGrant.backend_id, target_id: remoteGrant.target_id,
      model_id: remoteSnapshot.model_id, settings: remoteSettings,
    });
    remoteOwner = result.owner;
    remotePreview = result.preview;
    renderRemoteChanges(remotePreview);
    byId("remote-settings-preview").hidden = false;
    byId("remote-settings-review").hidden = true;
    byId("remote-create-proposal").disabled = false;
    byId("remote-recover-proposal").hidden = true;
    remoteProposal = null;
    remoteSettingsNotice("Owner validated this exact typed diff. Review it before creating a proposal.");
  } catch (error) {
    remoteSettingsNotice(error.message || "Typed settings preview failed.", true);
  }
}

function invalidateRemotePreview() {
  if (!remotePreview && !remoteProposal) return;
  remotePreview = null;
  remoteProposal = null;
  byId("remote-settings-preview").hidden = true;
  byId("remote-settings-review").hidden = true;
  byId("remote-create-proposal").disabled = false;
  byId("remote-recover-proposal").hidden = true;
  remoteSettingsNotice("Settings changed. Preview the exact update again before creating a proposal.");
}

function delegatedProposalRequest() {
  return {
    owner: remoteOwner, backend_id: remoteGrant.backend_id, target_id: remoteGrant.target_id, model_id: remoteSnapshot.model_id,
    revision: remotePreview.revision, settings: remoteSettings,
  };
}

async function receiveRemoteProposal(recover) {
  if (!remotePreview || !remoteSettings || !remoteGrant || !remoteOwner) return;
  const path = recover ? "/admin/api/v1/management/proposals/recover" : "/admin/api/v1/management/proposals";
  if (!recover) byId("remote-create-proposal").disabled = true;
  try {
    remoteProposal = await pairingRequest(path, "POST", delegatedProposalRequest());
    byId("remote-review-expiry").textContent = `Proposal ${remoteProposal.proposal.id} expires ${new Date(remoteProposal.expires_at).toLocaleString()}.`;
    byId("remote-settings-review").hidden = false;
    byId("remote-recover-proposal").hidden = true;
    byId("remote-apply").disabled = false;
    byId("ack-review").checked = false;
    byId("ack-disruption").checked = false;
    byId("ack-exclusive").checked = false;
    remoteSettingsNotice("Proposal received. Review the exact diff and acknowledgments before applying.");
  } catch {
    byId("remote-recover-proposal").hidden = false;
    remoteSettingsNotice("Proposal outcome may be unknown. Recover the exact request before considering another proposal.", true);
  }
}

async function applyRemoteProposal() {
  if (!remoteProposal || !remoteOwner) return;
  if (!byId("ack-review").checked || !byId("ack-disruption").checked || !byId("ack-exclusive").checked) {
    remoteSettingsNotice("All apply acknowledgments are required.", true);
    return;
  }
  const operationID = randomOperationID();
  byId("remote-operation-id").textContent = operationID;
  byId("remote-operation-state").textContent = "Apply submitted; inspect this operation before any retry.";
  byId("remote-operation").hidden = false;
  byId("remote-apply").disabled = true;
  byId("remote-load-snapshot").disabled = true;
  for (const element of byId("remote-settings-form").querySelectorAll("input,select,button")) element.disabled = true;
  try {
    const record = await pairingRequest("/admin/api/v1/management/proposals/apply", "POST", {
      review: remoteProposal, operation_id: operationID, acknowledge_review: true,
      acknowledge_disruption: true, acknowledge_exclusive_window: true,
    });
    byId("remote-operation-state").textContent = `Mutation outcome: ${record.outcome}. This is not proof of runtime effectiveness.`;
    if (record.outcome !== "unknown") enableRemoteSettingsAfterTerminal();
  } catch {
    byId("remote-operation-state").textContent = "Outcome unknown. Check this exact operation before taking further action.";
  }
}

async function checkRemoteOperation() {
  if (!remoteOwner || !remoteProposal || !byId("remote-operation-id").textContent) return;
  const query = new URLSearchParams({
    owner_node_id: remoteOwner.node_id, proposal_id: remoteProposal.proposal.id,
    operation_id: byId("remote-operation-id").textContent,
  });
  try {
    const result = await pairingRequest(`/admin/api/v1/management/operations?${query}`);
    byId("remote-operation-state").textContent = `Mutation outcome: ${result.outcome}. No retry was sent.`;
    if (result.outcome !== "unknown") enableRemoteSettingsAfterTerminal();
  } catch {
    byId("remote-operation-state").textContent = "Operation lookup unavailable or unresolved. Do not retry automatically.";
  }
}

function randomOperationID() {
  const bytes = new Uint8Array(16);
  crypto.getRandomValues(bytes);
  return Array.from(bytes, (value) => value.toString(16).padStart(2, "0")).join("");
}

function enableRemoteSettingsAfterTerminal() {
  byId("remote-load-snapshot").disabled = false;
  for (const element of byId("remote-settings-form").querySelectorAll("input,select,button")) element.disabled = false;
}

function renderPairing(memberData, invitationData, grantData, catalogGrantData, inferenceGrantData, auditData) {
  renderMembers(memberData);
  renderInvitations(invitationData);
  renderOwnerGrants(grantData);
  renderCatalogGrants(catalogGrantData);
  renderInferenceGrants(inferenceGrantData);
  renderAudit(auditData);
}

function renderMembers(memberData) {
  const members = byId("paired-members");
  members.replaceChildren();
  const list = memberData.members || [];
  byId("members-empty").hidden = list.length !== 0;
  for (const member of list) {
    const row = document.createElement("tr");
    const node = document.createElement("td");
    const fingerprint = document.createElement("td");
    const paired = document.createElement("td");
    const action = document.createElement("td");
    node.textContent = member.node_id;
    fingerprint.textContent = member.certificate_sha256;
    paired.textContent = new Date(member.paired_at).toLocaleString();
    action.append(confirmActionButton("Revoke identity", `Revoke ${member.node_id}? This blocks it immediately and requires a new identity certificate to pair again.`, () => {
      void removePairing(`/admin/api/v1/federation/members/${encodeURIComponent(member.node_id)}`, "Identity revoked. A new certificate is required to pair this node again.");
    }));
    row.append(node, fingerprint, paired, action);
    members.append(row);
  }
}

function renderInvitations(invitationData) {
  const invitations = byId("pending-invitations");
  invitations.replaceChildren();
  const pending = invitationData.invitations || [];
  byId("invitations-empty").hidden = pending.length !== 0;
  for (const invite of pending) {
    const row = document.createElement("tr");
    const node = document.createElement("td");
    const expires = document.createElement("td");
    const action = document.createElement("td");
    const cancel = document.createElement("button");
    node.textContent = invite.node_id;
    expires.textContent = new Date(invite.expires_at).toLocaleString();
    cancel.type = "button";
    cancel.className = "button quiet";
    cancel.textContent = "Cancel";
    cancel.addEventListener("click", () => removePairing(`/admin/api/v1/federation/invitations/${encodeURIComponent(invite.node_id)}`, "Invitation canceled."));
    action.append(cancel);
    row.append(node, expires, action);
    invitations.append(row);
  }
}

// confirmActionButton builds a quiet table button that confirms before acting,
// so every grant-revoke row shares one confirmation gate.
function confirmActionButton(label, confirmMessage, onConfirm) {
  const button = document.createElement("button");
  button.type = "button";
  button.className = "button quiet";
  button.textContent = label;
  button.addEventListener("click", () => {
    if (window.confirm(confirmMessage)) onConfirm();
  });
  return button;
}

// isAllModelsGrant reports whether a grant scope is the all-model wildcard:
// "*" as the sole model_ids element. Anything else is an explicit list.
function isAllModelsGrant(grant) {
  return Array.isArray(grant?.model_ids) && grant.model_ids.length === 1 && grant.model_ids[0] === "*";
}

// ownerGrantScopeLabel renders the grant scope as inert text.
function ownerGrantScopeLabel(grant) {
  if (isAllModelsGrant(grant)) return "All models";
  return (grant.model_ids || []).join(", ");
}

// ownerGrantExpiryLabel renders the expiry as inert text. An until-revoked
// grant carries a zero (or absent) expiry; it never formats as a date.
function ownerGrantExpiryLabel(grant) {
  const raw = grant?.expires_at;
  if (!raw) return "Until revoked";
  const date = new Date(raw);
  if (Number.isNaN(date.getTime()) || date.getUTCFullYear() <= 1) return "Until revoked";
  return `Expires ${date.toLocaleString()}`;
}

function renderOwnerGrants(grantData) {
  const grantsTable = byId("owner-grants");
  grantsTable.replaceChildren();
  const grants = grantData?.grants || [];
  const grantsReady = grantData?.state === "available";
  byId("owner-grant-form").hidden = !grantsReady;
  byId("owner-grants-unavailable").hidden = grantsReady;
  byId("owner-grants-empty").hidden = !grantsReady || grants.length !== 0;
  for (const grant of grants) {
    const row = document.createElement("tr");
    const requester = document.createElement("td");
    const scope = document.createElement("td");
    const expires = document.createElement("td");
    const action = document.createElement("td");
    requester.textContent = grant.requester_node_id;
    scope.textContent = `${grant.backend_id} / ${grant.target_id}: ${ownerGrantScopeLabel(grant)}`;
    expires.textContent = ownerGrantExpiryLabel(grant);
    action.append(confirmActionButton("Revoke grant", `Revoke the settings grant for ${grant.requester_node_id} on ${grant.target_id}?`, () => {
      void removePairing(`/admin/api/v1/federation/grants/${encodeURIComponent(grant.id)}`, "Settings grant revoked.");
    }));
    row.append(requester, scope, expires, action);
    grantsTable.append(row);
  }
}

function renderCatalogGrants(catalogGrantData) {
  const catalogTable = byId("catalog-read-grants");
  catalogTable.replaceChildren();
  const catalogGrants = catalogGrantData?.grants || [];
  const catalogGrantsReady = catalogGrantData?.state === "available";
  byId("catalog-read-form").hidden = !catalogGrantsReady;
  byId("catalog-grants-unavailable").hidden = catalogGrantsReady;
  byId("catalog-grants-empty").hidden = !catalogGrantsReady || catalogGrants.length !== 0;
  for (const grant of catalogGrants) {
    const row = document.createElement("tr");
    const node = document.createElement("td");
    const fingerprint = document.createElement("td");
    const state = document.createElement("td");
    const action = document.createElement("td");
    node.textContent = grant.node_id;
    fingerprint.textContent = grant.certificate_sha256;
    state.textContent = grant.current_fingerprint ? "Fingerprint matches current paired identity" : "Fingerprint is no longer paired; re-grant explicitly";
    action.append(confirmActionButton("Revoke catalog read", `Revoke catalog read for ${grant.node_id}? This does not revoke identity membership.`, () => {
      void removeCatalogGrant(grant.node_id);
    }));
    row.append(node, fingerprint, state, action);
    catalogTable.append(row);
  }
}

function renderInferenceGrants(inferenceGrantData) {
  const inferenceTable = byId("inference-grants");
  inferenceTable.replaceChildren();
  const inferenceGrants = inferenceGrantData?.grants || [];
  const inferenceGrantsReady = inferenceGrantData?.state === "available";
  byId("inference-grant-form").hidden = !inferenceGrantsReady;
  byId("inference-grants-unavailable").hidden = inferenceGrantsReady;
  byId("inference-grants-empty").hidden = !inferenceGrantsReady || inferenceGrants.length !== 0;
  for (const grant of inferenceGrants) {
    const row = document.createElement("tr");
    const node = document.createElement("td");
    const fingerprint = document.createElement("td");
    const incoming = document.createElement("td");
    const outgoing = document.createElement("td");
    const state = document.createElement("td");
    const action = document.createElement("td");
    node.textContent = grant.node_id;
    fingerprint.textContent = grant.certificate_sha256;
    incoming.textContent = grant.allow_incoming_inference ? "Allowed" : "Off";
    outgoing.textContent = grant.route_outgoing_inference ? "Allowed" : "Off";
    state.textContent = grant.current_fingerprint ? "Fingerprint matches current paired identity" : "Fingerprint is no longer paired; re-grant explicitly";
    action.append(confirmActionButton("Revoke inference", `Revoke all inference permissions for ${grant.node_id}? Catalog read remains separate.`, () => {
      void removeInferenceGrant(grant.node_id);
    }));
    row.append(node, fingerprint, incoming, outgoing, state, action);
    inferenceTable.append(row);
  }
}

function renderAudit(auditData) {
  const auditTable = byId("audit-events");
  auditTable.replaceChildren();
  if (auditData?.state !== "available") {
    byId("audit-state").textContent = "Audit trail unavailable.";
    return;
  }
  const auditEvents = auditData.events || [];
  byId("audit-state").textContent = `${auditEvents.length} recent records; ${auditData.retention_days} day retention. Remote human identity is unknown unless verified locally.`;
  for (const event of auditEvents) {
    const row = document.createElement("tr");
    const time = document.createElement("td");
    const actor = document.createElement("td");
    const action = document.createElement("td");
    const target = document.createElement("td");
    const outcome = document.createElement("td");
    time.textContent = new Date(event.at).toLocaleString();
    if (event.user_identity_state === "verified_local") {
      actor.textContent = `${event.verified_user_subject} (${event.role})`;
    } else if (event.requester_node_id) {
      actor.textContent = `${event.requester_node_id} (human unknown)`;
    } else if (event.local_account) {
      actor.textContent = `local CLI ${event.local_account}`;
    } else {
      actor.textContent = `${event.principal_type} (human unknown)`;
    }
    action.textContent = event.action;
    target.textContent = [event.target_id, event.model_id].filter(Boolean).join(" / ") || "-";
    outcome.textContent = `${event.phase}: ${event.outcome}`;
    row.append(time, actor, action, target, outcome);
    auditTable.append(row);
  }
}


async function removeCatalogGrant(nodeID) {
  try {
    await pairingRequest(`/admin/api/v1/federation/catalog-grants/${encodeURIComponent(nodeID)}`, "DELETE");
    pairingNotice("Catalog-read grant revoked; outbound dynamic inference routing was also disabled. Identity membership remains.");
    await refreshDashboard();
  } catch {
    pairingNotice("Catalog grant revocation outcome may be unknown. Refresh the grant list before retrying.", true);
  }
}

async function createCatalogGrant(event) {
  event.preventDefault();
  if (!byId("catalog-read-confirm").checked) {
    pairingNotice("Explicit catalog-read grant confirmation is required.", true);
    return;
  }
  const nodeID = byId("catalog-read-node").value.trim();
  try {
    await pairingRequest("/admin/api/v1/federation/catalog-grants", "POST", { node_id: nodeID });
    byId("catalog-read-node").value = "";
    byId("catalog-read-confirm").checked = false;
    pairingNotice("Catalog read approved for the current paired certificate; pairing itself grants no scopes.");
    await refreshDashboard();
  } catch {
    pairingNotice("Catalog grant outcome may be unknown. Refresh the grant list before retrying.", true);
  }
}

async function removeInferenceGrant(nodeID) {
  try {
    await pairingRequest(`/admin/api/v1/federation/inference-grants/${encodeURIComponent(nodeID)}`, "DELETE");
    pairingNotice("Inference permissions revoked; catalog-read and identity membership remain separate.");
    await refreshDashboard();
  } catch {
    pairingNotice("Inference grant revocation outcome may be unknown. Refresh the grant list before retrying.", true);
  }
}

async function createInferenceGrant(event) {
  event.preventDefault();
  if (!byId("inference-grant-confirm").checked) {
    pairingNotice("Explicit inference grant confirmation is required.", true);
    return;
  }
  const allowIncoming = byId("inference-grant-incoming").checked;
  const routeOutgoing = byId("inference-grant-outgoing").checked;
  if (!allowIncoming && !routeOutgoing) {
    pairingNotice("Select at least one inference direction.", true);
    return;
  }
  const nodeID = byId("inference-grant-node").value.trim();
  try {
    await pairingRequest("/admin/api/v1/federation/inference-grants", "POST", {
      node_id: nodeID, allow_incoming_inference: allowIncoming, route_outgoing_inference: routeOutgoing,
    });
    byId("inference-grant-node").value = "";
    byId("inference-grant-incoming").checked = false;
    byId("inference-grant-outgoing").checked = false;
    byId("inference-grant-confirm").checked = false;
    pairingNotice("Explicit inference permissions saved. They remain separate from catalog read.");
    await refreshDashboard();
  } catch {
    pairingNotice("Inference grant outcome may be unknown. A route_inference grant requires catalog read; refresh the grant lists before retrying.", true);
  }
}

async function removePairing(path, message) {
  try {
    await pairingRequest(path, "DELETE");
    pairingNotice(message);
    await refreshDashboard();
  } catch {
    pairingNotice("Pairing outcome may be unknown. Refresh the member or invitation list before retrying.", true);
  }
}

async function createInvitation(event) {
  event.preventDefault();
  const nodeId = byId("invite-node-id").value.trim();
  try {
    const invite = await pairingRequest("/admin/api/v1/federation/invitations", "POST", { node_id: nodeId });
    byId("invite-node-id").value = "";
    byId("invitation-code").textContent = invite.code;
    byId("invitation-expiry").textContent = `For ${invite.node_id}; expires ${new Date(invite.expires_at).toLocaleString()}. Copy it now; it will not be shown again.`;
    byId("created-invitation").hidden = false;
    pairingNotice("Invitation created. It grants identity membership only, no operation scopes.");
    await refreshDashboard();
  } catch {
    pairingNotice("Invitation outcome may be unknown. Check pending invitations before retrying.", true);
  }
}

async function joinWithInvitation(event) {
  event.preventDefault();
  const url = byId("join-url").value.trim();
  const codeInput = byId("join-code");
  const code = codeInput.value.trim();
  try {
    const result = await pairingRequest("/admin/api/v1/federation/join", "POST", { url, invitation_code: code });
    codeInput.value = "";
    pairingNotice(`Paired with ${result.member.node_id}. No operation scopes were granted.`);
    await refreshDashboard();
  } catch {
    pairingNotice("Pairing outcome may be unknown. Refresh the member list before retrying; check the approved peer origin, invitation, and CA-issued identity certificate.", true);
  }
}

function ownerGrantApprovedNotice(untilRevoked, allModels) {
  if (untilRevoked) {
    const scope = allModels ? " (all models on this target)" : "";
    return `Settings grant approved${scope}; it stays active until revoked manually.`;
  }
  return "Target-scoped settings grant approved. Pairing did not grant this scope.";
}

async function createOwnerGrant(event) {
  event.preventDefault();
  const confirmed = byId("grant-confirm").checked;
  if (!confirmed) {
    pairingNotice("Explicit grant confirmation is required.", true);
    return;
  }
  const allModels = byId("grant-all-models").checked;
  const untilRevoked = byId("grant-until-revoked").checked;
  if (untilRevoked && !byId("grant-permanent-confirm").checked) {
    pairingNotice("An until-revoked grant additionally requires its explicit acknowledgment.", true);
    return;
  }
  const modelIDs = allModels ? ["*"] : byId("grant-models").value.split(",").map((value) => value.trim()).filter(Boolean);
  if (!allModels && modelIDs.length === 0) {
    pairingNotice("Enter at least one model ID, or select the all-model scope explicitly.", true);
    return;
  }
  const input = {
    requester_node_id: byId("grant-requester").value.trim(),
    backend_id: byId("grant-backend").value.trim(),
    model_ids: modelIDs,
    confirm_grant: true,
  };
  if (untilRevoked) {
    // Mutually exclusive with expires_in: the key is omitted entirely.
    input.until_revoked = true;
  } else {
    input.expires_in = byId("grant-expiry").value.trim();
  }
  try {
    await pairingRequest("/admin/api/v1/federation/grants", "POST", input);
    byId("grant-confirm").checked = false;
    byId("grant-all-models").checked = false;
    byId("grant-until-revoked").checked = false;
    byId("grant-permanent-confirm").checked = false;
    pairingNotice(ownerGrantApprovedNotice(untilRevoked, allModels));
    await refreshDashboard();
  } catch {
    pairingNotice("Owner grant outcome may be unknown. Refresh the grant list before retrying.", true);
  }
}

async function copyInvitation() {
  try {
    await navigator.clipboard.writeText(byId("invitation-code").textContent);
    pairingNotice("Invitation copied. Treat it as a one-time secret.");
  } catch {
    pairingNotice("Copy failed. Select the displayed code manually.", true);
  }
}

async function refreshDashboard() {
  try {
    await loadDashboard();
  } catch (error) {
    adminViewRolesActive = [];
    byId("dashboard").hidden = true;
    byId("created-invitation").hidden = true;
    byId("invitation-code").textContent = "";
    resetRemoteSettings();
    byId("denied-panel").hidden = error.status !== 403;
    byId("login-panel").hidden = error.status !== 401;
    if (!error.status) {
      byId("login-panel").hidden = true;
      byId("denied-panel").hidden = true;
      byId("dashboard").hidden = false;
      byId("load-error").hidden = false;
      byId("load-error").textContent = "Dashboard data is temporarily unavailable.";
    }
  }
}

async function signOut(event) {
  event.preventDefault();
  const csrf = event.currentTarget.querySelector("input").value;
  try {
    await adminApi("/admin/auth/logout", { method: "POST", headers: { "X-Llama-Catalog-CSRF": csrf } });
  } finally {
    await refreshDashboard();
  }
}

byId("signout-form").addEventListener("submit", signOut);
byId("logout-form").addEventListener("submit", signOut);
byId("refresh").addEventListener("click", refreshDashboard);
// Hash changes cover anchor clicks, bookmarks, deep links, and back/forward.
// Navigation only re-applies visibility; it never refetches panel data.
window.addEventListener("hashchange", () => {
  if (adminViewRolesActive.length > 0) applyAdminViewNavigation();
});
byId("invite-form").addEventListener("submit", createInvitation);
byId("join-form").addEventListener("submit", joinWithInvitation);
byId("copy-invitation").addEventListener("click", copyInvitation);
byId("owner-grant-form").addEventListener("submit", createOwnerGrant);
byId("catalog-read-form").addEventListener("submit", createCatalogGrant);
byId("inference-grant-form").addEventListener("submit", createInferenceGrant);
byId("remote-grant-load").addEventListener("submit", loadRemoteGrants);
byId("remote-grant-select").addEventListener("change", populateRemoteModels);
byId("remote-load-snapshot").addEventListener("click", loadRemoteSnapshot);
byId("remote-settings-form").addEventListener("submit", previewRemoteSettings);
byId("remote-settings-form").addEventListener("input", invalidateRemotePreview);
byId("remote-settings-form").addEventListener("change", invalidateRemotePreview);
byId("remote-create-proposal").addEventListener("click", () => receiveRemoteProposal(false));
byId("remote-recover-proposal").addEventListener("click", () => receiveRemoteProposal(true));
byId("remote-apply").addEventListener("click", applyRemoteProposal);
byId("remote-check-operation").addEventListener("click", checkRemoteOperation);
byId("ab-load").addEventListener("click", loadABWorkflows);
byId("ab-create-form").addEventListener("submit", createABWorkflow);
byId("ab-propose-form").addEventListener("submit", proposeABSettings);
byId("ab-apply").addEventListener("click", applyABWorkflow);
byId("ab-confirm").addEventListener("click", confirmABWorkflow);
byId("ab-measure").addEventListener("click", measureABWorkflow);
byId("ab-restore").addEventListener("click", restoreABWorkflow);
byId("ab-cancel").addEventListener("click", cancelABWorkflow);
byId("ingestion-load-records").addEventListener("click", loadIngestionRecords);
byId("ingestion-start-form").addEventListener("submit", startIngestionJob);
byId("ingestion-refresh-job").addEventListener("click", refreshIngestionJob);
byId("ingestion-cancel-job").addEventListener("click", cancelIngestionJob);
byId("ingestion-preview-form").addEventListener("submit", previewIngestion);
byId("ingestion-create-proposal").addEventListener("click", createIngestionProposal);
byId("ingestion-verify-proposal").addEventListener("click", verifyIngestionProposal);
byId("ingestion-check-catalog").addEventListener("click", checkIngestionCatalog);
byId("ingestion-apply").addEventListener("click", applyIngestionProposal);
byId("ingestion-rollback").addEventListener("click", rollbackIngestion);
byId("macros-load-form").addEventListener("submit", loadMacroDefinitions);
byId("owner-review-load").addEventListener("click", loadOwnerReviewCandidates);
byId("owner-review-cleanup").addEventListener("click", cleanupOwnerReviewCandidates);
byId("owner-review-inspect").addEventListener("click", inspectOwnerReviewOperation);
byId("owner-review-submit").addEventListener("click", reviewOwnerReviewOperation);
byId("onboarding-discover").addEventListener("click", loadOnboardingDiscovery);
byId("onboarding-plan-load").addEventListener("click", loadOnboardingPlan);
byId("onboarding-plan-fill").addEventListener("click", useOnboardingCandidateForPlan);
await refreshDashboard();
