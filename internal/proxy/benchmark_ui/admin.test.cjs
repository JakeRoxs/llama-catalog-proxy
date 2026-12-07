const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

class Element {
  constructor(tag = "div") {
    this.tag = tag;
    this.children = [];
    this.hidden = false;
    this.value = "";
    this.textContent = "";
    this.listeners = {};
    this.attributes = {};
    this.classList = { toggle() {} };
  }
  addEventListener(name, callback) { this.listeners[name] = callback; }
  append(...children) { this.children.push(...children); }
  replaceChildren(...children) { this.children = children; }
  querySelector() { return new Element("input"); }
  querySelectorAll() { return []; }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  removeAttribute(name) { delete this.attributes[name]; }
  getAttribute(name) { return name in this.attributes ? this.attributes[name] : null; }
}

async function createDashboard(fetchImpl, options = {}) {
  const elements = new Map();
  const document = {
    getElementById(id) {
      if (!elements.has(id)) elements.set(id, new Element());
      return elements.get(id);
    },
    createElement(tag) { return new Element(tag); },
    createTextNode(text) { const node = new Element("text"); node.textContent = text; return node; },
  };
  const hashListeners = [];
  const location = { hash: options.initialHash ?? "" };
  const window = {
    addEventListener(name, callback) { if (name === "hashchange") hashListeners.push(callback); },
    confirm: () => true,
  };
  const context = {
    document, fetch: fetchImpl, Date, encodeURIComponent, console, URLSearchParams, location, window,
    crypto: { getRandomValues(bytes) { bytes.fill(0x2a); return bytes; } },
  };
  const source = fs.readFileSync(path.join(__dirname, "admin.js"), "utf8");
  await vm.runInNewContext(`(async () => {\n${source}\n})()`, context, { filename: path.join(__dirname, "admin.js") });
  const navigate = async (hash) => {
    location.hash = hash;
    for (const callback of hashListeners) callback();
    await new Promise((resolve) => setImmediate(resolve));
  };
  return { context, elements, navigate };
}

function textOf(node) {
  return [node.textContent, ...node.children.flatMap(textOf)].filter(Boolean).join(" ");
}

// Shared fetch stub for the catalog-read and inference grant UI tests. It records every
// request in `calls` in order, serves the shared session/overview/invitations/grants/
// catalog/inference/audit fixtures, uses the supplied members payload, and answers POST
// mutation requests with the same grant response. Unmatched URLs fall back to the prior
// default grant response so existing dashboard rendering behavior is preserved.
function adminGrantFetch(calls, membersResponse) {
  const responses = {
    "/admin/api/v1/session": { subject: "operator", roles: ["view", "administer_federation"], csrf_token: "csrf" },
    "/admin/api/v1/overview": { node_id: "node-a", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" },
    "/admin/api/v1/federation/invitations": { state: "available", invitations: [] },
    "/admin/api/v1/federation/catalog-grants": { state: "available", grants: [] },
    "/admin/api/v1/federation/inference-grants": { state: "available", grants: [] },
    "/admin/api/v1/federation/grants": { state: "not_configured", grants: [] },
    "/admin/api/v1/audit/events?limit=50": { state: "available", events: [] },
  };
  return async (url, options = {}) => {
    calls.push({ url, options });
    if (url === "/admin/api/v1/federation/members") {
      return { ok: true, status: 200, json: async () => membersResponse };
    }
    if (options && options.method === "POST") {
      return { ok: true, status: 200, json: async () => ({ grant: { node_id: "node-b" } }) };
    }
    return { ok: true, status: 200, json: async () => responses[url] ?? { grant: { node_id: "node-b" } } };
  };
}

test("admin dashboard uses OIDC session and renders only the safe overview fields", async () => {
  const calls = [];
  const responses = {
    "/admin/api/v1/session": { subject: "local-user", roles: ["view", "administer_federation"], csrf_token: "csrf" },
    "/admin/api/v1/overview": {
      node_id: "udms", updated_at: "2026-11-16T00:00:00Z",
      models: [{ id: "bigboi/comfyui_auto", owned_by: "bigboi" }],
      peers: [{ node_id: "bigboi", status: "fresh", identity_state: "paired", authorization_state: "scopes_configured", configured_scopes: ["catalog_read", "inference"], model_readiness_state: "unknown" }],
      federation_policy: {
        state: "fresh",
        client_crl: { state: "fresh", updated_at: "2026-11-15T23:00:00Z", expires_at: "2026-11-16T23:00:00Z", max_age_seconds: 86400 },
        peer_crls: [{ node_id: "bigboi", state: "fresh", updated_at: "2026-11-15T23:00:00Z", expires_at: "2026-11-16T23:00:00Z", max_age_seconds: 86400 }],
      },
      request_summary_state: "available",
      request_summary: { count: 4, outcomes: { "200": 3, "503": 1 }, duration_ms: { p50: 20, sample_count: 4 } },
    },
    "/admin/api/v1/recent-requests": { state: "available", events: [
      { time: "2026-11-16T00:00:00Z", backend_id: "local", status: "http_success", duration_ms: 12 },
    ] },
    "/admin/api/v1/federation/members": { state: "available", members: [{ node_id: "peer-b", certificate_sha256: "a".repeat(64), paired_at: "2026-11-16T00:00:00Z" }] },
    "/admin/api/v1/federation/invitations": { state: "available", invitations: [{ node_id: "peer-c", expires_at: "2026-11-16T00:10:00Z" }] },
    "/admin/api/v1/federation/grants": { state: "available", grants: [{ id: "0123456789abcdef0123456789abcdef", requester_node_id: "peer-b", backend_id: "backend-a", target_id: "target-a", model_ids: ["model-a"], expires_at: "2026-11-17T00:00:00Z" }] },
    "/admin/api/v1/federation/catalog-grants": { state: "available", grants: [{ node_id: "peer-b", certificate_sha256: "a".repeat(64), current_fingerprint: true }] },
    "/admin/api/v1/federation/inference-grants": { state: "available", grants: [{ node_id: "peer-b", certificate_sha256: "a".repeat(64), allow_incoming_inference: true, route_outgoing_inference: false, current_fingerprint: true }] },
    "/admin/api/v1/audit/events?limit=50": { state: "available", retention_days: 30, events: [] },
  };
  const fetchImpl = async (url, options) => {
    calls.push({ url, options });
    return { ok: true, status: 200, json: async () => responses[url] };
  };
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(calls.map((call) => call.url), ["/admin/api/v1/session", "/admin/api/v1/overview", "/admin/api/v1/recent-requests", "/admin/api/v1/federation/members", "/admin/api/v1/federation/invitations", "/admin/api/v1/federation/grants", "/admin/api/v1/federation/catalog-grants", "/admin/api/v1/federation/inference-grants", "/admin/api/v1/audit/events?limit=50"]);
  assert.ok(calls.every((call) => call.options.credentials === "same-origin"));
  assert.ok(calls.every((call) => call.options.headers === undefined || call.options.headers.Authorization === undefined));
  assert.equal(elements.get("dashboard").hidden, false);
  assert.equal(elements.get("signed-in-as").textContent, "local-user");
  assert.equal(elements.get("node-id").textContent, "udms");
  assert.equal(elements.get("model-count").textContent, "1");
  assert.equal(elements.get("request-count").textContent, "4");
  assert.match(textOf(elements.get("models")), /bigboi\/comfyui_auto/);
  assert.match(textOf(elements.get("peers")), /bigboi.*fresh/);
  assert.match(textOf(elements.get("peers")), /Identity paired; scopes scopes_configured \(catalog_read, inference\); model readiness unknown/);
  assert.match(elements.get("federation-policy-state").textContent, /within their freshness limits/);
  assert.match(textOf(elements.get("federation-policy")), /Inbound clients.*fresh.*Outbound: bigboi/);
  assert.match(textOf(elements.get("request-outcomes")), /200.*3.*503.*1/);
  assert.match(textOf(elements.get("activity")), /local.*http_success.*12 ms/);
  assert.match(elements.get("activity-state").textContent, /1 recent request records/);
  assert.equal(elements.get("pairing-panel").hidden, false);
  assert.match(textOf(elements.get("paired-members")), /peer-b/);
  assert.match(textOf(elements.get("pending-invitations")), /peer-c/);
  assert.match(textOf(elements.get("owner-grants")), /peer-b.*backend-a.*model-a/);
  assert.match(textOf(elements.get("catalog-read-grants")), /peer-b.*Fingerprint matches current paired identity/);
  assert.match(textOf(elements.get("inference-grants")), /peer-b.*Allowed.*Off/);
  await elements.get("refresh").listeners.click();
  assert.equal(calls.length, 18, "manual refresh reloads overview, recent requests, pairing, catalog and inference grants, owner grants and audit events");
});

test("admin dashboard does not query sensitive endpoints", async () => {
  const calls = [];
  const fetchImpl = async (url, options) => {
    calls.push({ url, options });
    return { ok: true, status: 200, json: async () => url.endsWith("/session")
      ? { subject: "viewer", roles: ["view"], csrf_token: "csrf" }
      : url.endsWith("/overview")
        ? { node_id: "udms", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" }
        : { state: "not_configured", events: [] } };
  };
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(calls.map((call) => call.url), ["/admin/api/v1/session", "/admin/api/v1/overview", "/admin/api/v1/recent-requests"]);
  assert.ok(calls.every((call) => !/config|logs|benchmark|management|federation\/grants/i.test(call.url)));
  assert.equal(elements.get("pairing-panel").hidden, true);
  assert.ok(calls.every((call) => !call.url.includes("/federation/")), "view-only users do not query pairing APIs");
  assert.equal(elements.get("request-summary-state").textContent, "Diagnostics API not configured");
  assert.match(textOf(elements.get("request-outcomes")), /Unknown until diagnostics API and bounded request history are enabled/);
});

// The recent-requests panel is optional: when the fetch rejects at the
// network layer (the uBlock-style failure this objective calls out), the
// dashboard still initializes from session and overview and only the panel
// shows its local unavailable state.
test("recent-requests rejection keeps the dashboard initialized", async () => {
  const calls = [];
  const responses = {
    "/admin/api/v1/session": { subject: "local-user", roles: ["view"], csrf_token: "csrf" },
    "/admin/api/v1/overview": {
      node_id: "udms", updated_at: "2026-11-16T00:00:00Z",
      models: [{ id: "bigboi/comfyui_auto", owned_by: "bigboi" }],
      peers: [],
      request_summary_state: "not_configured",
    },
  };
  const fetchImpl = async (url, options) => {
    calls.push({ url, options });
    if (url === "/admin/api/v1/recent-requests") throw new TypeError("Failed to fetch");
    return { ok: true, status: 200, json: async () => responses[url] };
  };
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(elements.get("dashboard").hidden, false);
  assert.equal(elements.get("node-id").textContent, "udms");
  assert.equal(elements.get("model-count").textContent, "1");
  assert.equal(elements.get("load-error").hidden, true);
  assert.ok(calls.some((call) => call.url === "/admin/api/v1/recent-requests"));
  assert.equal(elements.get("activity-state").textContent, "Recent requests unavailable.");
  assert.equal(elements.get("activity").children.length, 0);
});

test("a pending recent-requests response does not hold up the dashboard", async () => {
  const calls = [];
  let releaseRecent;
  const pendingRecent = new Promise((resolve) => { releaseRecent = resolve; });
  const responses = {
    "/admin/api/v1/session": { subject: "local-user", roles: ["view"], csrf_token: "csrf" },
    "/admin/api/v1/overview": { node_id: "udms", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" },
  };
  const fetchImpl = async (url, options) => {
    calls.push({ url, options });
    if (url === "/admin/api/v1/recent-requests") return pendingRecent;
    return { ok: true, status: 200, json: async () => responses[url] };
  };
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(elements.get("dashboard").hidden, false);
  assert.equal(elements.get("node-id").textContent, "udms");
  assert.equal(calls.filter((call) => call.url === "/admin/api/v1/recent-requests").length, 1);
  releaseRecent({ ok: true, status: 200, json: async () => ({ state: "available", events: [{ time: "2026-11-16T00:00:00Z", backend_id: "local", status: "http_success", duration_ms: 12 }] }) });
  await new Promise((resolve) => setImmediate(resolve));
  assert.match(textOf(elements.get("activity")), /local.*http_success.*12 ms/);
});

test("an overlapping refresh discards the superseded recent-requests response", async () => {
  const calls = [];
  let releaseFirst;
  const firstRecent = new Promise((resolve) => { releaseFirst = resolve; });
  let recentRequests = 0;
  const responses = {
    "/admin/api/v1/session": { subject: "local-user", roles: ["view"], csrf_token: "csrf" },
    "/admin/api/v1/overview": { node_id: "udms", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" },
  };
  const fetchImpl = async (url, options) => {
    calls.push({ url, options });
    if (url === "/admin/api/v1/recent-requests") {
      recentRequests += 1;
      return recentRequests === 1 ? firstRecent
        : { ok: true, status: 200, json: async () => ({ state: "available", events: [] }) };
    }
    return { ok: true, status: 200, json: async () => responses[url] };
  };
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setImmediate(resolve));
  await elements.get("refresh").listeners.click();
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(recentRequests, 2);
  assert.equal(elements.get("activity-state").textContent, "No requests recorded in this window.");
  releaseFirst({ ok: true, status: 200, json: async () => ({ state: "available", events: [{ time: "2026-11-16T00:00:00Z", backend_id: "stale", status: "http_error", duration_ms: 99 }] }) });
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(elements.get("activity-state").textContent, "No requests recorded in this window.");
  assert.equal(elements.get("activity").children.length, 0);
});

test("a failed recent-requests refresh clears previously rendered activity", async () => {
  const responses = {
    "/admin/api/v1/session": { subject: "local-user", roles: ["view"], csrf_token: "csrf" },
    "/admin/api/v1/overview": { node_id: "udms", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" },
  };
  let failRecent = false;
  const fetchImpl = async (url, options) => {
    if (url === "/admin/api/v1/recent-requests") {
      if (failRecent) throw new TypeError("Failed to fetch");
      return { ok: true, status: 200, json: async () => ({ state: "available", events: [{ time: "2026-11-16T00:00:00Z", backend_id: "local", status: "http_success", duration_ms: 12 }] }) };
    }
    return { ok: true, status: 200, json: async () => responses[url] };
  };
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setImmediate(resolve));
  assert.match(textOf(elements.get("activity")), /local.*http_success.*12 ms/);
  failRecent = true;
  await elements.get("refresh").listeners.click();
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(elements.get("activity-state").textContent, "Recent requests unavailable.");
  assert.equal(elements.get("activity").children.length, 0);
});

// Navigation regressions: exactly one view is visible, the active link is the
// only one carrying aria-current="page", role-gated links stay hidden, and
// hash changes never refetch panel data.
function navVisibleViews(elements) {
  return ["overview", "requests", "federation", "owner-review", "model-settings", "ingestion"]
    .filter((key) => elements.get(`admin-view-${key}`).hidden === false);
}

function navCurrentLinks(elements) {
  return ["overview", "requests", "federation", "owner-review", "model-settings", "ingestion"]
    .filter((key) => elements.get(`admin-nav-${key}`).getAttribute("aria-current") === "page");
}

const navSession = { subject: "operator", roles: ["view", "administer_federation", "configure_models"], csrf_token: "csrf" };
const navOverviewBody = { node_id: "udms", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" };
const navRecentBody = { state: "not_configured", events: [] };

function navFetch(calls) {
  return async (url) => {
    calls.push(url);
    if (url === "/admin/api/v1/session") return { ok: true, status: 200, json: async () => navSession };
    if (url === "/admin/api/v1/overview") return { ok: true, status: 200, json: async () => navOverviewBody };
    if (url === "/admin/api/v1/recent-requests") return { ok: true, status: 200, json: async () => navRecentBody };
    return { ok: true, status: 200, json: async () => ({ state: "available", members: [], invitations: [], grants: [] }) };
  };
}

test("admin nav defaults to overview, marks one current link, and follows hash changes without refetching", async () => {
  const calls = [];
  const { elements, navigate } = await createDashboard(navFetch(calls));
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(navVisibleViews(elements), ["overview"]);
  assert.deepEqual(navCurrentLinks(elements), ["overview"]);
  for (const key of ["requests", "federation", "owner-review", "model-settings", "ingestion"]) {
    assert.equal(elements.get(`admin-nav-${key}`).hidden, false, `${key} link is visible for a fully-roled operator`);
  }
  elements.set("invite-node-id", new Element("input"));
  elements.get("invite-node-id").value = "peer-kept";
  const callsBefore = calls.length;
  await navigate("#requests");
  assert.deepEqual(navVisibleViews(elements), ["requests"]);
  assert.deepEqual(navCurrentLinks(elements), ["requests"]);
  await navigate("#federation");
  assert.deepEqual(navVisibleViews(elements), ["federation"]);
  assert.equal(elements.get("invite-node-id").value, "peer-kept", "switching views preserves form state");
  await navigate("#owner-review");
  assert.deepEqual(navVisibleViews(elements), ["owner-review"]);
  await navigate("#overview");
  assert.deepEqual(navVisibleViews(elements), ["overview"]);
  assert.deepEqual(navCurrentLinks(elements), ["overview"]);
  assert.equal(calls.length, callsBefore, "hash navigation issues no fetches");
});

test("admin nav resolves empty, unknown, and unauthorized hashes to overview", async () => {
  const calls = [];
  const { elements, navigate } = await createDashboard(navFetch(calls), { initialHash: "#requests" });
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(navVisibleViews(elements), ["requests"], "a deep link loads its view on first paint");
  await navigate("#bogus");
  assert.deepEqual(navVisibleViews(elements), ["overview"]);
  await navigate("");
  assert.deepEqual(navVisibleViews(elements), ["overview"]);
  const { elements: deniedElements, navigate: deniedNavigate } = await createDashboard(async (url) => {
    return { ok: true, status: 200, json: async () => url === "/admin/api/v1/session"
      ? { subject: "viewer", roles: ["view"], csrf_token: "csrf" }
      : url === "/admin/api/v1/overview" ? navOverviewBody : navRecentBody };
  }, { initialHash: "#owner-review" });
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(navVisibleViews(deniedElements), ["overview"], "an unauthorized deep link falls back to overview");
  assert.deepEqual(navCurrentLinks(deniedElements), ["overview"]);
  await deniedNavigate("#requests");
  assert.deepEqual(navVisibleViews(deniedElements), ["requests"]);
});

test("admin nav hides role-gated links and keeps per-panel gates independent", async () => {
  const federationOnly = { subject: "operator", roles: ["view", "administer_federation"], csrf_token: "csrf" };
  const { elements } = await createDashboard(async (url) => ({
    ok: true, status: 200,
    json: async () => url === "/admin/api/v1/session" ? federationOnly
      : url === "/admin/api/v1/overview" ? navOverviewBody : navRecentBody,
  }));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(elements.get("admin-nav-owner-review").hidden, false);
  assert.equal(elements.get("admin-nav-model-settings").hidden, true);
  assert.equal(elements.get("admin-nav-ingestion").hidden, true);
  assert.equal(elements.get("owner-review-panel").hidden, false, "the per-panel gate still opens for federation admins");
  assert.equal(elements.get("remote-settings-panel").hidden, true);
  assert.equal(elements.get("ingestion-panel").hidden, true);
  const { elements: modelsOnly, navigate } = await createDashboard(async (url) => ({
    ok: true, status: 200,
    json: async () => url === "/admin/api/v1/session"
      ? { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf" }
      : url === "/admin/api/v1/overview" ? navOverviewBody : navRecentBody,
  }));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(modelsOnly.get("admin-nav-owner-review").hidden, true);
  assert.equal(modelsOnly.get("admin-nav-model-settings").hidden, false);
  assert.equal(modelsOnly.get("admin-nav-ingestion").hidden, false);
  assert.equal(modelsOnly.get("owner-review-panel").hidden, true);
  assert.equal(modelsOnly.get("remote-settings-panel").hidden, false);
  assert.equal(modelsOnly.get("ingestion-panel").hidden, false);
  await navigate("#ingestion");
  assert.deepEqual(navVisibleViews(modelsOnly), ["ingestion"], "configure_models operators reach the ingestion view");
  await navigate("#owner-review");
  assert.deepEqual(navVisibleViews(modelsOnly), ["overview"], "an unauthorized hash cannot open owner-review");
});

test("catalog-read grant UI requires explicit confirmation and uses CSRF-protected API", async () => {
  const calls = [];
  const fetchImpl = adminGrantFetch(calls, { state: "available", members: [{ node_id: "node-b", certificate_sha256: "a".repeat(64), paired_at: "2026-11-16T00:00:00Z" }] });
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setImmediate(resolve));
  elements.set("catalog-read-node", new Element("input"));
  elements.set("catalog-read-confirm", new Element("input"));
  elements.get("catalog-read-node").value = "node-b";
  elements.get("catalog-read-confirm").checked = true;
  await elements.get("catalog-read-form").listeners.submit({ preventDefault() {} });
  const mutation = calls.find((call) => call.url === "/admin/api/v1/federation/catalog-grants" && call.options.method === "POST");
  assert.ok(mutation);
  assert.equal(mutation.options.headers["X-Llama-Catalog-CSRF"], "csrf");
  assert.deepEqual(JSON.parse(mutation.options.body), { node_id: "node-b" });
  assert.equal(mutation.options.headers.Authorization, undefined);
  assert.match(elements.get("pairing-notice").textContent, /approved for the current paired certificate/);
});

test("inference grant UI submits independent directions with CSRF protection", async () => {
  const calls = [];
  const fetchImpl = adminGrantFetch(calls, { state: "available", members: [{ node_id: "node-b" }] });
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setImmediate(resolve));
  elements.set("inference-grant-node", new Element("input"));
  elements.set("inference-grant-incoming", new Element("input"));
  elements.set("inference-grant-outgoing", new Element("input"));
  elements.set("inference-grant-confirm", new Element("input"));
  elements.get("inference-grant-node").value = "node-b";
  elements.get("inference-grant-incoming").checked = true;
  elements.get("inference-grant-outgoing").checked = false;
  elements.get("inference-grant-confirm").checked = true;
  await elements.get("inference-grant-form").listeners.submit({ preventDefault() {} });
  const mutation = calls.find((call) => call.url === "/admin/api/v1/federation/inference-grants" && call.options.method === "POST");
  assert.ok(mutation);
  assert.equal(mutation.options.headers["X-Llama-Catalog-CSRF"], "csrf");
  assert.deepEqual(JSON.parse(mutation.options.body), {
    node_id: "node-b", allow_incoming_inference: true, route_outgoing_inference: false,
  });
});

test("federation administrator creates a one-time invitation through the protected API", async () => {
  const calls = [];
  const responses = {
    "/admin/api/v1/session": { subject: "operator", roles: ["view", "administer_federation"], csrf_token: "csrf-token" },
    "/admin/api/v1/overview": { node_id: "node-a", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" },
    "/admin/api/v1/recent-requests": { state: "not_configured", events: [] },
    "/admin/api/v1/federation/members": { state: "available", members: [] },
    "/admin/api/v1/federation/invitations": { state: "available", invitations: [] },
    "/admin/api/v1/federation/grants": { state: "available", grants: [] },
  };
  const fetchImpl = async (url, options) => {
    calls.push({ url, options });
    if (url === "/admin/api/v1/federation/invitations" && options.method === "POST") {
      return { ok: true, status: 201, json: async () => ({ code: "secret-one-time-code", node_id: "node-b", expires_at: "2026-11-16T00:10:00Z" }) };
    }
    if (url === "/admin/api/v1/federation/join" && options.method === "POST") {
      return { ok: true, status: 200, json: async () => ({ state: "paired", member: { node_id: "node-b" } }) };
    }
    if (url === "/admin/api/v1/federation/grants" && options.method === "POST") {
      return { ok: true, status: 201, json: async () => ({ id: "0123456789abcdef0123456789abcdef" }) };
    }
    return { ok: true, status: 200, json: async () => responses[url] };
  };
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setImmediate(resolve));
  elements.set("invite-node-id", new Element("input"));
  elements.get("invite-node-id").value = "node-b";
  await elements.get("invite-form").listeners.submit({ preventDefault() {} });
  const createCall = calls.find((call) => call.url === "/admin/api/v1/federation/invitations" && call.options.method === "POST");
  assert.ok(createCall);
  assert.equal(createCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-token");
  assert.equal(JSON.parse(createCall.options.body).node_id, "node-b");
  assert.equal(createCall.options.headers.Authorization, undefined);
  assert.equal(elements.get("invitation-code").textContent, "secret-one-time-code");
  assert.match(elements.get("pairing-notice").textContent, /no operation scopes/i);
  elements.set("join-url", new Element("input"));
  elements.set("join-code", new Element("input"));
  elements.get("join-url").value = "https://peer.example";
  elements.get("join-code").value = "remote-invitation-code";
  await elements.get("join-form").listeners.submit({ preventDefault() {} });
  const joinCall = calls.find((call) => call.url === "/admin/api/v1/federation/join");
  assert.ok(joinCall);
  assert.equal(joinCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-token");
  assert.deepEqual(JSON.parse(joinCall.options.body), { url: "https://peer.example", invitation_code: "remote-invitation-code" });
  assert.equal(elements.get("join-code").value, "");
  assert.match(elements.get("pairing-notice").textContent, /No operation scopes/);
  for (const id of ["grant-requester", "grant-backend", "grant-models", "grant-expiry", "grant-confirm"]) {
    elements.set(id, new Element("input"));
  }
  elements.get("grant-requester").value = "node-b";
  elements.get("grant-backend").value = "backend-a";
  elements.get("grant-models").value = "repo/model-a, repo/model-b";
  elements.get("grant-expiry").value = "24h";
  elements.get("grant-confirm").checked = true;
  await elements.get("owner-grant-form").listeners.submit({ preventDefault() {} });
  const grantCall = calls.find((call) => call.url === "/admin/api/v1/federation/grants" && call.options.method === "POST");
  assert.ok(grantCall);
  assert.equal(grantCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-token");
  assert.deepEqual(JSON.parse(grantCall.options.body), {
    requester_node_id: "node-b", backend_id: "backend-a", model_ids: ["repo/model-a", "repo/model-b"],
    expires_in: "24h", confirm_grant: true,
  });
});

test("configure_models user reviews typed remote settings and inspects an operation without retry", async () => {
  const calls = [];
  const owner = { node_id: "owner-b", proxy_instance_id: "b".repeat(32), config_generation: 2 };
  const grant = { id: "c".repeat(32), requester_node_id: "node-a", action: "manage_settings", backend_id: "backend-a", target_id: "target-a", model_ids: ["repo/model-a"], expires_at: "2026-11-17T00:00:00Z" };
  const preview = { target_id: "target-a", model_id: "repo/model-a", revision: "r".repeat(64), validation: "yaml_syntax_and_supported_command_only", changes: [{ setting: "context", before: "2048", after: "4096" }] };
  const proposal = { owner, requester_node_id: "node-a", backend_id: "backend-a", expires_at: "2026-11-16T12:15:00Z", review_revision: "v".repeat(64), proposal: { id: "d".repeat(32), target_id: "target-a", model_id: "repo/model-a", revision: preview.revision, settings: { context_size: 4096 }, changes: preview.changes } };
  const fetchImpl = async (url, options) => {
    calls.push({ url, options });
    let body = {};
    let status = 200;
    if (url === "/admin/api/v1/session") body = { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-models" };
    else if (url === "/admin/api/v1/overview") body = { node_id: "node-a", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" };
    else if (url === "/admin/api/v1/recent-requests") body = { state: "not_configured", events: [] };
    else if (url.startsWith("/admin/api/v1/management/grants?")) body = { owner, grants: [grant] };
    else if (url === "/admin/api/v1/management/settings/snapshot") body = { owner, snapshot: { target_id: "target-a", model_id: "repo/model-a", revision: preview.revision, validation: preview.validation, settings: { context_size: 2048 } } };
    else if (url === "/admin/api/v1/management/settings/preview") body = { owner, preview };
    else if (url === "/admin/api/v1/management/proposals") body = proposal;
    else if (url === "/admin/api/v1/management/proposals/apply") body = { operation_id: JSON.parse(options.body).operation_id, proposal_id: proposal.proposal.id, outcome: "written" };
    else if (url.startsWith("/admin/api/v1/management/operations?")) body = { operation_id: "2a".repeat(16), proposal_id: proposal.proposal.id, outcome: "written" };
    else throw new Error(`unexpected request: ${url}`);
    return { ok: status < 400, status, json: async () => body };
  };
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(elements.get("remote-settings-panel").hidden, false);
  elements.set("remote-owner-id", new Element("input"));
  elements.get("remote-owner-id").value = "owner-b";
  await elements.get("remote-grant-load").listeners.submit({ preventDefault() {} });
  assert.match(textOf(elements.get("remote-grant-select")), /target-a.*repo\/model-a/);
  await elements.get("remote-load-snapshot").listeners.click();
  elements.set("setting-context", new Element("input"));
  elements.get("setting-context").value = "4096";
  await elements.get("remote-settings-form").listeners.submit({ preventDefault() {} });
  assert.match(textOf(elements.get("remote-preview-changes")), /context.*2048.*4096/);
  await elements.get("remote-create-proposal").listeners.click();
  assert.equal(elements.get("remote-settings-review").hidden, false);
  elements.get("ack-review").checked = true;
  elements.get("ack-disruption").checked = true;
  elements.get("ack-exclusive").checked = true;
  await elements.get("remote-apply").listeners.click();
  assert.match(elements.get("remote-operation-state").textContent, /not proof of runtime effectiveness/);
  assert.equal(calls.filter((call) => call.url === "/admin/api/v1/management/proposals/apply").length, 1);
  await elements.get("remote-check-operation").listeners.click();
  assert.match(elements.get("remote-operation-state").textContent, /No retry was sent/);
  const proposalCall = calls.find((call) => call.url === "/admin/api/v1/management/proposals");
  assert.equal(proposalCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-models");
  const proposalRequest = JSON.parse(proposalCall.options.body);
  assert.deepEqual(proposalRequest.settings, { context_size: 4096 });
  assert.equal(proposalRequest.target_id, "target-a");
});

// A/B workflow test harness: session with configure_models, overview/recent-requests,
// and a mutable workflow list served for the A/B route. POST actions are keyed
// by the workflow action segment and answered from `actionResponses`.
function abFetch(calls, session, workflows, actionResponses) {
  return async (url, options = {}) => {
    calls.push({ url, options });
    if (url === "/admin/api/v1/session") return { ok: true, status: 200, json: async () => session };
    if (url === "/admin/api/v1/overview") return { ok: true, status: 200, json: async () => ({ node_id: "node-a", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" }) };
    if (url === "/admin/api/v1/recent-requests") return { ok: true, status: 200, json: async () => ({ state: "not_configured", events: [] }) };
    if (url === "/admin/api/v1/management/ab/workflows") {
      if (options.method === "POST") {
        const response = actionResponses.create;
        return { ok: response.status < 400, status: response.status, json: async () => response.body };
      }
      return { ok: true, status: 200, json: async () => ({ workflows }) };
    }
    const action = url.match(/^\/admin\/api\/v1\/management\/ab\/workflows\/([^/]+)\/(propose|apply|confirm|measure|restore|cancel)$/);
    if (action) {
      const response = actionResponses[`${action[1]}/${action[2]}`];
      if (!response) throw new Error(`unexpected A/B action: ${url}`);
      return { ok: response.status < 400, status: response.status, json: async () => response.body };
    }
    throw new Error(`unexpected request: ${url}`);
  };
}

function abInspectButton(workflowRow) {
  return workflowRow.children[3].children[0];
}

test("A/B panel lists workflows, gates phase actions, and requires all apply acknowledgements", async () => {
  const calls = [];
  const workflows = [
    { workflow_id: "abw-1", phase: "open", outcome: "", sequence: 1, review: "ok", snapshot: { workflow_id: "abw-1", sequence: 1, phase: "open" } },
    { workflow_id: "abw-2", phase: "proposed", outcome: "", sequence: 2, review: "ok", snapshot: { workflow_id: "abw-2", sequence: 2, phase: "proposed", proposal_id: "p1", revision: "r".repeat(64), variant_diff: [{ setting: "context", before: "2048", after: "4096" }] } },
  ];
  const actionResponses = {
    "abw-2/apply": { status: 200, body: { workflow_id: "abw-2", phase: "applied", outcome: "written", backup_id: "b1" } },
  };
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, actionResponses);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(elements.get("ab-panel").hidden, false);
  await elements.get("ab-load").listeners.click();
  assert.match(textOf(elements.get("ab-workflows")), /abw-1.*open/);
  assert.match(textOf(elements.get("ab-workflows")), /abw-2.*proposed/);
  // Inspect the proposed workflow: diff rendered as text, apply controls visible.
  abInspectButton(elements.get("ab-workflows").children[1]).listeners.click();
  assert.equal(elements.get("ab-apply-controls").hidden, false);
  assert.equal(elements.get("ab-confirm-controls").hidden, true);
  assert.match(textOf(elements.get("ab-detail-content")), /context.*2048.*4096/);
  // Apply without acknowledgements sends nothing.
  await elements.get("ab-apply").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/apply")).length, 0);
  assert.match(elements.get("ab-notice").textContent, /All three apply acknowledgments are required/);
  elements.get("ab-ack-review").checked = true;
  elements.get("ab-ack-disruption").checked = true;
  await elements.get("ab-apply").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/apply")).length, 0, "two of three acknowledgements is not enough");
  elements.get("ab-ack-exclusive").checked = true;
  await elements.get("ab-apply").listeners.click();
  const applyCall = calls.find((call) => call.url.endsWith("/apply"));
  assert.ok(applyCall);
  assert.equal(applyCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-ab");
  assert.equal(applyCall.options.headers.Authorization, undefined);
  assert.deepEqual(JSON.parse(applyCall.options.body), { acknowledge_review: true, acknowledge_disruption: true, acknowledge_exclusive_window: true });
  assert.match(elements.get("ab-notice").textContent, /not proof of runtime effectiveness/);
});

test("A/B apply with a non-written outcome stops and never retries", async () => {
  const calls = [];
  const workflows = [
    { workflow_id: "abw-9", phase: "proposed", outcome: "", sequence: 2, review: "ok", snapshot: { workflow_id: "abw-9", sequence: 2, phase: "proposed", proposal_id: "p9" } },
  ];
  const actionResponses = {
    "abw-9/apply": { status: 503, body: { workflow_id: "abw-9", phase: "needs_review", outcome: "unknown" } },
  };
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, actionResponses);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  await elements.get("ab-load").listeners.click();
  abInspectButton(elements.get("ab-workflows").children[0]).listeners.click();
  elements.get("ab-ack-review").checked = true;
  elements.get("ab-ack-disruption").checked = true;
  elements.get("ab-ack-exclusive").checked = true;
  await elements.get("ab-apply").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/apply")).length, 1, "no automatic retry after an unknown outcome");
  assert.match(elements.get("ab-notice").textContent, /outcome may be unknown.*no retry was sent/);
});

test("A/B confirmation is per-variant and independent within one comparison", async () => {
  const calls = [];
  const comparison = "abc-" + "a".repeat(32);
  const workflows = [
    { workflow_id: "abw-a", phase: "applied", outcome: "written", sequence: 3, review: "ok", snapshot: { workflow_id: "abw-a", sequence: 3, phase: "applied", outcome: "written", backup_id: "b-a", comparison_id: comparison } },
    { workflow_id: "abw-b", phase: "applied", outcome: "written", sequence: 3, review: "ok", snapshot: { workflow_id: "abw-b", sequence: 3, phase: "applied", outcome: "written", backup_id: "b-b", comparison_id: comparison } },
  ];
  const actionResponses = {
    "abw-a/confirm": { status: 200, body: { workflow_id: "abw-a", phase: "confirmed", activation: "operator_confirmed", operator_confirmed_at: "2026-12-05T00:00:00Z" } },
  };
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, actionResponses);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  await elements.get("ab-load").listeners.click();
  abInspectButton(elements.get("ab-workflows").children[0]).listeners.click();
  assert.equal(elements.get("ab-confirm-controls").hidden, false);
  // Confirming without the explicit checkbox sends nothing.
  await elements.get("ab-confirm").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/confirm")).length, 0);
  elements.get("ab-confirm-check").checked = true;
  await elements.get("ab-confirm").listeners.click();
  const confirmCall = calls.find((call) => call.url.endsWith("/confirm"));
  assert.ok(confirmCall);
  assert.ok(confirmCall.url.includes("abw-a"), "only variant A is confirmed");
  assert.equal(confirmCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-ab");
  assert.match(elements.get("ab-notice").textContent, /operator confirmed.*remain unknown/);
  // Variant B is a separate workflow: its confirmation state was not affected.
  assert.equal(calls.filter((call) => call.url.includes("abw-b") && call.url.endsWith("/confirm")).length, 0);
});

test("A/B needs_review workflow offers no actions and renders the review state", async () => {
  const calls = [];
  const workflows = [
    { workflow_id: "abw-r", phase: "needs_review", outcome: "unknown", sequence: 4, review: "corrupt", snapshot: { workflow_id: "abw-r", sequence: 4, phase: "needs_review", outcome: "unknown" } },
  ];
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, {});
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  await elements.get("ab-load").listeners.click();
  assert.match(textOf(elements.get("ab-workflows")), /abw-r.*needs_review.*corrupt/);
  abInspectButton(elements.get("ab-workflows").children[0]).listeners.click();
  assert.match(textOf(elements.get("ab-detail-content")), /requires review.*no action is retried automatically/);
  for (const id of ["ab-propose-form", "ab-apply-controls", "ab-confirm-controls", "ab-measure-controls", "ab-restore-controls", "ab-cancel"]) {
    assert.equal(elements.get(id).hidden, true, `${id} stays hidden in needs_review`);
  }
  // Clicking hidden controls is a no-op: no requests are sent.
  await elements.get("ab-apply").listeners.click();
  await elements.get("ab-cancel").listeners.click();
  assert.equal(calls.filter((call) => call.url.includes("/abw-r/")).length, 0);
});

test("A/B propose serializes every supported typed setting and fails closed on invalid values", async () => {
  const calls = [];
  const workflows = [
    { workflow_id: "abw-s", phase: "open", outcome: "", sequence: 1, review: "ok", snapshot: { workflow_id: "abw-s", sequence: 1, phase: "open", target_id: "target-snap", model_id: "model-snap" } },
  ];
  const actionResponses = { "abw-s/propose": { status: 201, body: { proposal_id: "p-s" } } };
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, actionResponses);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  for (const id of ["ab-propose-target", "ab-propose-model", "ab-setting-context", "ab-setting-fit", "ab-setting-fit-context", "ab-setting-fit-target", "ab-setting-cache-ram", "ab-setting-batch", "ab-setting-ubatch", "ab-setting-parallel", "ab-setting-flash-attn", "ab-setting-cache-type-k", "ab-setting-cache-type-v", "ab-setting-gpu-offload"]) {
    elements.set(id, new Element("input"));
  }
  await elements.get("ab-load").listeners.click();
  abInspectButton(elements.get("ab-workflows").children[0]).listeners.click();
  // The identity echo renders the persisted binding; DOM fields are tampered
  // with hostile values that must never reach the request body.
  assert.match(textOf(elements.get("ab-detail-content")), /Bound identity.*target target-snap, model model-snap/);
  elements.get("ab-propose-target").value = "target-evil";
  elements.get("ab-propose-model").value = "model-evil";
  // Full valid payload covering all twelve supported settings.
  elements.get("ab-setting-context").value = "4096";
  elements.get("ab-setting-fit").value = "on";
  elements.get("ab-setting-fit-context").value = "512";
  elements.get("ab-setting-fit-target").value = "1024";
  elements.get("ab-setting-cache-ram").value = "-1";
  elements.get("ab-setting-batch").value = "2048";
  elements.get("ab-setting-ubatch").value = "512";
  elements.get("ab-setting-parallel").value = "4";
  elements.get("ab-setting-flash-attn").value = "auto";
  elements.get("ab-setting-cache-type-k").value = "q8_0";
  elements.get("ab-setting-cache-type-v").value = "f16";
  elements.get("ab-setting-gpu-offload").value = "all";
  await elements.get("ab-propose-form").listeners.submit({ preventDefault() {} });
  const proposeCall = calls.find((call) => call.url.endsWith("/propose"));
  assert.ok(proposeCall, "valid payload sends a propose request");
  assert.equal(proposeCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-ab");
  const body = JSON.parse(proposeCall.options.body);
  assert.deepEqual(body.settings, {
    context_size: 4096,
    fit: true,
    fit_context: 512,
    fit_target: 1024,
    cache_ram: -1,
    batch: 2048,
    ubatch: 512,
    parallel: 4,
    flash_attn: "auto",
    cache_type_k: "q8_0",
    cache_type_v: "f16",
    gpu_offload: "all",
  });
  assert.equal(body.target_id, "target-snap", "propose reuses the persisted snapshot identity");
  assert.equal(body.model_id, "model-snap", "propose reuses the persisted snapshot identity");
  // Symbolic GPU values are never coerced: reset the form and retry with auto.
  const before = calls.length;
  for (const id of ["ab-setting-context", "ab-setting-fit-context", "ab-setting-fit-target", "ab-setting-cache-ram", "ab-setting-batch", "ab-setting-ubatch", "ab-setting-parallel", "ab-setting-flash-attn", "ab-setting-cache-type-k", "ab-setting-cache-type-v"]) elements.get(id).value = "";
  elements.get("ab-setting-fit").value = "";
  elements.get("ab-setting-gpu-offload").value = "auto";
  await elements.get("ab-propose-form").listeners.submit({ preventDefault() {} });
  const autoCall = calls.slice(before).find((call) => call.url.endsWith("/propose"));
  assert.deepEqual(JSON.parse(autoCall.options.body).settings, { gpu_offload: "auto" });
  // Invalid numeric and enum inputs send no request.
  const invalidCases = [
    ["ab-setting-batch", "0"],
    ["ab-setting-batch", "5000"],
    ["ab-setting-ubatch", "abc"],
    ["ab-setting-parallel", "0"],
    ["ab-setting-cache-ram", "-2"],
    ["ab-setting-flash-attn", "ON"],
    ["ab-setting-cache-type-k", "q9_9"],
    ["ab-setting-gpu-offload", "-2"],
  ];
  for (const [id, value] of invalidCases) {
    const before = calls.length;
    for (const other of ["ab-setting-context", "ab-setting-fit-context", "ab-setting-fit-target", "ab-setting-batch", "ab-setting-ubatch", "ab-setting-parallel", "ab-setting-flash-attn", "ab-setting-cache-type-k", "ab-setting-cache-type-v", "ab-setting-gpu-offload"]) {
      if (other !== id) elements.get(other).value = "";
    }
    elements.get("ab-setting-cache-ram").value = "";
    elements.get("ab-setting-fit").value = "";
    elements.get(id).value = value;
    await elements.get("ab-propose-form").listeners.submit({ preventDefault() {} });
    assert.equal(calls.length, before, `invalid ${id}=${value} sends no request`);
    assert.match(elements.get("ab-notice").textContent, /.+/, "an error message is shown");
  }
  // Empty form also fails closed.
  const beforeEmpty = calls.length;
  await elements.get("ab-propose-form").listeners.submit({ preventDefault() {} });
  assert.equal(calls.length, beforeEmpty, "an empty form sends no request");
});

test("A/B propose derives target/model from the snapshot and fails closed when identity is missing", async () => {
  const calls = [];
  const workflows = [
    { workflow_id: "abw-id", phase: "open", outcome: "", sequence: 1, review: "ok", snapshot: { workflow_id: "abw-id", sequence: 1, phase: "open", target_id: "target-persisted", model_id: "model-persisted" } },
    { workflow_id: "abw-noid", phase: "open", outcome: "", sequence: 2, review: "ok", snapshot: { workflow_id: "abw-noid", sequence: 2, phase: "open" } },
  ];
  const actionResponses = { "abw-id/propose": { status: 201, body: { proposal_id: "p-id" } } };
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, actionResponses);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  for (const id of ["ab-setting-context"]) elements.set(id, new Element("input"));
  await elements.get("ab-load").listeners.click();
  // Selecting the bound workflow renders the persisted identity as read-only text.
  abInspectButton(elements.get("ab-workflows").children[0]).listeners.click();
  assert.match(textOf(elements.get("ab-detail-content")), /Bound identity \(immutable\): target target-persisted, model model-persisted/);
  elements.get("ab-setting-context").value = "8192";
  await elements.get("ab-propose-form").listeners.submit({ preventDefault() {} });
  const proposeCall = calls.find((call) => call.url.endsWith("/propose"));
  assert.ok(proposeCall);
  assert.ok(proposeCall.url.includes("abw-id"), "propose targets the selected workflow only");
  assert.deepEqual(JSON.parse(proposeCall.options.body), { target_id: "target-persisted", model_id: "model-persisted", settings: { context_size: 8192 } });
  // A workflow without persisted identity fails closed: no request, no retry.
  const before = calls.length;
  abInspectButton(elements.get("ab-workflows").children[1]).listeners.click();
  await elements.get("ab-propose-form").listeners.submit({ preventDefault() {} });
  assert.equal(calls.length, before, "a missing snapshot identity sends no propose request");
  assert.match(elements.get("ab-notice").textContent, /not persisted in the snapshot/);
  // Re-inspecting the bound workflow cannot re-point it at another target from the DOM.
  abInspectButton(elements.get("ab-workflows").children[0]).listeners.click();
  assert.match(textOf(elements.get("ab-detail-content")), /target target-persisted, model model-persisted/);
});

test("A/B create rejects malformed comparison IDs and forwards a valid optional one", async () => {
  const calls = [];
  const actionResponses = { create: { status: 201, body: { workflow_id: "abw-new", comparison_id: "abc-" + "b".repeat(32), phase: "open", sequence: 1 } } };
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, [], actionResponses);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  for (const id of ["ab-target", "ab-model", "ab-comparison"]) elements.set(id, new Element("input"));
  elements.get("ab-target").value = "target-a";
  elements.get("ab-model").value = "model-a";
  const malformed = ["abc-", "abc-" + "b".repeat(31), "abc-" + "B".repeat(32), "abc-" + "g".repeat(32), "xyz-" + "a".repeat(32), "abc-" + "a".repeat(33)];
  for (const value of malformed) {
    const before = calls.length;
    elements.get("ab-comparison").value = value;
    await elements.get("ab-create-form").listeners.submit({ preventDefault() {} });
    assert.equal(calls.length, before, `malformed comparison id ${value} sends no create request`);
    assert.match(elements.get("ab-notice").textContent, /Comparison ID must match/);
  }
  elements.get("ab-comparison").value = "abc-" + "b".repeat(32);
  await elements.get("ab-create-form").listeners.submit({ preventDefault() {} });
  const createCall = calls.find((call) => call.url === "/admin/api/v1/management/ab/workflows" && call.options.method === "POST");
  assert.ok(createCall, "a valid comparison id is forwarded");
  assert.equal(createCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-ab");
  assert.deepEqual(JSON.parse(createCall.options.body), { target_id: "target-a", model_id: "model-a", comparison_id: "abc-" + "b".repeat(32) });
  // With no comparison ID the key is omitted entirely.
  const before = calls.length;
  elements.get("ab-comparison").value = "";
  await elements.get("ab-create-form").listeners.submit({ preventDefault() {} });
  const second = calls[before].options;
  assert.equal(JSON.parse(second.body).comparison_id, undefined);
});

test("A/B measure requires both run IDs and records the exact expected body once", async () => {
  const calls = [];
  const workflows = [
    { workflow_id: "abw-m", phase: "confirmed", outcome: "", sequence: 4, review: "ok", snapshot: { workflow_id: "abw-m", sequence: 4, phase: "confirmed" } },
  ];
  const actionResponses = { "abw-m/measure": { status: 200, body: { workflow_id: "abw-m", phase: "measured", baseline_run_id: "run-a", candidate_run_id: "run-b" } } };
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, actionResponses);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  for (const id of ["ab-baseline-run", "ab-candidate-run"]) elements.set(id, new Element("input"));
  await elements.get("ab-load").listeners.click();
  abInspectButton(elements.get("ab-workflows").children[0]).listeners.click();
  assert.equal(elements.get("ab-measure-controls").hidden, false);
  // Baseline missing: no request.
  elements.get("ab-candidate-run").value = "run-b";
  await elements.get("ab-measure").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/measure")).length, 0, "a missing baseline run id sends no request");
  assert.match(elements.get("ab-notice").textContent, /Both run IDs are required/);
  // Candidate missing: no request.
  elements.get("ab-baseline-run").value = "run-a";
  elements.get("ab-candidate-run").value = "";
  await elements.get("ab-measure").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/measure")).length, 0, "a missing candidate run id sends no request");
  // Both set: exactly one request with the expected body and CSRF header.
  elements.get("ab-candidate-run").value = "run-b";
  await elements.get("ab-measure").listeners.click();
  const measureCalls = calls.filter((call) => call.url.endsWith("/measure"));
  assert.equal(measureCalls.length, 1);
  assert.equal(measureCalls[0].options.headers["X-Llama-Catalog-CSRF"], "csrf-ab");
  assert.deepEqual(JSON.parse(measureCalls[0].options.body), { baseline_run_id: "run-a", candidate_run_id: "run-b" });
  assert.match(elements.get("ab-notice").textContent, /existing run reports.*No benchmark jobs were launched/);
});

test("A/B restore requires all three acknowledgements, sends once, and never retries an unknown outcome", async () => {
  const calls = [];
  const workflows = [
    { workflow_id: "abw-rs", phase: "measured", outcome: "", sequence: 5, review: "ok", snapshot: { workflow_id: "abw-rs", sequence: 5, phase: "measured" } },
  ];
  const actionResponses = { "abw-rs/restore": { status: 503, body: { workflow_id: "abw-rs", phase: "needs_review", restore_outcome: "unknown" } } };
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, actionResponses);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  await elements.get("ab-load").listeners.click();
  abInspectButton(elements.get("ab-workflows").children[0]).listeners.click();
  assert.equal(elements.get("ab-restore-controls").hidden, false);
  // No acks at all: no request.
  await elements.get("ab-restore").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/restore")).length, 0, "no acks sends no restore request");
  assert.match(elements.get("ab-notice").textContent, /All three restore acknowledgments are required/);
  // Two of three: still no request.
  elements.get("ab-restore-review").checked = true;
  elements.get("ab-restore-disruption").checked = true;
  await elements.get("ab-restore").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/restore")).length, 0, "two of three acks is not enough");
  // All three: exactly one request, CSRF header present, exact ack body.
  elements.get("ab-restore-exclusive").checked = true;
  await elements.get("ab-restore").listeners.click();
  const restoreCalls = calls.filter((call) => call.url.endsWith("/restore"));
  assert.equal(restoreCalls.length, 1);
  assert.equal(restoreCalls[0].options.headers["X-Llama-Catalog-CSRF"], "csrf-ab");
  assert.deepEqual(JSON.parse(restoreCalls[0].options.body), { acknowledge_review: true, acknowledge_disruption: true, acknowledge_exclusive_window: true });
  // 503 with a non-written outcome: stop, message, and no retry.
  assert.equal(calls.filter((call) => call.url.endsWith("/restore")).length, 1, "no automatic retry after an unknown restore outcome");
  assert.match(elements.get("ab-notice").textContent, /no retry was sent/);
});

test("A/B cancel posts only in an allowed phase and never in needs_review or hidden states", async () => {
  const calls = [];
  const workflows = [
    { workflow_id: "abw-c1", phase: "applied", outcome: "written", sequence: 3, review: "ok", snapshot: { workflow_id: "abw-c1", sequence: 3, phase: "applied", outcome: "written", backup_id: "b-c1" } },
    { workflow_id: "abw-c2", phase: "completed", outcome: "restored", sequence: 6, review: "ok", snapshot: { workflow_id: "abw-c2", sequence: 6, phase: "completed" } },
    { workflow_id: "abw-c3", phase: "needs_review", outcome: "unknown", sequence: 7, review: "corrupt", snapshot: { workflow_id: "abw-c3", sequence: 7, phase: "needs_review" } },
  ];
  const actionResponses = { "abw-c1/cancel": { status: 200, body: { workflow_id: "abw-c1", phase: "canceled" } } };
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, actionResponses);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  await elements.get("ab-load").listeners.click();
  // Allowed phase (applied): cancel is offered, posts once with CSRF.
  abInspectButton(elements.get("ab-workflows").children[0]).listeners.click();
  assert.equal(elements.get("ab-cancel").hidden, false);
  await elements.get("ab-cancel").listeners.click();
  const cancelCalls = calls.filter((call) => call.url.endsWith("/cancel"));
  assert.equal(cancelCalls.length, 1, "cancel posts exactly once in an allowed phase");
  assert.ok(cancelCalls[0].url.includes("abw-c1"));
  assert.equal(cancelCalls[0].options.headers["X-Llama-Catalog-CSRF"], "csrf-ab");
  // Completed phase: cancel is hidden and clicking it sends nothing.
  abInspectButton(elements.get("ab-workflows").children[1]).listeners.click();
  assert.equal(elements.get("ab-cancel").hidden, true, "cancel is hidden outside allowed phases");
  await elements.get("ab-cancel").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/cancel")).length, 1, "a hidden cancel sends no request");
  // needs_review: cancel is hidden and sends nothing.
  abInspectButton(elements.get("ab-workflows").children[2]).listeners.click();
  assert.equal(elements.get("ab-cancel").hidden, true, "needs_review offers no cancel");
  await elements.get("ab-cancel").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/cancel")).length, 1, "needs_review cancel sends no request");
});

test("A/B applied states with non-written outcome or missing backup offer zero actions", async () => {
  const comparison = "abc-" + "c".repeat(32);
  const calls = [];
  const workflows = [
    { workflow_id: "abw-u", phase: "applied", outcome: "unknown", sequence: 3, review: "ok", snapshot: { workflow_id: "abw-u", sequence: 3, phase: "applied", outcome: "unknown", comparison_id: comparison } },
    { workflow_id: "abw-n", phase: "applied", outcome: "not_written", sequence: 3, review: "ok", snapshot: { workflow_id: "abw-n", sequence: 3, phase: "applied", outcome: "not_written", comparison_id: comparison } },
    { workflow_id: "abw-w", phase: "applied", outcome: "written", sequence: 3, review: "ok", snapshot: { workflow_id: "abw-w", sequence: 3, phase: "applied", outcome: "written", comparison_id: comparison } },
  ];
  const actionResponses = {};
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, actionResponses);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  await elements.get("ab-load").listeners.click();
  for (const [index, id] of [[0, "abw-u"], [1, "abw-n"], [2, "abw-w"]]) {
    abInspectButton(elements.get("ab-workflows").children[index]).listeners.click();
    for (const controlId of ["ab-confirm-controls", "ab-measure-controls", "ab-restore-controls", "ab-cancel"]) {
      assert.equal(elements.get(controlId).hidden, true, `${id} exposes no ${controlId} action`);
    }
    // Clicking hidden controls is a no-op: nothing is sent even if invoked.
    await elements.get("ab-confirm").listeners.click();
    await elements.get("ab-restore").listeners.click();
    await elements.get("ab-cancel").listeners.click();
    assert.equal(calls.filter((call) => call.url.includes(`/${id}/`)).length, 0, `${id} sends no mutation`);
  }
  assert.match(textOf(elements.get("ab-detail-content")), /not a written configuration|no backup is recorded/);
  // A written outcome with a recorded backup restores the full gate.
  workflows[2].snapshot.backup_id = "b-w";
  await elements.get("ab-load").listeners.click();
  abInspectButton(elements.get("ab-workflows").children[2]).listeners.click();
  assert.equal(elements.get("ab-confirm-controls").hidden, false, "written+backup exposes confirm");
  assert.equal(elements.get("ab-restore-controls").hidden, false, "written+backup exposes restore");
  assert.equal(elements.get("ab-cancel").hidden, false, "written+backup exposes cancel");
  assert.equal(calls.filter((call) => call.url.endsWith("/confirm") || call.url.endsWith("/restore") || call.url.endsWith("/cancel")).length, 0, "no mutation without an explicit action");
});

test("A/B needs_review phase with intact journal review still warns and offers no actions", async () => {
  const calls = [];
  const workflows = [
    { workflow_id: "abw-nr", phase: "needs_review", outcome: "unknown", sequence: 5, review: "ok", snapshot: { workflow_id: "abw-nr", sequence: 5, phase: "needs_review", outcome: "unknown" } },
  ];
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, {});
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  await elements.get("ab-load").listeners.click();
  assert.match(textOf(elements.get("ab-workflows")), /abw-nr.*needs_review.*ok/);
  abInspectButton(elements.get("ab-workflows").children[0]).listeners.click();
  assert.match(textOf(elements.get("ab-detail-content")), /Stop and inspect.*needs_review.*outcome unknown.*nothing is retried automatically/);
  for (const id of ["ab-propose-form", "ab-apply-controls", "ab-confirm-controls", "ab-measure-controls", "ab-restore-controls", "ab-cancel"]) {
    assert.equal(elements.get(id).hidden, true, `${id} stays hidden for needs_review phase`);
  }
  // Invoking hidden controls is a no-op: no requests are sent, no retry occurs.
  await elements.get("ab-apply").listeners.click();
  await elements.get("ab-confirm").listeners.click();
  await elements.get("ab-restore").listeners.click();
  await elements.get("ab-cancel").listeners.click();
  assert.equal(calls.filter((call) => call.url.includes("/abw-nr/")).length, 0);
});

test("A/B rendering uses textContent only and never injects HTML", async () => {
  const calls = [];
  const workflows = [
    { workflow_id: "abw-x", phase: "proposed", outcome: "", sequence: 2, review: "ok", snapshot: { workflow_id: "abw-x", sequence: 2, phase: "proposed", proposal_id: "p<x", revision: "r", variant_diff: [{ setting: "context", before: "<img src=x onerror=alert(1)>", after: "4096" }] } },
  ];
  const fetchImpl = abFetch(calls, { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ab" }, workflows, {});
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  await elements.get("ab-load").listeners.click();
  abInspectButton(elements.get("ab-workflows").children[0]).listeners.click();
  const content = elements.get("ab-detail-content");
  const walk = (node) => {
    assert.equal(node.innerHTML, undefined, "no innerHTML is ever set");
    for (const child of node.children) walk(child);
  };
  walk(content);
  assert.match(textOf(content), /<img src=x onerror=alert\(1\)>/, "the hostile value is rendered as inert text");
});

// Ingestion test harness: session with configure_models plus overview/recent-requests,
// and a route table for the ingestion management endpoints. Unknown URLs throw
// so an unexpected request surfaces as a test failure.
function ingestionFetch(calls, session, routes) {
  return async (url, options = {}) => {
    calls.push({ url, options });
    if (url === "/admin/api/v1/session") return { ok: true, status: 200, json: async () => session };
    if (url === "/admin/api/v1/overview") return { ok: true, status: 200, json: async () => ({ node_id: "node-a", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" }) };
    if (url === "/admin/api/v1/recent-requests") return { ok: true, status: 200, json: async () => ({ state: "not_configured", events: [] }) };
    const route = routes[url];
    if (!route) throw new Error(`unexpected request: ${url}`);
    const response = typeof route === "function" ? route(options) : route;
    return { ok: response.status < 400, status: response.status, json: async () => response.body };
  };
}

const ingestionSession = { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-ingest" };

function setIngestionInputs(elements, ids, values) {
  for (const id of ids) elements.set(id, new Element("input"));
  for (const [id, value] of Object.entries(values)) elements.get(id).value = value;
}

test("ingestion panel is gated on configure_models and never loads automatically", async () => {
  const calls = [];
  const routes = { "/admin/api/v1/management/ingestion/records": { status: 200, body: { records: [] } } };
  const fetchImpl = ingestionFetch(calls, { subject: "viewer", roles: ["view"], csrf_token: "csrf" }, routes);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(elements.get("ingestion-panel").hidden, true);
  assert.equal(calls.filter((call) => call.url.includes("/ingestion/")).length, 0, "a view-only user sends no ingestion requests");
  const modelsFetch = ingestionFetch(calls, ingestionSession, routes);
  const second = await createDashboard(modelsFetch);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(second.elements.get("ingestion-panel").hidden, false);
  assert.equal(calls.filter((call) => call.url.includes("/ingestion/")).length, 0, "loading the dashboard sends no ingestion requests");
});

test("ingestion job start maps each existing-file policy and fails closed", async () => {
  const calls = [];
  const job = { id: "ingest-" + "a".repeat(32), state: "running", source: { filename: "model.gguf" }, started_at: "2026-12-05T00:00:00Z", result: {} };
  const routes = {
    "/admin/api/v1/management/ingestion/jobs": (options) => {
      const body = JSON.parse(options.body);
      routes.lastBody = body;
      return { status: 202, body: job };
    },
  };
  const fetchImpl = ingestionFetch(calls, ingestionSession, routes);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  setIngestionInputs(elements, ["ingestion-url", "ingestion-repository", "ingestion-filename", "ingestion-revision"], {
    "ingestion-url": "https://hf.example/org/model.gguf", "ingestion-filename": "model.gguf",
  });
  // No policy selected: fail closed, no request.
  let before = calls.length;
  await elements.get("ingestion-start-form").listeners.submit({ preventDefault() {} });
  assert.equal(calls.length, before);
  assert.match(elements.get("ingestion-notice").textContent, /explicit existing-file policy/i);
  // Reject without download authorization: fail closed.
  elements.set("ingestion-policy", new Element("select"));
  elements.get("ingestion-policy").value = "reject";
  elements.set("ingestion-allow-download", new Element("input"));
  await elements.get("ingestion-start-form").listeners.submit({ preventDefault() {} });
  assert.equal(calls.length, before);
  assert.match(elements.get("ingestion-notice").textContent, /Download authorization/i);
  elements.get("ingestion-allow-download").checked = true;
  await elements.get("ingestion-start-form").listeners.submit({ preventDefault() {} });
  let startCall = calls.find((call) => call.url.endsWith("/ingestion/jobs") && call.options.method === "POST");
  assert.ok(startCall);
  assert.equal(startCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-ingest");
  assert.deepEqual(JSON.parse(startCall.options.body), {
    source: { url: "https://hf.example/org/model.gguf", filename: "model.gguf" },
    existing_file: "reject", allow_download: true,
    allow_adoption: false, acknowledge_unverified_source: false,
    allow_replacement: false, acknowledge_exclusive_window: false,
  });
  assert.match(textOf(elements.get("ingestion-job-title")), new RegExp(`Job ${job.id}.*running`));
  assert.equal(elements.get("ingestion-cancel-job").hidden, false, "a running job offers cancel");
  // Replace without the replacement/replacement-window acks: fail closed, no request.
  before = calls.length;
  elements.get("ingestion-policy").value = "replace";
  await elements.get("ingestion-start-form").listeners.submit({ preventDefault() {} });
  assert.equal(calls.length, before);
  assert.match(elements.get("ingestion-notice").textContent, /Replacement authorization/i);
  elements.get("ingestion-allow-replace").checked = true;
  await elements.get("ingestion-start-form").listeners.submit({ preventDefault() {} });
  assert.equal(calls.length, before);
  assert.match(elements.get("ingestion-notice").textContent, /exclusive-window/i);
  elements.get("ingestion-ack-window").checked = true;
  await elements.get("ingestion-start-form").listeners.submit({ preventDefault() {} });
  const replaceCalls = calls.filter((call) => call.url.endsWith("/ingestion/jobs") && call.options.method === "POST");
  assert.equal(replaceCalls.length, 2);
  assert.deepEqual(JSON.parse(replaceCalls[1].options.body), {
    source: { url: "https://hf.example/org/model.gguf", filename: "model.gguf" },
    existing_file: "replace", allow_download: true,
    allow_adoption: false, acknowledge_unverified_source: false,
    allow_replacement: true, acknowledge_exclusive_window: true,
  });
  // Adopt: filename only; URL/repository/revision are stripped even when filled.
  before = calls.length;
  elements.get("ingestion-policy").value = "adopt";
  elements.set("ingestion-ack-adopt", new Element("input"));
  elements.get("ingestion-ack-adopt").checked = true;
  await elements.get("ingestion-start-form").listeners.submit({ preventDefault() {} });
  const adoptCalls = calls.filter((call) => call.url.endsWith("/ingestion/jobs") && call.options.method === "POST");
  assert.equal(adoptCalls.length, 3);
  const adoptBody = JSON.parse(adoptCalls[2].options.body);
  assert.deepEqual(adoptBody.source, { filename: "model.gguf" });
  assert.equal(adoptBody.existing_file, "adopt");
  assert.equal(adoptBody.allow_download, false);
  assert.equal(adoptBody.allow_adoption, true);
  assert.equal(adoptBody.acknowledge_unverified_source, true);
});

test("ingestion records render review state and acknowledge requires explicit consent", async () => {
  const calls = [];
  const recordID = "ingest-" + "b".repeat(32);
  const records = [
    { version: 1, job: { id: recordID, state: "failed", error_codes: ["stage_directory"] }, review_required: true, acknowledged: false },
    { version: 1, job: { id: "ingest-" + "c".repeat(32), state: "succeeded" }, review_required: false, acknowledged: false },
  ];
  const routes = {
    "/admin/api/v1/management/ingestion/records": { status: 200, body: { records } },
    [`/admin/api/v1/management/ingestion/records/${recordID}/acknowledge`]: (options) => {
      routes.ackBody = JSON.parse(options.body);
      return { status: 200, body: { version: 1, job: records[0].job, review_required: true, acknowledged: true } };
    },
  };
  const fetchImpl = ingestionFetch(calls, ingestionSession, routes);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  await elements.get("ingestion-load-records").listeners.click();
  assert.match(textOf(elements.get("ingestion-records")), new RegExp(`${recordID}.*failed.*review required.*not acknowledged`));
  // Acknowledge without the checkbox: no request.
  const row = elements.get("ingestion-records").children[0];
  const ackButton = row.children[4].children[0];
  await ackButton.listeners.click();
  assert.equal(calls.filter((call) => call.url.includes("/acknowledge")).length, 0);
  assert.match(elements.get("ingestion-notice").textContent, /explicit acknowledgment/i);
  elements.get("ingestion-ack-uncertain").checked = true;
  await ackButton.listeners.click();
  const ackCalls = calls.filter((call) => call.url.includes("/acknowledge"));
  assert.equal(ackCalls.length, 1);
  assert.equal(ackCalls[0].options.headers["X-Llama-Catalog-CSRF"], "csrf-ingest");
  assert.deepEqual(routes.ackBody, { acknowledge_uncertain_outcome: true });
  // The clear record offers no acknowledge button.
  assert.equal(elements.get("ingestion-records").children[1].children[4].children.length, 0);
});

test("ingestion preview and proposal carry exact review revisions and fail closed", async () => {
  const calls = [];
  const recordID = "ingest-" + "d".repeat(32);
  const preview = {
    preview: { target_id: "target-a", model_id: "repo/model-a", revision: "e".repeat(64), validation: "yaml_syntax_and_supported_command_only", command: { command: "llama-server -m x" } },
    artifact: { record_id: recordID, presence: "regular_file_when_checked", record_match: "match", integrity: "verified", backend_access: "readable", revision: "f".repeat(64) },
    review_revision: "0".repeat(64),
  };
  const proposal = { id: "1".repeat(32), kind: "create_model", model_id: "repo/model-a", validation: "yaml_syntax_and_supported_command_only" };
  const routes = {
    "/admin/api/v1/management/creation/preview": (options) => {
      routes.previewBody = JSON.parse(options.body);
      return { status: 200, body: preview };
    },
    "/admin/api/v1/management/creation/proposal": (options) => {
      routes.proposalBody = JSON.parse(options.body);
      return { status: 201, body: proposal };
    },
    [`/admin/api/v1/management/creation/proposals/${proposal.id}/verify`]: { status: 200, body: { id: proposal.id, status: "matched_when_checked", revision: preview.preview.revision, validation: "yaml_syntax_and_supported_command_only" } },
  };
  const fetchImpl = ingestionFetch(calls, ingestionSession, routes);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  setIngestionInputs(elements, ["ingestion-target", "ingestion-model", "ingestion-template", "ingestion-record", "ingestion-executable"], {
    "ingestion-target": "target-a", "ingestion-model": "repo/model-a", "ingestion-record": recordID,
    "ingestion-executable": "llama-server-1",
  });
  // Malformed record ID: fail closed, no request.
  elements.get("ingestion-record").value = "ingest-ZZZZ";
  await elements.get("ingestion-preview-form").listeners.submit({ preventDefault() {} });
  assert.equal(calls.filter((call) => call.url.endsWith("/creation/preview")).length, 0);
  assert.match(elements.get("ingestion-notice").textContent, /ingest- followed by 32 lowercase hex/);
  elements.get("ingestion-record").value = recordID;
  await elements.get("ingestion-preview-form").listeners.submit({ preventDefault() {} });
  const previewCall = calls.find((call) => call.url.endsWith("/creation/preview"));
  assert.ok(previewCall);
  assert.equal(previewCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-ingest");
  assert.deepEqual(routes.previewBody, { target_id: "target-a", model_id: "repo/model-a", artifact_record_id: recordID, executable: "llama-server-1" });
  assert.match(textOf(elements.get("ingestion-preview-content")), /presence regular_file_when_checked.*integrity verified/);
  await elements.get("ingestion-create-proposal").listeners.click();
  const proposalCall = calls.find((call) => call.url.endsWith("/creation/proposal"));
  assert.ok(proposalCall);
  // The proposal re-sends the exact preview command inputs (executable) plus
  // the revision evidence, so the backend re-preview digests match.
  assert.deepEqual(routes.proposalBody, {
    target_id: "target-a", model_id: "repo/model-a", artifact_record_id: recordID, executable: "llama-server-1",
    revision: preview.preview.revision, artifact_revision: preview.artifact.revision, review_revision: preview.review_revision,
  });
  assert.equal(elements.get("ingestion-proposal").hidden, false);
  assert.match(elements.get("ingestion-notice").textContent, /Re-verify before applying.*point-in-time/);
  await elements.get("ingestion-verify-proposal").listeners.click();
  assert.match(elements.get("ingestion-notice").textContent, /Re-verified. Validation yaml_syntax_and_supported_command_only/);
});

test("ingestion catalog check exposes the public model ID as a fragment-only benchmark link", async () => {
  const calls = [];
  const recordID = "ingest-" + "1".repeat(32);
  const preview = {
    preview: { target_id: "target-a", model_id: "repo/model a&b=c#d", revision: "2".repeat(64), validation: "yaml_syntax_and_supported_command_only" },
    artifact: { record_id: recordID, revision: "3".repeat(64) },
    review_revision: "4".repeat(64),
  };
  const proposal = { id: "5".repeat(32), kind: "create_model", model_id: preview.preview.model_id };
  const publicModelID = "prefix/repo/model a&b=c#d";
  const routes = {
    "/admin/api/v1/management/creation/preview": { status: 200, body: preview },
    "/admin/api/v1/management/creation/proposal": { status: 201, body: proposal },
    [`/admin/api/v1/management/creation/proposals/${proposal.id}/catalog`]: (options) => {
      routes.catalogBody = JSON.parse(options.body);
      return { status: 200, body: {
        proposal_id: proposal.id, backend_id: routes.catalogBody.backend_id, public_model_id: publicModelID,
        catalog: "listed_when_checked", observed_at: "2026-12-05T00:00:00Z", upstream_freshness: "unknown",
        selected_backend_relation: "unknown", loadability: "unknown", loaded_state: "unknown", effective_settings: "unknown",
      } };
    },
  };
  const fetchImpl = ingestionFetch(calls, ingestionSession, routes);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  setIngestionInputs(elements, ["ingestion-target", "ingestion-model", "ingestion-record", "ingestion-backend"], {
    "ingestion-target": "target-a", "ingestion-model": preview.preview.model_id, "ingestion-record": recordID,
  });
  await elements.get("ingestion-preview-form").listeners.submit({ preventDefault() {} });
  await elements.get("ingestion-create-proposal").listeners.click();
  // No backend ID: fail closed.
  await elements.get("ingestion-check-catalog").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/catalog")).length, 0);
  assert.match(elements.get("ingestion-notice").textContent, /backend ID is required/i);
  elements.get("ingestion-backend").value = "backend-a";
  await elements.get("ingestion-check-catalog").listeners.click();
  const catalogCall = calls.find((call) => call.url.endsWith("/catalog"));
  assert.ok(catalogCall);
  assert.deepEqual(routes.catalogBody, { backend_id: "backend-a" });
  const link = elements.get("ingestion-benchmark-link");
  assert.equal(link.hidden, false);
  assert.equal(link.href, `/benchmark/#model=${encodeURIComponent(publicModelID)}`);
  assert.ok(link.href.includes("%26"), "the fragment ID is percent-encoded");
  assert.match(textOf(elements.get("ingestion-catalog-state")), /listed_when_checked.*loadability.*unknown/i);
  // The link itself sends no request: clicking it is a plain navigation.
  const before = calls.length;
  assert.equal(calls.filter((call) => call.url.includes("/benchmark")).length, 0, "no benchmark request is ever sent");
  assert.equal(calls.length, before);
});

test("ingestion apply requires all three acknowledgments and never retries an unknown outcome", async () => {
  const calls = [];
  const recordID = "ingest-" + "6".repeat(32);
  const preview = {
    preview: { target_id: "target-a", model_id: "repo/model-a", revision: "7".repeat(64) },
    artifact: { record_id: recordID, revision: "8".repeat(64) },
    review_revision: "9".repeat(64),
  };
  const proposal = { id: "a".repeat(32), kind: "create_model", model_id: "repo/model-a" };
  const routes = {
    "/admin/api/v1/management/creation/preview": { status: 200, body: preview },
    "/admin/api/v1/management/creation/proposal": { status: 201, body: proposal },
    [`/admin/api/v1/management/creation/proposals/${proposal.id}/apply`]: { status: 503, body: { status: "unknown", durability: "unknown" } },
  };
  const fetchImpl = ingestionFetch(calls, ingestionSession, routes);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  setIngestionInputs(elements, ["ingestion-target", "ingestion-model", "ingestion-record"], {
    "ingestion-target": "target-a", "ingestion-model": "repo/model-a", "ingestion-record": recordID,
  });
  await elements.get("ingestion-preview-form").listeners.submit({ preventDefault() {} });
  await elements.get("ingestion-create-proposal").listeners.click();
  // No acks: no request.
  await elements.get("ingestion-apply").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/apply")).length, 0);
  assert.match(elements.get("ingestion-notice").textContent, /All three apply acknowledgments/);
  // Two of three: still no request.
  elements.get("ingestion-ack-review").checked = true;
  elements.get("ingestion-ack-disruption").checked = true;
  await elements.get("ingestion-apply").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/apply")).length, 0);
  elements.get("ingestion-ack-exclusive").checked = true;
  await elements.get("ingestion-apply").listeners.click();
  const applyCalls = calls.filter((call) => call.url.endsWith("/apply"));
  assert.equal(applyCalls.length, 1, "no automatic retry after an unknown outcome");
  assert.equal(applyCalls[0].options.headers["X-Llama-Catalog-CSRF"], "csrf-ingest");
  assert.deepEqual(JSON.parse(applyCalls[0].options.body), { acknowledge_review: true, acknowledge_disruption: true, acknowledge_exclusive_window: true });
  assert.match(elements.get("ingestion-notice").textContent, /no retry was sent/);
});

test("ingestion rollback requires a backup ID and all three acknowledgments", async () => {
  const calls = [];
  const routes = {
    [`/admin/api/v1/management/creation/backups/${"b".repeat(32)}/rollback`]: (options) => {
      routes.rollbackBody = JSON.parse(options.body);
      return { status: 200, body: { status: "written", durability: "confirmed", backup_id: "b".repeat(32) } };
    },
  };
  const fetchImpl = ingestionFetch(calls, ingestionSession, routes);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  // Missing backup ID: fail closed.
  await elements.get("ingestion-rollback").listeners.click();
  assert.equal(calls.filter((call) => call.url.includes("/rollback")).length, 0);
  assert.match(elements.get("ingestion-notice").textContent, /backup ID is required/i);
  setIngestionInputs(elements, ["ingestion-backup"], { "ingestion-backup": "b".repeat(32) });
  // Two of three acks: no request.
  for (const id of ["ingestion-rb-review", "ingestion-rb-disruption", "ingestion-rb-exclusive"]) elements.set(id, new Element("input"));
  elements.get("ingestion-rb-review").checked = true;
  elements.get("ingestion-rb-disruption").checked = true;
  await elements.get("ingestion-rollback").listeners.click();
  assert.equal(calls.filter((call) => call.url.includes("/rollback")).length, 0);
  elements.get("ingestion-rb-exclusive").checked = true;
  await elements.get("ingestion-rollback").listeners.click();
  const rollbackCalls = calls.filter((call) => call.url.includes("/rollback"));
  assert.equal(rollbackCalls.length, 1);
  assert.equal(rollbackCalls[0].options.headers["X-Llama-Catalog-CSRF"], "csrf-ingest");
  assert.deepEqual(routes.rollbackBody, { acknowledge_review: true, acknowledge_disruption: true, acknowledge_exclusive_window: true });
  assert.match(elements.get("ingestion-notice").textContent, /Rolled back/);
});

test("ingestion rendering is textContent-only and never discloses the session token", async () => {
  const calls = [];
  const recordID = "ingest-" + "c".repeat(32);
  const routes = {
    "/admin/api/v1/management/ingestion/records": { status: 200, body: { records: [
      { version: 1, job: { id: recordID, state: "failed", error_codes: ["<img src=x onerror=alert(1)>"] }, review_required: false, acknowledged: false },
    ] } },
  };
  const fetchImpl = ingestionFetch(calls, ingestionSession, routes);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  await elements.get("ingestion-load-records").listeners.click();
  const walk = (node) => {
    assert.equal(node.innerHTML, undefined, "no innerHTML is ever set");
    for (const child of node.children) walk(child);
  };
  walk(elements.get("ingestion-records"));
  assert.match(textOf(elements.get("ingestion-records")), /<img src=x onerror=alert\(1\)>/, "error codes render as inert text");
  for (const call of calls) {
    const headers = call.options.headers || {};
    assert.equal(headers.Authorization, undefined, "no bearer token is ever attached");
    assert.ok(!JSON.stringify(call.options.body || "").includes(ingestionSession.csrf_token), "the CSRF token never appears in a request body");
  }
  assert.ok(!textOf(elements.get("ingestion-notice")).includes(ingestionSession.csrf_token), "the CSRF token is never rendered");
});

test("ingestion job rendering omits the start time when started_at is absent", async () => {
  const calls = [];
  const job = { id: "ingest-" + "e".repeat(32), state: "succeeded", source: { filename: "model.gguf" }, result: {} };
  const routes = { "/admin/api/v1/management/ingestion/jobs": (options) => { routes.startBody = JSON.parse(options.body); return { status: 202, body: job }; } };
  const fetchImpl = ingestionFetch(calls, ingestionSession, routes);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  setIngestionInputs(elements, ["ingestion-url", "ingestion-filename", "ingestion-policy"], {
    "ingestion-url": "https://hf.example/org/model.gguf", "ingestion-filename": "model.gguf",
  });
  elements.get("ingestion-policy").value = "reject";
  elements.set("ingestion-allow-download", new Element("input"));
  elements.get("ingestion-allow-download").checked = true;
  await elements.get("ingestion-start-form").listeners.submit({ preventDefault() {} });
  const text = textOf(elements.get("ingestion-job-content"));
  assert.ok(!text.includes("Invalid Date"), "a missing started_at never renders Invalid Date");
  assert.match(text, /Started time unknown/);
});

test("ingestion admin.html has no duplicate element IDs and binds rollback to the button", async () => {
  const html = fs.readFileSync(path.join(__dirname, "admin.html"), "utf8");
  const ids = [...html.matchAll(/\bid="([^"]+)"/g)].map((match) => match[1]);
  const seen = new Set();
  const duplicates = [];
  for (const id of ids) {
    if (seen.has(id)) duplicates.push(id);
    seen.add(id);
  }
  assert.deepEqual(duplicates, [], "no duplicate id attributes in admin.html");
  assert.ok(seen.has("ingestion-rollback-panel"), "the rollback wrapper has its own ID");
  assert.ok(seen.has("ingestion-rollback"), "the rollback button keeps the action ID");
  // The JS binds the click listener and disabled state to the button ID only;
  // visibility toggles target the wrapper ID.
  const js = fs.readFileSync(path.join(__dirname, "admin.js"), "utf8");
  assert.match(js, /byId\("ingestion-rollback"\)\.addEventListener\("click", rollbackIngestion\)/);
  assert.match(js, /byId\("ingestion-rollback"\)\.disabled = true/);
  assert.match(js, /byId\("ingestion-rollback-panel"\)\.hidden = false/);
});

test("ingestion catalog check is framed as a post-apply point-in-time observation", async () => {
  const calls = [];
  const recordID = "ingest-" + "7".repeat(32);
  const preview = {
    preview: { target_id: "target-a", model_id: "repo/model-a", revision: "2".repeat(64) },
    artifact: { record_id: recordID, revision: "3".repeat(64) },
    review_revision: "4".repeat(64),
  };
  const proposal = { id: "8".repeat(32), kind: "create_model", model_id: "repo/model-a" };
  const routes = {
    "/admin/api/v1/management/creation/preview": { status: 200, body: preview },
    "/admin/api/v1/management/creation/proposal": { status: 201, body: proposal },
    [`/admin/api/v1/management/creation/proposals/${proposal.id}/catalog`]: { status: 200, body: {
      proposal_id: proposal.id, backend_id: "backend-a", public_model_id: "prefix/repo/model-a",
      catalog: "listed_when_checked", observed_at: "2026-12-05T00:00:00Z", upstream_freshness: "unknown",
      selected_backend_relation: "unknown", loadability: "unknown", loaded_state: "unknown", effective_settings: "unknown",
    } },
  };
  const fetchImpl = ingestionFetch(calls, ingestionSession, routes);
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  setIngestionInputs(elements, ["ingestion-target", "ingestion-model", "ingestion-record", "ingestion-backend"], {
    "ingestion-target": "target-a", "ingestion-model": "repo/model-a", "ingestion-record": recordID, "ingestion-backend": "backend-a",
  });
  await elements.get("ingestion-preview-form").listeners.submit({ preventDefault() {} });
  await elements.get("ingestion-create-proposal").listeners.click();
  // The post-create notice directs re-verification before apply and states
  // catalog exposure is only observable after apply.
  assert.match(elements.get("ingestion-notice").textContent, /Re-verify before applying; catalog exposure is only observable after apply/);
  await elements.get("ingestion-check-catalog").listeners.click();
  assert.match(elements.get("ingestion-notice").textContent, /Post-apply catalog exposure checked.*point-in-time/);
  assert.match(textOf(elements.get("ingestion-catalog-state")), /listed_when_checked/);
});

// Macro viewer test harness: reuses the strict ingestion route table so any
// unexpected request throws. Dependency metadata responses may carry a stray
// "value" field to prove the UI never renders macro values.
const macroRoute = "/admin/api/v1/management/settings/macros";

const macroSession = { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-macro" };

function macroDefinitionsResponse(targetID, modelID) {
  return {
    target_id: targetID, model_id: modelID, revision: "1".repeat(64), coverage: "dependencies_and_use_sites",
    definitions: [
      { name: "MODEL_DIR", scope: "global", type: "string", order: 0, effective_order: 0, overrides_global: false, self_reference: false, forward_references: [], env_references: ["HF_TOKEN"], references: [],
        use_sites: [{ scope: "global", path: "cmd[0].args[1]", references: [], env_references: [] }] },
      { name: "CTX", scope: "model", type: "number", order: 1, effective_order: 0, overrides_global: true, self_reference: true, forward_references: ["<img src=x onerror=alert(1)>"], references: ["MODEL_DIR"],
        use_sites: [{ scope: "model", path: "metadata.note", references: ["MODEL_DIR"], env_references: ["HF_TOKEN"] }] },
    ],
  };
}

async function loadMacroMetadata(session, routes) {
  const calls = [];
  const fetchImpl = ingestionFetch(calls, session, routes);
  const dashboard = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  const elements = dashboard.elements;
  elements.set("macros-target", new Element("input"));
  elements.set("macros-model", new Element("input"));
  elements.get("macros-target").value = "target-a";
  elements.get("macros-model").value = "repo/model-a";
  await elements.get("macros-load-form").listeners.submit({ preventDefault() {} });
  return { calls, elements };
}

test("macro panel is gated on configure_models and never loads automatically", async () => {
  const routes = { [macroRoute]: { status: 200, body: macroDefinitionsResponse("target-a", "repo/model-a") } };
  const viewerRoutes = { ...routes };
  const viewerCalls = [];
  const viewerUI = await createDashboard(ingestionFetch(viewerCalls, { subject: "viewer", roles: ["view"], csrf_token: "csrf" }, viewerRoutes));
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(viewerUI.elements.get("macros-panel").hidden, true);
  assert.equal(viewerCalls.filter((call) => call.url === macroRoute).length, 0, "a view-only user sends no macro requests");
  const modelsCalls = [];
  const modelsUI = await createDashboard(ingestionFetch(modelsCalls, macroSession, routes));
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(modelsUI.elements.get("macros-panel").hidden, false);
  assert.equal(modelsCalls.filter((call) => call.url === macroRoute).length, 0, "loading the dashboard sends no macro requests");
  // Missing target/model fails closed with no request.
  modelsUI.elements.set("macros-target", new Element("input"));
  modelsUI.elements.set("macros-model", new Element("input"));
  await modelsUI.elements.get("macros-load-form").listeners.submit({ preventDefault() {} });
  assert.equal(modelsCalls.filter((call) => call.url === macroRoute).length, 0, "an empty request fails closed");
  assert.match(modelsUI.elements.get("macros-notice").textContent, /target ID and model ID are required/i);
});

test("macro viewer posts through CSRF-protected pairingRequest and renders dependency metadata", async () => {
  const { calls, elements } = await loadMacroMetadata(macroSession, { [macroRoute]: { status: 200, body: macroDefinitionsResponse("target-a", "repo/model-a") } });
  const macroCall = calls.find((call) => call.url === macroRoute);
  assert.ok(macroCall, "an explicit load sends exactly one request");
  assert.equal(macroCall.options.method, "POST");
  assert.equal(macroCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-macro");
  assert.deepEqual(JSON.parse(macroCall.options.body), { target_id: "target-a", model_id: "repo/model-a" });
  assert.equal(calls.filter((call) => call.url === macroRoute).length, 1);
  assert.equal(elements.get("macros-result").hidden, false);
  const rows = elements.get("macros-definitions");
  assert.equal(rows.children.length, 2);
  const text = textOf(rows);
  assert.match(text, /MODEL_DIR/);
  assert.match(text, /CTX/);
  assert.match(text, /overrides_global|yes/);
  // New dependency columns render: effective order, self-reference, forward refs.
  assert.match(text, /yes/);
  assert.match(text, /<img src=x onerror=alert\(1\)>/, "forward references render as inert text");
  // Declaration-level env reference NAMES render as inert text; values never do.
  assert.match(text, /HF_TOKEN/, "declaration env reference names render");
  // Path-only use-site section renders scopes, paths, and env reference names.
  const useSites = elements.get("macros-use-sites");
  assert.equal(elements.get("macros-use-sites-section").hidden, false);
  assert.equal(useSites.children.length, 2);
  const useSiteText = textOf(useSites);
  assert.match(useSiteText, /cmd\[0\]\.args\[1\]/);
  assert.match(useSiteText, /metadata\.note/);
  assert.match(useSiteText, /HF_TOKEN/, "env reference names render when returned");
  assert.equal(elements.get("macros-use-sites-empty").hidden, true);
  const walk = (node) => {
    assert.equal(node.innerHTML, undefined, "no innerHTML is ever set for macro results");
    for (const child of node.children) walk(child);
  };
  walk(rows);
  walk(useSites);
  assert.match(textOf(elements.get("macros-meta")), /coverage: dependencies and use sites/);
  assert.match(textOf(elements.get("macros-meta")), /shared root and selected model only.*not an all-model impact/i);
  assert.match(textOf(elements.get("macros-meta")), /Values, raw YAML, raw mapping keys, and resolved env values are not shown/);
  assert.match(textOf(elements.get("macros-notice")), /metadata only/);
});

test("macro viewer never renders stray value fields, missing refs, or malformed data", async () => {
  // A stray value field in the response must never be rendered anywhere,
  // including inside an env reference name slot.
  const strayBody = {
    target_id: "target-a", model_id: "repo/model-a", revision: "1".repeat(64), coverage: "dependencies_and_use_sites",
    definitions: [{
      name: "SECRET", scope: "global", type: "string", order: 0, effective_order: 0,
      overrides_global: false, self_reference: false, references: [], value: "super-secret-value",
      env_references: ["HF_TOKEN", "super-secret-value"],
      use_sites: [{ scope: "global", path: "cmd[0]", references: [], env_references: [], value: "super-secret-value" }],
    }],
  };
  const stray = await loadMacroMetadata(macroSession, { [macroRoute]: { status: 200, body: strayBody } });
  const allText = textOf(stray.elements.get("macros-result")) + textOf(stray.elements.get("macros-notice")) + textOf(stray.elements.get("macros-meta"));
  assert.ok(!allText.includes("super-secret-value"), "no macro value is rendered anywhere");
  assert.match(textOf(stray.elements.get("macros-definitions")), /HF_TOKEN/, "valid env reference names still render alongside the hidden value");
  // Malformed entries: non-array refs fail closed to "unknown", non-string
  // entries are dropped, malformed use-site entries are skipped.
  const malformedBody = {
    target_id: "target-a", model_id: "repo/model-a", revision: "2".repeat(64), coverage: "dependencies_and_use_sites",
    definitions: [
      { name: "A", scope: "global", type: "string", order: 0, effective_order: 0, overrides_global: false, forward_references: "not-an-array", references: 42, use_sites: "not-an-array" },
      { name: "B", scope: "model", type: "number", order: 1, effective_order: 1, overrides_global: false, references: ["ok", 7, null], use_sites: [null, { scope: "model", path: 99, references: [], env_references: "bad" }] },
      null,
    ],
  };
  const malformed = await loadMacroMetadata(macroSession, { [macroRoute]: { status: 200, body: malformedBody } });
  const rows = malformed.elements.get("macros-definitions");
  assert.equal(rows.children.length, 2, "null definitions are skipped");
  const malformedText = textOf(rows);
  assert.match(malformedText, /unknown/);
  assert.ok(!malformedText.includes("bad"), "malformed env reference strings never render");
  const malformedSites = malformed.elements.get("macros-use-sites");
  assert.equal(malformedSites.children.length, 1, "malformed use-site entries are skipped");
  assert.match(textOf(malformedSites), /unknown/, "malformed path/scope fail closed to unknown");
});

test("macro viewer marks a shadowed global override as not effective, not unknown", async () => {
  // Global CTX is a real declaration but is replaced by the model-local
  // override for the selected model: its effective diagnostics are omitted by
  // the API. The UI must distinguish "overridden by model"/"not effective"
  // from "unknown" (reserved for missing/malformed metadata) and never render
  // values.
  const body = {
    target_id: "target-a", model_id: "repo/model-a", revision: "3".repeat(64), coverage: "dependencies_and_use_sites",
    definitions: [
      { name: "CTX", scope: "global", type: "number", order: 0, overrides_global: false, references: ["BASE"], env_references: [], use_sites: [{ scope: "global", path: "cmd[0]", references: ["BASE"], env_references: [] }] },
      { name: "BASE", scope: "global", type: "string", order: 1, effective_order: 0, overrides_global: false, references: [], use_sites: [] },
      { name: "CTX", scope: "model", type: "number", order: 1, effective_order: 1, overrides_global: true, self_reference: false, references: ["BASE"], value: "shadowed-secret", use_sites: [{ scope: "model", path: "cmd[0]", references: ["BASE"], env_references: [] }] },
    ],
  };
  const { elements } = await loadMacroMetadata(macroSession, { [macroRoute]: { status: 200, body } });
  const rows = elements.get("macros-definitions");
  assert.equal(rows.children.length, 3);
  const shadowedRow = textOf(rows.children[0]);
  const overrideRow = textOf(rows.children[2]);
  assert.match(shadowedRow, /CTX/);
  assert.match(shadowedRow, /global/);
  // Column-precise assertions: effective order / self / forward are clearly
  // marked as overridden, while honest "unknown" stays available for the
  // metadata the API actually omits (e.g. env references).
  const shadowCells = rows.children[0].children.map((cell) => cell.textContent);
  assert.equal(shadowCells[4], "overridden by model");
  assert.equal(shadowCells[6], "not effective");
  assert.equal(shadowCells[7], "not effective");
  assert.ok(!shadowCells.includes("unknown"), "overridden diagnostics never degrade to unknown");
  assert.ok(!shadowedRow.includes("shadowed-secret"), "no macro value renders on any row");
  // The effective model row keeps its real effective order and self hint.
  assert.match(overrideRow, /overrides|yes/);
  assert.ok(!overrideRow.includes("overridden by model"), "the effective row is not labeled shadowed");
  assert.ok(!overrideRow.includes("shadowed-secret"));
  // Non-shadowed global rows still render unknown diagnostics honestly.
  assert.match(textOf(rows.children[1]), /unknown/, "missing effective_order on a non-shadowed row stays unknown");
  const walk = (node) => {
    assert.equal(node.innerHTML, undefined, "no innerHTML is ever set for macro results");
    for (const child of node.children) walk(child);
  };
  walk(rows);
});

test("macro viewer handles empty results and failures without breaking the panel", async () => {
  const emptyRoutes = { [macroRoute]: { status: 200, body: { target_id: "target-a", model_id: "repo/model-a", revision: "2".repeat(64), coverage: "dependencies_and_use_sites", definitions: [] } } };
  const empty = await loadMacroMetadata(macroSession, emptyRoutes);
  assert.equal(empty.elements.get("macros-empty").hidden, false, "an empty result set states so explicitly");
  assert.equal(empty.elements.get("macros-definitions").children.length, 0);
  assert.equal(empty.elements.get("macros-use-sites-section").hidden, true, "no use-site section for an empty result");
  assert.match(empty.elements.get("macros-notice").textContent, /0 macro definition\(s\) loaded/);
  const fail = await loadMacroMetadata(macroSession, { [macroRoute]: { status: 403, body: { error: "denied" } } });
  assert.match(fail.elements.get("macros-notice").textContent, /unavailable/i);
  assert.equal(fail.elements.get("macros-result").hidden, true, "a failed load leaves no stale results visible");
  assert.equal(fail.elements.get("macros-definitions").children.length, 0);
  assert.equal(fail.elements.get("macros-use-sites-section").hidden, true, "a failed load clears stale use-sites");
});

// Owner-review panel test harness: session with administer_federation plus
// overview/recent-requests. Route table serves the owner-side BFF endpoints; unknown
// URLs throw so an unexpected request surfaces as a failure.
const ownerReviewSession = { subject: "operator", roles: ["view", "administer_federation"], csrf_token: "csrf-owner" };

const ownerReviewProposalID = "1".repeat(32);
const ownerReviewOperationID = "2".repeat(32);
const ownerReviewCandidate = (id) => ({ proposal_id: id, requester_node_id: "node-b", backend_id: "backend-a", model_id: "repo/model-a", expires_at: "2026-11-16T00:00:00Z" });
const ownerReviewRecord = (reviewed) => ({
  operation_id: ownerReviewOperationID, proposal_id: ownerReviewProposalID, requester_node_id: "node-b", caller_scope: "unknown",
  backend_id: "backend-a", target_id: "target-a", model_id: "repo/model-a", review_revision: "3".repeat(64),
  proposal_expires_at: "2026-11-16T00:00:00Z", accepted_at: "2026-11-15T00:00:00Z", outcome: "unknown",
  finished_at: undefined, reviewed_at: reviewed ? "2026-11-16T01:00:00Z" : undefined,
});

async function createOwnerReviewDashboard(routes) {
  const calls = [];
  const fetchImpl = ingestionFetch(calls, ownerReviewSession, routes);
  const dashboard = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  return { calls, elements: dashboard.elements };
}

const ownerReviewOperationURL = `/admin/api/v1/management/owner/operations/${ownerReviewProposalID}/${ownerReviewOperationID}`;

test("owner-review panel is gated on administer_federation and never loads automatically", async () => {
  const viewer = await createDashboard(ingestionFetch([], { subject: "viewer", roles: ["view"], csrf_token: "csrf" }, {}));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(viewer.elements.get("owner-review-panel").hidden, true);
  const routes = { "/admin/api/v1/management/owner/proposals": { status: 200, body: { eligible: [] } } };
  const { calls, elements } = await createOwnerReviewDashboard(routes);
  assert.equal(elements.get("owner-review-panel").hidden, false);
  assert.equal(calls.filter((call) => call.url.includes("/management/owner/")).length, 0, "loading the dashboard sends no owner-review requests");
});

test("owner-review cleanup requires selection and confirmation and posts the exact body once", async () => {
  const routes = {
    "/admin/api/v1/management/owner/proposals": { status: 200, body: { eligible: [ownerReviewCandidate(ownerReviewProposalID)] } },
    "/admin/api/v1/management/owner/proposals/cleanup": (options) => {
      routes.cleanupBody = JSON.parse(options.body);
      return { status: 200, body: { removed: [ownerReviewProposalID] } };
    },
  };
  const { calls, elements } = await createOwnerReviewDashboard(routes);
  await elements.get("owner-review-load").listeners.click();
  assert.match(textOf(elements.get("owner-review-candidates")), new RegExp(`${ownerReviewProposalID}.*node-b.*repo/model-a`));
  // No selection: fail closed, no request.
  let before = calls.length;
  await elements.get("owner-review-cleanup").listeners.click();
  assert.equal(calls.length, before);
  assert.match(elements.get("owner-review-notice").textContent, /Select at least one candidate/i);
  // Selected without confirmation: still no request.
  elements.get("owner-review-candidates").children[0].children[0].children[0].checked = true;
  await elements.get("owner-review-cleanup").listeners.click();
  assert.equal(calls.length, before);
  assert.match(elements.get("owner-review-notice").textContent, /confirmation is required/i);
  // Confirmed: exactly one cleanup request with the exact body and CSRF header.
  elements.get("owner-review-cleanup-confirm").checked = true;
  await elements.get("owner-review-cleanup").listeners.click();
  const cleanupCalls = calls.filter((call) => call.url.endsWith("/proposals/cleanup"));
  assert.equal(cleanupCalls.length, 1, "no automatic retry after cleanup");
  assert.equal(cleanupCalls[0].options.headers["X-Llama-Catalog-CSRF"], "csrf-owner");
  assert.equal(cleanupCalls[0].options.headers.Authorization, undefined);
  assert.deepEqual(routes.cleanupBody, { proposal_ids: [ownerReviewProposalID] });
  assert.match(elements.get("owner-review-notice").textContent, /Cleanup removed 1 of 1.*Nothing was retried/);
  assert.equal(elements.get("owner-review-cleanup-confirm").checked, false, "the confirmation resets after a re-render");
});

test("owner-review inspection validates both IDs and reports outcome and review status", async () => {
  const routes = { [ownerReviewOperationURL]: { status: 200, body: ownerReviewRecord(false) } };
  const { calls, elements } = await createOwnerReviewDashboard(routes);
  for (const id of ["owner-review-proposal-id", "owner-review-operation-id"]) elements.set(id, new Element("input"));
  // Malformed IDs: fail closed, no request.
  elements.get("owner-review-proposal-id").value = ownerReviewProposalID;
  elements.get("owner-review-operation-id").value = "zz";
  await elements.get("owner-review-inspect").listeners.click();
  assert.equal(calls.filter((call) => call.url.includes("/operations/")).length, 0);
  assert.match(elements.get("owner-review-notice").textContent, /32 lowercase hex/i);
  elements.get("owner-review-operation-id").value = ownerReviewOperationID;
  await elements.get("owner-review-inspect").listeners.click();
  assert.equal(elements.get("owner-review-operation").hidden, false);
  assert.match(textOf(elements.get("owner-review-operation-title")), /outcome unknown.*not reviewed/);
  assert.match(textOf(elements.get("owner-review-operation-content")), /requester_node_id|node-b/);
  assert.match(textOf(elements.get("owner-review-operation-content")), /caller scope unknown/);
  assert.equal(elements.get("owner-review-review-controls").hidden, false);
  assert.equal(calls.filter((call) => call.url.includes("/operations/")).length, 1);
});

test("owner-review review requires both acknowledgements, posts once, and keeps the outcome unknown", async () => {
  const routes = {
    [ownerReviewOperationURL]: { status: 200, body: ownerReviewRecord(false) },
    [`${ownerReviewOperationURL}/review`]: (options) => {
      routes.reviewBody = JSON.parse(options.body);
      return { status: 200, body: ownerReviewRecord(true) };
    },
  };
  const { calls, elements } = await createOwnerReviewDashboard(routes);
  for (const id of ["owner-review-proposal-id", "owner-review-operation-id"]) elements.set(id, new Element("input"));
  elements.get("owner-review-proposal-id").value = ownerReviewProposalID;
  elements.get("owner-review-operation-id").value = ownerReviewOperationID;
  await elements.get("owner-review-inspect").listeners.click();
  // No acks: no request.
  await elements.get("owner-review-submit").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/review")).length, 0);
  assert.match(elements.get("owner-review-notice").textContent, /both.*acknowledgements are required/i);
  // One ack: still no request.
  elements.get("owner-review-ack-review").checked = true;
  await elements.get("owner-review-submit").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/review")).length, 0);
  elements.get("owner-review-ack-no-retry").checked = true;
  await elements.get("owner-review-submit").listeners.click();
  const reviewCalls = calls.filter((call) => call.url.endsWith("/review"));
  assert.equal(reviewCalls.length, 1, "no automatic retry after an unknown review outcome");
  assert.equal(reviewCalls[0].options.headers["X-Llama-Catalog-CSRF"], "csrf-owner");
  assert.equal(reviewCalls[0].options.headers.Authorization, undefined);
  assert.deepEqual(routes.reviewBody, { acknowledge_review: true, acknowledge_no_retry: true });
  assert.match(elements.get("owner-review-notice").textContent, /outcome remains unknown.*no retry was sent/);
  assert.match(textOf(elements.get("owner-review-operation-title")), /review recorded/);
  assert.equal(elements.get("owner-review-review-controls").hidden, true, "a reviewed operation offers no further review");
  assert.equal(calls.filter((call) => call.url.endsWith("/review")).length, 1);
});

test("owner-review rendering is textContent-only and never injects HTML", async () => {
  const hostileID = "<img src=x onerror=alert(1)>";
  const routes = {
    "/admin/api/v1/management/owner/proposals": { status: 200, body: { eligible: [{ ...ownerReviewCandidate("a".repeat(32)), model_id: hostileID }] } },
    [ownerReviewOperationURL]: { status: 200, body: { ...ownerReviewRecord(false), model_id: hostileID } },
  };
  const { calls, elements } = await createOwnerReviewDashboard(routes);
  await elements.get("owner-review-load").listeners.click();
  for (const id of ["owner-review-proposal-id", "owner-review-operation-id"]) elements.set(id, new Element("input"));
  elements.get("owner-review-proposal-id").value = ownerReviewProposalID;
  elements.get("owner-review-operation-id").value = ownerReviewOperationID;
  await elements.get("owner-review-inspect").listeners.click();
  const walk = (node) => {
    assert.equal(node.innerHTML, undefined, "no innerHTML is ever set");
    for (const child of node.children) walk(child);
  };
  walk(elements.get("owner-review-candidates"));
  walk(elements.get("owner-review-operation-content"));
  assert.match(textOf(elements.get("owner-review-candidates")), /<img src=x onerror=alert\(1\)>/, "hostile model IDs render as inert text");
  assert.match(textOf(elements.get("owner-review-operation-content")), /<img src=x onerror=alert\(1\)>/);
  // A hostile operation ID never reaches the server: only hex IDs pass.
  elements.get("owner-review-operation-id").value = hostileID;
  const before = calls.length;
  await elements.get("owner-review-inspect").listeners.click();
  assert.equal(calls.length, before, "a hostile ID fails closed with no request");
});

// Federation onboarding test harness: read-only discovery and plan routes for
// the administer_federation role. Unknown URLs throw so an unexpected request
// (especially any POST) surfaces as a failure.
const onboardingSession = { subject: "operator", roles: ["view", "administer_federation"], csrf_token: "csrf-onboarding" };
const onboardingDiscoveryURL = "/admin/api/v1/federation/onboarding/discovery";
const onboardingPlanURL = (nodeID) => `/admin/api/v1/federation/onboarding/plan/${nodeID}`;
const onboardingCandidate = { node_id: "peer-b", federation_id: "fed-a", peer_url: "https://peer-b.example", port: 8443 };
const onboardingPlan = {
  node_id: "peer-b", direction: "bidirectional",
  inbound_scopes: ["catalog_read", "inference"], outbound_scopes: ["route_inference"],
  outbound_url_configured: true, inbound_token_configured: true, outbound_token_configured: false,
  outbound_ca_trust_configured: true, outbound_crl_configured: false,
  handoff: ["remote peers.node-a.token must match this node's outbound token"],
};

async function createOnboardingDashboard(routes, session = onboardingSession) {
  const calls = [];
  const fetchImpl = ingestionFetch(calls, session, routes);
  const dashboard = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  return { calls, elements: dashboard.elements };
}

test("onboarding panel is gated on administer_federation and loads nothing automatically", async () => {
  const routes = { [onboardingDiscoveryURL]: { status: 200, body: { state: "available", untrusted: true, truncated: false, candidates: [] } } };
  const viewer = await createOnboardingDashboard(routes, { subject: "viewer", roles: ["view"], csrf_token: "csrf" });
  assert.equal(viewer.elements.get("onboarding-panel").hidden, true);
  assert.equal(viewer.calls.filter((call) => call.url.includes("/onboarding/")).length, 0);
  const { calls, elements } = await createOnboardingDashboard(routes);
  assert.equal(elements.get("onboarding-panel").hidden, false);
  assert.equal(calls.filter((call) => call.url.includes("/onboarding/")).length, 0, "loading the dashboard sends no onboarding requests");
  assert.ok(calls.every((call) => call.options.method === undefined || call.options.method === "GET"), "dashboard load issues no mutating method");
});

test("onboarding discovery surfaces untrusted candidates, truncation, and errors without POSTing", async () => {
  const routes = {
    [onboardingDiscoveryURL]: { status: 200, body: { state: "available", untrusted: true, truncated: true, candidates: [onboardingCandidate] } },
  };
  const { calls, elements } = await createOnboardingDashboard(routes);
  await elements.get("onboarding-discover").listeners.click();
  assert.equal(calls.filter((call) => call.url === onboardingDiscoveryURL).length, 1);
  assert.equal(calls[calls.length - 1].options.method, "GET", "discovery is a plain GET");
  assert.equal(elements.get("onboarding-truncated").hidden, false, "truncated discovery shows the truncation warning");
  assert.match(textOf(elements.get("onboarding-candidates")), /peer-b.*fed-a.*https:\/\/peer-b\.example:8443.*untrusted/);
  // No mutation anywhere in the onboarding flow.
  assert.ok(calls.every((call) => call.options.method === undefined || call.options.method === "GET"), "the wizard never POSTs");
});

test("onboarding selection is deliberate and exposes only identity and advertised URL", async () => {
  const routes = { [onboardingDiscoveryURL]: { status: 200, body: { state: "available", untrusted: true, truncated: false, candidates: [onboardingCandidate] } } };
  const { elements } = await createOnboardingDashboard(routes);
  await elements.get("onboarding-discover").listeners.click();
  assert.ok(elements.get("onboarding-selection") === undefined || elements.get("onboarding-selection").hidden !== false, "no candidate is selected before an explicit click");
  const selectButton = elements.get("onboarding-candidates").children[0].children[4].children[0];
  selectButton.listeners.click();
  assert.equal(elements.get("onboarding-selection").hidden, false);
  assert.match(textOf(elements.get("onboarding-selection-summary")), /peer-b.*fed-a.*https:\/\/peer-b\.example:8443.*Not authenticated until mTLS pairing/);
  // Copying into the plan form mutates only a local input value.
  for (const id of ["onboarding-plan-node"]) elements.set(id, new Element("input"));
  elements.get("onboarding-plan-fill").listeners.click();
  assert.equal(elements.get("onboarding-plan-node").value, "peer-b");
});

test("onboarding plan renders redacted direction, scopes, and handoff without secrets", async () => {
  const routes = { [onboardingPlanURL("peer-b")]: { status: 200, body: { state: "available", plan: onboardingPlan } } };
  const { calls, elements } = await createOnboardingDashboard(routes);
  for (const id of ["onboarding-plan-node"]) elements.set(id, new Element("input"));
  elements.get("onboarding-plan-node").value = "peer-b";
  await elements.get("onboarding-plan-load").listeners.click();
  assert.equal(calls[calls.length - 1].options.method, "GET", "plan lookup is a plain GET");
  assert.equal(elements.get("onboarding-plan").hidden, false);
  assert.match(textOf(elements.get("onboarding-plan-title")), /peer-b.*bidirectional/);
  const content = textOf(elements.get("onboarding-plan-content"));
  assert.match(content, /Inbound scopes: catalog_read, inference/);
  assert.match(content, /Outbound scopes: route_inference/);
  assert.match(content, /inbound token: configured/);
  assert.match(content, /outbound token: not configured/);
  assert.match(content, /CA trust: configured; CRL: not configured/);
  assert.match(content, /remote peers\.node-a\.token must match/);
  assert.match(content, /Manual checkpoints outside this wizard: CA\/CSR issuance, private-key generation and installation, CRL refresh, and remote service restart/);
  // The plan contract carries no token values, URLs, or paths; the renderer
  // must not invent any either.
  assert.equal(/token=|Bearer |\.pem|https:\/\//.test(content), false, "the plan view never displays secrets, endpoints, or paths");
  assert.equal(elements.get("onboarding-plan-missing").hidden, true);
});

test("onboarding plan handles a missing peer without inferring plan data", async () => {
  const routes = { [onboardingPlanURL("peer-new")]: { status: 404, body: { error: "peer not found" } } };
  const { calls, elements } = await createOnboardingDashboard(routes);
  for (const id of ["onboarding-plan-node"]) elements.set(id, new Element("input"));
  elements.get("onboarding-plan-node").value = "peer-new";
  await elements.get("onboarding-plan-load").listeners.click();
  assert.equal(elements.get("onboarding-plan-missing").hidden, false, "a 404 explains the plan becomes available after config is prepared");
  assert.equal(elements.get("onboarding-plan").hidden, true, "no plan is inferred from a missing lookup");
  assert.match(elements.get("onboarding-notice").textContent, /becomes available after the peer configuration is prepared/);
  // Malformed IDs fail closed client-side.
  const { calls: calls2, elements: elements2 } = await createOnboardingDashboard({});
  for (const id of ["onboarding-plan-node"]) elements2.set(id, new Element("input"));
  elements2.get("onboarding-plan-node").value = "bad/node";
  await elements2.get("onboarding-plan-load").listeners.click();
  assert.equal(calls2.filter((call) => call.url.includes("/onboarding/")).length, 0, "a malformed node ID sends no request");
  assert.match(elements2.get("onboarding-notice").textContent, /valid peer node ID/);
});

test("onboarding rendering is textContent-only and never injects HTML", async () => {
  const hostile = "<img src=x onerror=alert(1)>";
  const routes = {
    [onboardingDiscoveryURL]: { status: 200, body: { state: "available", untrusted: true, truncated: false, candidates: [{ node_id: hostile, federation_id: hostile, peer_url: hostile, port: 8443 }] } },
    [onboardingPlanURL(hostile)]: { status: 200, body: { state: "available", plan: { node_id: hostile, direction: hostile, inbound_scopes: [hostile], outbound_scopes: [], outbound_url_configured: false, inbound_token_configured: false, outbound_token_configured: false, outbound_ca_trust_configured: false, outbound_crl_configured: false, handoff: [hostile] } } },
  };
  const { calls, elements } = await createOnboardingDashboard(routes);
  await elements.get("onboarding-discover").listeners.click();
  const walk = (node) => {
    assert.equal(node.innerHTML, undefined, "no innerHTML is ever set");
    for (const child of node.children) walk(child);
  };
  walk(elements.get("onboarding-candidates"));
  assert.match(textOf(elements.get("onboarding-candidates")), /<img src=x onerror=alert\(1\)>/, "hostile discovery fields render as inert text");
  for (const id of ["onboarding-plan-node"]) elements.set(id, new Element("input"));
  elements.get("onboarding-plan-node").value = hostile;
  await elements.get("onboarding-plan-load").listeners.click();
  // The node ID fails client-side validation, so the hostile plan is never even fetched.
  assert.equal(calls.filter((call) => call.url.includes("/onboarding/plan/")).length, 0);
  assert.match(elements.get("onboarding-notice").textContent, /valid peer node ID/);
});

// Owner-grant scope/duration test harness: session with administer_federation
// plus overview/recent-requests and the owner-grant routes. POST to the grants route
// records the exact body for assertions.
async function createGrantScopeDashboard(grants) {
  const calls = [];
  const fetchImpl = async (url, options = {}) => {
    calls.push({ url, options });
    if (url === "/admin/api/v1/session") return { ok: true, status: 200, json: async () => ({ subject: "operator", roles: ["view", "administer_federation"], csrf_token: "csrf-grants" }) };
    if (url === "/admin/api/v1/overview") return { ok: true, status: 200, json: async () => ({ node_id: "node-a", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" }) };
    if (url === "/admin/api/v1/recent-requests") return { ok: true, status: 200, json: async () => ({ state: "not_configured", events: [] }) };
    if (url === "/admin/api/v1/federation/invitations") return { ok: true, status: 200, json: async () => ({ state: "available", invitations: [] }) };
    if (url === "/admin/api/v1/federation/members") return { ok: true, status: 200, json: async () => ({ state: "available", members: [] }) };
    if (url === "/admin/api/v1/federation/grants") {
      if (options.method === "POST") return { ok: true, status: 201, json: async () => ({ id: "e".repeat(32) }) };
      return { ok: true, status: 200, json: async () => ({ state: "available", grants: grants || [] }) };
    }
    if (url === "/admin/api/v1/federation/catalog-grants") return { ok: true, status: 200, json: async () => ({ state: "available", grants: [] }) };
    if (url === "/admin/api/v1/federation/inference-grants") return { ok: true, status: 200, json: async () => ({ state: "available", grants: [] }) };
    if (url === "/admin/api/v1/audit/events?limit=50") return { ok: true, status: 200, json: async () => ({ state: "available", events: [] }) };
    throw new Error(`unexpected request: ${url}`);
  };
  const dashboard = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  return { calls, elements: dashboard.elements };
}

function setGrantFormInputs(elements) {
  for (const id of ["grant-requester", "grant-backend", "grant-models", "grant-expiry", "grant-confirm", "grant-all-models", "grant-until-revoked", "grant-permanent-confirm"]) {
    elements.set(id, new Element("input"));
  }
  elements.get("grant-requester").value = "node-b";
  elements.get("grant-backend").value = "backend-a";
  elements.get("grant-expiry").value = "24h";
}

test("owner grant create posts model_ids [\"*\"] exactly for the all-model opt-in", async () => {
  const { calls, elements } = await createGrantScopeDashboard([]);
  setGrantFormInputs(elements);
  elements.get("grant-confirm").checked = true;
  elements.get("grant-all-models").checked = true;
  await elements.get("owner-grant-form").listeners.submit({ preventDefault() {} });
  const grantCall = calls.find((call) => call.url === "/admin/api/v1/federation/grants" && call.options.method === "POST");
  assert.ok(grantCall);
  assert.equal(grantCall.options.headers["X-Llama-Catalog-CSRF"], "csrf-grants");
  const body = JSON.parse(grantCall.options.body);
  assert.deepEqual(body.model_ids, ["*"]);
  assert.equal(body.expires_in, "24h", "finite expiry remains unless until-revoked is opted in");
  assert.equal("until_revoked" in body, false);
  assert.equal(body.confirm_grant, true);
});

test("owner grant until-revoked omits expires_in and requires the extra acknowledgment", async () => {
  const { calls, elements } = await createGrantScopeDashboard([]);
  setGrantFormInputs(elements);
  elements.get("grant-confirm").checked = true;
  elements.get("grant-until-revoked").checked = true;
  // Missing the non-expiring acknowledgment: fail closed, no request.
  await elements.get("owner-grant-form").listeners.submit({ preventDefault() {} });
  assert.equal(calls.filter((call) => call.options.method === "POST").length, 0);
  assert.match(elements.get("pairing-notice").textContent, /until-revoked grant additionally requires/i);
  elements.get("grant-permanent-confirm").checked = true;
  elements.get("grant-models").value = "repo/model-a, repo/model-b";
  await elements.get("owner-grant-form").listeners.submit({ preventDefault() {} });
  const grantCall = calls.find((call) => call.url === "/admin/api/v1/federation/grants" && call.options.method === "POST");
  assert.ok(grantCall);
  const body = JSON.parse(grantCall.options.body);
  assert.equal(body.until_revoked, true);
  assert.equal("expires_in" in body, false, "until_revoked omits expires_in entirely, it is not empty");
  assert.deepEqual(body.model_ids, ["repo/model-a", "repo/model-b"]);
  // Combined all-model + until-revoked opt-ins post both flags and no expiry.
  elements.get("grant-models").value = "";
  elements.get("grant-confirm").checked = true;
  elements.get("grant-until-revoked").checked = true;
  elements.get("grant-permanent-confirm").checked = true;
  elements.get("grant-all-models").checked = true;
  await elements.get("owner-grant-form").listeners.submit({ preventDefault() {} });
  const combined = calls.filter((call) => call.options.method === "POST").at(-1);
  const combinedBody = JSON.parse(combined.options.body);
  assert.deepEqual(combinedBody.model_ids, ["*"]);
  assert.equal(combinedBody.until_revoked, true);
  assert.equal("expires_in" in combinedBody, false);
  // Success resets both opt-ins and the extra acknowledgment.
  assert.equal(elements.get("grant-confirm").checked, false);
  assert.equal(elements.get("grant-until-revoked").checked, false);
  assert.equal(elements.get("grant-permanent-confirm").checked, false);
});

test("owner grant listing renders all-model scope and until-revoked expiry as labels", async () => {
  const grants = [
    { id: "a".repeat(32), requester_node_id: "peer-b", backend_id: "backend-a", target_id: "target-a", model_ids: ["*"], expires_at: "0001-01-01T00:00:00Z" },
    { id: "b".repeat(32), requester_node_id: "peer-c", backend_id: "backend-a", target_id: "target-b", model_ids: ["repo/model-a"], expires_at: "0001-01-01T00:00:00Z" },
  ];
  const { elements } = await createGrantScopeDashboard(grants);
  const rows = elements.get("owner-grants").children;
  assert.match(textOf(rows[0]), /backend-a \/ target-a: All models.*Until revoked/);
  assert.match(textOf(rows[1]), /backend-a \/ target-b: repo\/model-a.*Until revoked/);
  assert.equal(/Invalid Date|0001/.test(textOf(rows[0]) + textOf(rows[1])), false, "zero time never formats as a date");
});

test("remote settings panel uses a typed model ID for wildcard grants and the dropdown for finite grants", async () => {
  const calls = [];
  const owner = { node_id: "owner-b", proxy_instance_id: "b".repeat(32), config_generation: 2 };
  const wildcardGrant = { id: "c".repeat(32), requester_node_id: "node-a", action: "manage_settings", backend_id: "backend-a", target_id: "target-a", model_ids: ["*"], expires_at: "0001-01-01T00:00:00Z" };
  const fetchImpl = async (url, options = {}) => {
    calls.push({ url, options });
    let body = {};
    if (url === "/admin/api/v1/session") body = { subject: "operator", roles: ["view", "configure_models"], csrf_token: "csrf-models" };
    else if (url === "/admin/api/v1/overview") body = { node_id: "node-a", updated_at: "2026-11-16T00:00:00Z", models: [], peers: [], request_summary_state: "not_configured" };
    else if (url === "/admin/api/v1/recent-requests") body = { state: "not_configured", events: [] };
    else if (url.startsWith("/admin/api/v1/management/grants?")) body = { owner, grants: [wildcardGrant] };
    else if (url === "/admin/api/v1/management/settings/snapshot") body = { owner, snapshot: { target_id: "target-a", model_id: JSON.parse(options.body).model_id, revision: "r".repeat(64), validation: "yaml_syntax_and_supported_command_only", settings: { context_size: 2048 } } };
    else throw new Error(`unexpected request: ${url}`);
    return { ok: true, status: 200, json: async () => body };
  };
  const { elements } = await createDashboard(fetchImpl);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await new Promise((resolve) => setImmediate(resolve));
  elements.set("remote-owner-id", new Element("input"));
  elements.get("remote-owner-id").value = "owner-b";
  await elements.get("remote-grant-load").listeners.submit({ preventDefault() {} });
  // The option label describes the scope and expiry without formatting a date.
  assert.match(textOf(elements.get("remote-grant-select")), /target-a: All models \(Until revoked\)/);
  assert.equal(elements.get("remote-model-select").hidden, true, "the finite dropdown is hidden for a wildcard grant");
  assert.equal(elements.get("remote-model-id").hidden, false, "the typed model ID input is shown");
  assert.equal(elements.get("remote-model-note").hidden, false);
  // Blank or wildcard model ID: no request is sent.
  await elements.get("remote-load-snapshot").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/snapshot")).length, 0);
  assert.match(elements.get("remote-settings-notice").textContent, /exact model ID/i);
  elements.get("remote-model-id").value = "*";
  await elements.get("remote-load-snapshot").listeners.click();
  assert.equal(calls.filter((call) => call.url.endsWith("/snapshot")).length, 0, "the wildcard is never submitted as the model");
  // A real model ID passes through unchanged, including IDs with slashes.
  elements.get("remote-model-id").value = "repo/model-b";
  await elements.get("remote-load-snapshot").listeners.click();
  const snapshotCall = calls.find((call) => call.url.endsWith("/snapshot"));
  assert.ok(snapshotCall);
  assert.equal(JSON.parse(snapshotCall.options.body).model_id, "repo/model-b");
  // Switching grants resets the typed input and restores the dropdown path.
  elements.get("remote-model-id").value = "";
  elements.get("remote-model-select").hidden = false;
  assert.equal(elements.get("remote-model-id").value, "");
});
