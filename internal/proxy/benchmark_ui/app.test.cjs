"use strict";

const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

const catalogFixture = {
  backends: [
    { backend_id: "backend-a", prefix: "repo", fetched_at: "2026-12-05T00:00:00Z", models: [{ public_id: "repo/model-a" }, { public_id: "repo/model-b" }] },
    { backend_id: "backend-b", prefix: "", fetched_at: null, models: [{ public_id: "other/model" }] },
  ],
};

const operatorSession = { subject: "operator", roles: ["view", "operate"], csrf_token: "csrf-token" };
const viewerSession = { subject: "viewer", roles: ["view"], csrf_token: "csrf-token" };

function createUI(publicReadOnly = false, fragmentHash = undefined, uiOptions = {}) {
  const requests = [];
  let runsCalls = 0;
  const hold = { release: null };
  class Element {
    constructor(tag) {
      this.tag = tag;
      this.children = [];
      this.textContent = "";
      this.hidden = false;
      this.listeners = [];
      this.classes = new Set();
      this.classList = {
        add: (value) => this.classes.add(value),
        remove: (value) => this.classes.delete(value),
        contains: (value) => this.classes.has(value),
      };
    }
    appendChild(child) { this.children.push(child); return child; }
    append(...children) { this.children.push(...children); }
    setAttribute(name, value) { (this.attributes ??= {})[name] = value; }
    replaceChildren() { this.children = []; }
    addEventListener(type, fn) { this.listeners.push({ type, fn }); }
    click() { this.clicked = true; }
    remove() { this.removed = true; }
  }
  const elements = new Map();
  const document = {
    documentElement: { dataset: { publicReadOnly: publicReadOnly ? "true" : "false" } },
    body: new Element("body"),
    getElementById(id) {
      if (!elements.has(id)) elements.set(id, new Element("div"));
      return elements.get(id);
    },
    createElement(tag) { return new Element(tag); },
  };
  const windowStub = {
    isSecureContext: true,
    URL: { createObjectURL: () => "blob:test-csv", revokeObjectURL() {} },
  };
  if (fragmentHash !== undefined) windowStub.location = { hash: fragmentHash };
  const context = vm.createContext({
    document,
    window: windowStub,
    setTimeout,
    clearTimeout,
    fetch: async (url, options) => {
      requests.push({ url, options });
      if (url.endsWith("/jobs/current")) {
        if (uiOptions.jobScript && uiOptions.jobScript.length > 0) {
          const next = uiOptions.jobScript.shift();
          if (next === "none") return { ok: false, status: 404, json: async () => ({}) };
          if (next === "network") throw new Error("network disconnected");
          if (typeof next === "number") return { ok: false, status: next, json: async () => ({}) };
          return { ok: true, json: async () => next };
        }
        return { ok: false, status: 404, json: async () => ({}) };
      }
      if (url === "/admin/api/v1/session") {
        if (uiOptions.sessionFailure) {
          return { ok: false, status: uiOptions.sessionFailure, json: async () => ({}) };
        }
        return { ok: true, json: async () => uiOptions.session ?? operatorSession };
      }
      if (url === "/admin/api/v1/benchmark/jobs") {
        if (uiOptions.benchmarkNetworkFailure) throw new Error("network disconnected");
        if (uiOptions.benchmarkFailure) return { ok: false, status: uiOptions.benchmarkFailure, json: async () => ({}) };
        return { ok: true, json: async () => ({ id: "job-0123456789abcdef0123456789abcdef" }) };
      }
      if (url.startsWith("/admin/api/v1/benchmark/jobs/") && url.endsWith("/cancel")) {
        if (uiOptions.benchmarkNetworkFailure) throw new Error("network disconnected");
        if (uiOptions.benchmarkFailure) return { ok: false, status: uiOptions.benchmarkFailure, json: async () => ({}) };
        return { ok: true, json: async () => ({}) };
      }
      if (url === "/benchmark/v1/compare") {
        if (uiOptions.compareNetworkFailure) throw new Error("network disconnected");
        if (uiOptions.compareFailure) return { ok: false, status: uiOptions.compareFailure, json: async () => ({}) };
        return { ok: true, json: async () => ({
          baseline_run_id: "baseline", candidate_run_id: "candidate",
          interpretation: "descriptive only", confounders: [],
          context: { per_round_acceptance_state: "unsupported" }, workloads: [],
        }) };
      }
      if (url === "/benchmark/v1/runs/export") {
        if (uiOptions.exportFailure) return { ok: false, status: uiOptions.exportFailure };
        return { ok: true, blob: async () => ({ type: "text/csv" }) };
      }
      if (url === "/admin/auth/logout") {
        if (uiOptions.logoutNetworkFailure) throw new Error("network disconnected");
        if (uiOptions.logoutFailure) return { ok: false, status: uiOptions.logoutFailure, json: async () => ({}) };
        return { ok: true, status: 204, json: async () => ({}) };
      }
      if (url.endsWith("/catalog")) {
        if (uiOptions.catalogFailure) return { ok: false, status: 503, json: async () => ({}) };
        return { ok: true, json: async () => uiOptions.catalogFixture ?? catalogFixture };
      }
      if (url.startsWith("/benchmark/v1/runs/") && uiOptions.holdRunDetail) {
        return new Promise((resolve) => {
          hold.release = () => resolve({ ok: true, json: async () => ({
            run_id: "run-1", status: "completed",
            requested: { backend: "b", model: "m", repetitions: 1 },
            workloads: [], limitations: [],
          }) });
        });
      }
      if (url.endsWith("/runs")) {
        runsCalls += 1;
        if (uiOptions.holdRuns && runsCalls > 1) {
          return new Promise((resolve) => {
            hold.release = () => resolve({ ok: true, json: async () => ({ runs: [{ run_id: "stale", started_at: "t", backend: "b", model: "m", status: "completed" }], truncated: false }) });
          });
        }
        if (uiOptions.runsFailureAfter !== undefined && runsCalls > uiOptions.runsFailureAfter) {
          return { ok: false, status: uiOptions.runsFailure ?? 503, json: async () => ({}) };
        }
        if (uiOptions.runsFailure) return { ok: false, status: uiOptions.runsFailure, json: async () => ({}) };
        return { ok: true, json: async () => uiOptions.runsFixture ?? { runs: [], truncated: false } };
      }
      return { ok: true, json: async () => ({}) };
    },
  });
  // Patch the 12s production notice timeout down so a pending auto-clear
  // timer cannot keep the test process alive for 12s after the suite ends.
  const rawSource = readFileSync(join(__dirname, "app.js"), "utf8");
  const source = rawSource.replace(
    "let noticeTimeoutMs = 12000;",
    `let noticeTimeoutMs = ${uiOptions.noticeTimeoutMs ?? 200};`,
  );
  assert.notEqual(source, rawSource, "the harness must patch the notice timeout default");
  const ready = vm.runInContext(`(async function () {
    globalThis.api = api;
    globalThis.displayRun = displayRun;
    globalThis.displayComparison = displayComparison;
    globalThis.loadCatalog = loadCatalog;
    globalThis.runComparison = runComparison;
    globalThis.handleSessionExpiry = handleSessionExpiry;
    globalThis.getFragmentModel = () => fragmentModel;
    globalThis.buildRunPayloadForTest = (backend, model, mode) => buildRunRequestPayload(backend, model, mode);
    globalThis.setJobForTest = (id) => { currentJob = id; };
    globalThis.setComparisonForTest = (b, c) => { baseline = b; candidate = c; };
    globalThis.setPollIntervalForTest = (ms) => { pollIntervalMs = ms; };
    globalThis.setNoticeTimeoutForTest = (ms) => { noticeTimeoutMs = ms; };
    globalThis.pendingPollTimerForTest = () => timer;
    globalThis.scheduleJobPollForTest = () => scheduleJobPoll();
    ${source}
  })()`, context, { filename: join(__dirname, "app.js") });
  return { context, document, content: document.getElementById("evidence-content"), requests, ready, hold };
}

function bearerRequests(requests) {
  return requests.filter((r) => r.options.headers?.Authorization !== undefined);
}

function sessionCalls(requests) {
  return requests.filter((r) => r.url === "/admin/api/v1/session");
}

function optionValues(select) {
  return select.children.map((option) => option.value);
}

function text(node) {
  return [node.textContent, ...node.children.flatMap(text)];
}

function fillRunForm(context, overrides = {}) {
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("backend").value = overrides.backend ?? "backend-a";
  document.getElementById("model").value = overrides.model ?? "repo/model-a";
  document.getElementById("repetitions").value = "1";
  document.getElementById("max-output").value = "64";
  document.getElementById("temperature").value = "0";
  document.getElementById("top-p").value = "1";
  document.getElementById("time-budget").value = "300";
  document.getElementById("token-budget").value = "4096";
  document.getElementById("cache-state").value = "unknown";
}

async function submitRunForm(context) {
  const submit = context.document.getElementById("run-form").listeners.find((l) => l.type === "submit").fn;
  assert.ok(submit, "run-form submit handler registered");
  await submit({ preventDefault() {} });
}

test("public read-only mode lists saved summaries without a session or write controls", async () => {
  const { context, requests, ready } = createUI(true, undefined, { sessionFailure: 401 });
  await ready;
  assert.equal(requests.length, 2);
  assert.equal(requests[0].url, "/admin/api/v1/session");
  assert.equal(requests[1].url, "/benchmark/v1/runs");
  assert.equal(requests[1].options.method || "GET", "GET");
  assert.equal(requests[1].options.headers.Authorization, undefined);
  assert.equal(requests[1].options.credentials, "same-origin");
  assert.equal(context.document.getElementById("workspace").hidden, false);
  assert.equal(context.document.getElementById("workspace").classList.contains("read-only"), true);
  assert.equal(context.document.getElementById("run-panel").hidden, true);
  assert.equal(context.document.getElementById("job-panel").hidden, true);
  assert.equal(context.document.getElementById("compare").hidden, true);
  assert.equal(context.document.getElementById("read-only-note").hidden, false);
  assert.equal(context.document.getElementById("signin-panel").hidden, true);
});

test("public read-only mode never fetches the catalog", async () => {
  const { requests, ready } = createUI(true, undefined, { sessionFailure: 401 });
  await ready;
  assert.equal(requests.length, 2);
  assert.equal(requests.filter((r) => r.url.endsWith("/catalog")).length, 0);
});

test("a valid OIDC session reaches the protected UI even with the public flag enabled", async () => {
  const { context, requests, ready } = createUI(true);
  await ready;
  assert.equal(sessionCalls(requests).length, 1);
  const catalog = requests.find((r) => r.url === "/benchmark/v1/catalog");
  assert.ok(catalog, "the protected catalog read proceeds with a valid session");
  assert.equal(context.document.getElementById("workspace").hidden, false);
  assert.equal(context.document.getElementById("workspace").classList.contains("read-only"), false);
  assert.equal(context.document.getElementById("run-panel").hidden, false);
  assert.equal(context.document.getElementById("job-panel").hidden, false);
  assert.equal(context.document.getElementById("compare").hidden, false);
  assert.equal(context.document.getElementById("read-only-note").hidden, true);
  assert.equal(context.document.getElementById("signin-panel").hidden, false, "the panel stays visible with session label and sign-out");
  assert.equal(context.document.getElementById("signin-link").hidden, true);
  assert.equal(context.document.getElementById("signout-form").hidden, false);
});

test("no request ever carries a bearer token", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  fillRunForm(context);
  await submitRunForm(context);
  assert.deepEqual(bearerRequests(requests), [], "no Authorization header on any request");
  for (const request of requests) {
    assert.equal(request.options.credentials, "same-origin");
  }
});

test("anonymous visitors see the sign-in link and no protected reads", async () => {
  const { context, requests, ready } = createUI(false, undefined, { sessionFailure: 401 });
  await ready;
  assert.equal(context.document.getElementById("signin-link").hidden, false);
  assert.equal(context.document.getElementById("signout-form").hidden, true);
  assert.equal(requests.filter((r) => r.url.startsWith("/benchmark/v1/")).length, 0, "no protected read without a session");
  assert.equal(sessionCalls(requests).length, 1);
});

test("signed-in page load fetches the session once and reads through the cookie session", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  assert.equal(sessionCalls(requests).length, 1);
  assert.equal(sessionCalls(requests)[0].options.headers?.Authorization, undefined);
  const catalog = requests.find((r) => r.url === "/benchmark/v1/catalog");
  assert.ok(catalog, "catalog is read after sign-in");
  assert.equal(catalog.options.headers.Authorization, undefined);
  assert.equal(catalog.options.credentials, "same-origin");
  assert.equal(catalog.options.redirect, "error");
  assert.equal(context.document.getElementById("signin-link").hidden, true);
  assert.equal(context.document.getElementById("signout-form").hidden, false);
  assert.match(context.document.getElementById("session-label").textContent, /operator/);
});

test("view-only sessions read the catalog but cannot start jobs", async () => {
  const { context, requests, ready } = createUI(false, undefined, { session: viewerSession });
  await ready;
  assert.equal(context.document.getElementById("start").disabled, true);
  assert.equal(context.document.getElementById("operate-note").hidden, false);
  assert.match(context.document.getElementById("session-label").textContent, /view/);
  assert.equal(requests.filter((r) => r.url === "/admin/api/v1/benchmark/jobs").length, 0);
});

test("start fails closed when the admin session lacks the operate role", async () => {
  const { context, requests, ready } = createUI(false, undefined, { session: viewerSession });
  await ready;
  fillRunForm(context);
  await submitRunForm(context);
  assert.equal(requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs"), undefined, "no mutation without operate role");
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined, "no direct mutation fallback");
  assert.match(context.document.getElementById("message").textContent, /operate role/);
});

test("start fails closed when the admin session has no CSRF token", async () => {
  const { context, requests, ready } = createUI(false, undefined, {
    session: { subject: "operator", roles: ["view", "operate"], csrf_token: "" },
  });
  await ready;
  fillRunForm(context);
  await submitRunForm(context);
  assert.equal(requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs"), undefined);
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined, "no fallback");
  assert.match(context.document.getElementById("message").textContent, /no CSRF token/);
});

test("job start routes through the admin BFF with CSRF and never a bearer route", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  fillRunForm(context);
  await submitRunForm(context);
  const start = requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs");
  assert.ok(start, "start request sent to the admin BFF");
  assert.equal(start.options.method, "POST");
  assert.equal(start.options.headers.Authorization, undefined, "no bearer reaches the mutation");
  assert.equal(start.options.headers["X-Llama-Catalog-CSRF"], "csrf-token");
  assert.equal(start.options.headers["Content-Type"], "application/json");
  assert.equal(start.options.credentials, "same-origin");
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined, "no direct mutation route");
});

test("job start requires explicit consent and sends nothing without it", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  fillRunForm(context);
  context.document.getElementById("consent").checked = false;
  await submitRunForm(context);
  assert.equal(requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs"), undefined);
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined);
  assert.equal(sessionCalls(requests).length, 1, "the session is fetched only by page load, not by the refused submit");
});

test("start server failure stops with an unknown outcome and no retry", async () => {
  const { context, requests, ready } = createUI(false, undefined, { benchmarkFailure: 502 });
  await ready;
  fillRunForm(context);
  await submitRunForm(context);
  const bff = requests.filter((r) => r.url === "/admin/api/v1/benchmark/jobs");
  assert.equal(bff.length, 1, "the mutation is attempted exactly once");
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined, "no fallback after failure");
  assert.match(context.document.getElementById("message").textContent, /outcome may be unknown/);
});

test("start rejection reports a known failure without an unknown-outcome warning", async () => {
  const { context, requests, ready } = createUI(false, undefined, { benchmarkFailure: 403 });
  await ready;
  fillRunForm(context);
  await submitRunForm(context);
  assert.equal(requests.filter((r) => r.url === "/admin/api/v1/benchmark/jobs").length, 1);
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined, "no fallback after rejection");
  assert.doesNotMatch(context.document.getElementById("message").textContent, /outcome may be unknown/);
});

test("start network failure warns about uncertain outcome and never retries", async () => {
  const { context, requests, ready } = createUI(false, undefined, { benchmarkNetworkFailure: true });
  await ready;
  fillRunForm(context);
  await submitRunForm(context);
  assert.equal(requests.filter((r) => r.url === "/admin/api/v1/benchmark/jobs").length, 1);
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined);
  assert.match(context.document.getElementById("message").textContent, /outcome may be unknown/);
});

test("cancel posts the exact job ID through the BFF with CSRF and no body", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const jobId = "job-0123456789abcdef0123456789abcdef";
  context.setJobForTest(jobId);
  const cancel = context.document.getElementById("cancel").listeners.find((l) => l.type === "click").fn;
  assert.ok(cancel, "cancel handler registered");
  await cancel();
  const cancelRequest = requests.find((r) => r.url === `/admin/api/v1/benchmark/jobs/${encodeURIComponent(jobId)}/cancel`);
  assert.ok(cancelRequest, "cancel sent through the admin BFF");
  assert.equal(cancelRequest.options.method, "POST");
  assert.equal(cancelRequest.options.body, undefined, "cancel carries no body");
  assert.equal(cancelRequest.options.headers.Authorization, undefined);
  assert.equal(cancelRequest.options.headers["X-Llama-Catalog-CSRF"], "csrf-token");
  assert.equal(requests.find((r) => r.url.startsWith("/benchmark/v1/jobs/") && !r.url.endsWith("/current")), undefined, "no direct cancel");
  assert.match(context.document.getElementById("message").textContent, /Cancellation requested/);
});

test("cancel failure stops with an unknown-outcome notice and no retry", async () => {
  const { context, requests, ready } = createUI(false, undefined, { benchmarkFailure: 502 });
  await ready;
  const jobId = "job-0123456789abcdef0123456789abcdef";
  context.setJobForTest(jobId);
  const cancel = context.document.getElementById("cancel").listeners.find((l) => l.type === "click").fn;
  await cancel();
  assert.equal(requests.filter((r) => r.url === `/admin/api/v1/benchmark/jobs/${jobId}/cancel`).length, 1);
  assert.equal(requests.find((r) => r.url.startsWith("/benchmark/v1/jobs/") && !r.url.endsWith("/current")), undefined);
  assert.match(context.document.getElementById("message").textContent, /outcome may be unknown/);
});

test("comparison posts through the session route with CSRF and no bearer", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  context.setComparisonForTest("run-a", "run-b");
  await context.runComparison();
  const compare = requests.find((r) => r.url === "/benchmark/v1/compare");
  assert.ok(compare, "comparison sent through /benchmark/v1/compare");
  assert.equal(compare.options.method, "POST");
  assert.equal(compare.options.headers.Authorization, undefined, "no bearer on the comparison");
  assert.equal(compare.options.headers["X-Llama-Catalog-CSRF"], "csrf-token");
  assert.equal(compare.options.credentials, "same-origin");
  const body = JSON.parse(compare.options.body);
  assert.deepEqual(body, { baseline: "run-a", candidate: "run-b" });
});

test("comparison fails closed for sessions without the view role or CSRF token", async () => {
  const denied = createUI(false, undefined, { session: { subject: "operator", roles: ["operate"], csrf_token: "csrf-token" } });
  await denied.ready;
  denied.context.setComparisonForTest("run-a", "run-b");
  await denied.context.runComparison();
  assert.equal(denied.requests.find((r) => r.url === "/benchmark/v1/compare"), undefined);
  assert.match(denied.context.document.getElementById("message").textContent, /view role/);

  const noCsrf = createUI(false, undefined, { session: { subject: "viewer", roles: ["view"], csrf_token: "" } });
  await noCsrf.ready;
  noCsrf.context.setComparisonForTest("run-a", "run-b");
  await noCsrf.context.runComparison();
  assert.equal(noCsrf.requests.find((r) => r.url === "/benchmark/v1/compare"), undefined);
  assert.match(noCsrf.context.document.getElementById("message").textContent, /no CSRF token/);
});

test("comparison server failure is reported once without retry", async () => {
  const { context, requests, ready } = createUI(false, undefined, { compareFailure: 502 });
  await ready;
  context.setComparisonForTest("run-a", "run-b");
  await context.runComparison();
  assert.equal(requests.filter((r) => r.url === "/benchmark/v1/compare").length, 1);
  assert.match(context.document.getElementById("message").textContent, /Comparison request failed/);
});

test("an expired session on read surfaces sign-in again without retrying", async () => {
  const { context, requests, ready } = createUI(false, undefined, { runsFailure: 401 });
  await ready;
  assert.equal(requests.filter((r) => r.url === "/benchmark/v1/runs").length, 1, "the failed read is not retried");
  assert.equal(context.document.getElementById("signin-link").hidden, false);
  assert.equal(context.document.getElementById("signout-form").hidden, true);
  assert.equal(context.document.getElementById("workspace").hidden, true, "expiry hides the protected UI");
  assert.equal(context.document.getElementById("runs").children.length, 0, "expiry clears rendered run data");
  assert.match(context.document.getElementById("message").textContent, /session expired|Sign in again/);
});

test("a stale in-flight read cannot re-render protected data after expiry", async () => {
  const { context, requests, ready, hold } = createUI(false, undefined, { holdRuns: true });
  await ready;
  assert.equal(requests.filter((r) => r.url === "/benchmark/v1/runs").length, 1);
  const refresh = context.document.getElementById("refresh").listeners.find((l) => l.type === "click").fn;
  const pending = refresh();
  await Promise.resolve();
  context.handleSessionExpiry({ status: 401 });
  hold.release();
  await pending;
  assert.equal(context.document.getElementById("runs").children.length, 0, "the stale response is discarded");
  assert.equal(context.document.getElementById("signin-link").hidden, false);
  assert.equal(context.document.getElementById("workspace").hidden, true);
});

test("run detail completing after a confirmed sign-out leaves evidence cleared", async () => {
  const { context, ready, hold } = createUI(false, undefined, {
    holdRunDetail: true,
    runsFixture: { runs: [{ run_id: "run-1", started_at: "t", backend: "b", model: "m", status: "completed" }], truncated: false },
  });
  await ready;
  const row = context.document.getElementById("runs").children[0];
  const inspect = row.children[3].children[0];
  const click = inspect.listeners.find((l) => l.type === "click").fn;
  assert.ok(click, "inspect handler registered");
  click();
  assert.ok(hold.release, "the run detail fetch is in flight");
  const submit = context.document.getElementById("signout-form").listeners.find((l) => l.type === "submit").fn;
  await submit({ preventDefault() {} });
  assert.match(context.document.getElementById("message").textContent, /Signed out/);
  hold.release();
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(context.document.getElementById("evidence").hidden, true, "the stale evidence never re-opens");
  assert.equal(context.document.getElementById("evidence-content").children.length, 0, "the stale evidence stays cleared");
  assert.match(context.document.getElementById("message").textContent, /Signed out/, "no stale repaint of the message area");
});

test("a confirmed sign-out clears rendered state and restores sign-in", async () => {
  const { context, requests, ready } = createUI(false, undefined, {
    runsFixture: { runs: [{ run_id: "run-1", started_at: "t", backend: "b", model: "m", status: "completed" }], truncated: false },
  });
  await ready;
  assert.equal(context.document.getElementById("runs").children.length, 1);
  const submit = context.document.getElementById("signout-form").listeners.find((l) => l.type === "submit").fn;
  await submit({ preventDefault() {} });
  const logout = requests.find((r) => r.url === "/admin/auth/logout");
  assert.ok(logout);
  assert.equal(logout.options.method, "POST");
  assert.equal(logout.options.headers["X-Llama-Catalog-CSRF"], "csrf-token");
  assert.equal(logout.options.headers.Authorization, undefined);
  assert.equal(context.document.getElementById("runs").children.length, 0, "rendered run data is cleared");
  assert.equal(context.document.getElementById("workspace").hidden, true);
  assert.equal(context.document.getElementById("evidence").hidden, true);
  assert.equal(context.document.getElementById("signin-link").hidden, false);
  assert.equal(context.document.getElementById("signout-form").hidden, true);
  assert.match(context.document.getElementById("message").textContent, /Signed out/);
});

test("a failed sign-out reports failure without claiming signed out", async () => {
  const { context, requests, ready } = createUI(false, undefined, { logoutFailure: 500 });
  await ready;
  const submit = context.document.getElementById("signout-form").listeners.find((l) => l.type === "submit").fn;
  await submit({ preventDefault() {} });
  assert.equal(requests.filter((r) => r.url === "/admin/auth/logout").length, 1);
  assert.equal(context.document.getElementById("signout-form").hidden, false, "sign-out stays available after failure");
  assert.equal(context.document.getElementById("signin-link").hidden, true, "the session is not claimed to be gone");
  assert.doesNotMatch(context.document.getElementById("message").textContent, /Signed out\./);
  assert.match(context.document.getElementById("message").textContent, /Sign-out failed/);
});

test("a sign-out network failure reports failure without claiming signed out", async () => {
  const { context, ready } = createUI(false, undefined, { logoutNetworkFailure: true });
  await ready;
  const submit = context.document.getElementById("signout-form").listeners.find((l) => l.type === "submit").fn;
  await submit({ preventDefault() {} });
  assert.equal(context.document.getElementById("signout-form").hidden, false);
  assert.doesNotMatch(context.document.getElementById("message").textContent, /Signed out\./);
  assert.match(context.document.getElementById("message").textContent, /Sign-out failed/);
});

test("a signed-in account without the view role keeps a friendly state and can sign out", async () => {
  const { context, requests, ready } = createUI(false, undefined, {
    session: { subject: "outsider", roles: ["operate"], csrf_token: "csrf-token" },
  });
  await ready;
  assert.match(context.document.getElementById("message").textContent, /view role/);
  assert.match(context.document.getElementById("session-label").textContent, /no view role/);
  assert.equal(context.document.getElementById("signin-link").hidden, true);
  assert.equal(context.document.getElementById("signout-form").hidden, false, "sign-out is available while signed in");
  assert.equal(context.document.getElementById("workspace").hidden, true);
  const submit = context.document.getElementById("signout-form").listeners.find((l) => l.type === "submit").fn;
  await submit({ preventDefault() {} });
  assert.ok(requests.find((r) => r.url === "/admin/auth/logout"));
  assert.match(context.document.getElementById("message").textContent, /Signed out/);
  assert.equal(context.document.getElementById("signin-link").hidden, false);
});

test("benchmark fragment is retained without requests and pre-selected only after catalog discovery", async () => {
  const { context, requests, ready } = createUI(false, "#model=repo%2Fmodel-a");
  await ready;
  assert.equal(context.document.getElementById("backend").value, "backend-a");
  assert.equal(context.document.getElementById("model").value, "repo/model-a");
  assert.ok(!context.document.getElementById("consent").checked);
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined);
  assert.equal(requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs"), undefined);
  assert.match(context.document.getElementById("message").textContent, /not readiness or effective activation/);
});

test("fragment model absent from the cached catalog is explained, not silently selected", async () => {
  const { context, requests, ready } = createUI(false, "#model=missing%2Fmodel");
  await ready;
  assert.equal(context.getFragmentModel(), "");
  assert.ok(!context.document.getElementById("model").value);
  assert.match(context.document.getElementById("message").textContent, /not in the cached catalog/);
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined);
  assert.equal(requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs"), undefined);
});

test("benchmark fragment ignores unknown keys and rejects malformed or duplicate model keys", async () => {
  for (const hash of ["#backend=local", "#model=", "#model=a&model=b", "#model=%E0%A4%A", "#model=" + "x".repeat(257), ""]) {
    const { context, ready } = createUI(false, hash);
    await ready;
    assert.equal(context.getFragmentModel(), "", `expected no preselect for ${hash}`);
    assert.ok(!context.document.getElementById("model").value);
    assert.equal(context.document.getElementById("message").textContent, "");
  }
});

test("benchmark fragment accepts a plain unencoded model ID and ignores sibling keys", async () => {
  const { context, ready } = createUI(false, "#model=simple-id&other=1");
  await ready;
  assert.match(context.document.getElementById("message").textContent, /simple-id/);
});

test("sign-in populates backend and model selects from the session-gated catalog", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const catalogCalls = () => requests.filter((r) => r.url === "/benchmark/v1/catalog");
  assert.equal(catalogCalls().length, 1);
  assert.equal(catalogCalls()[0].options.headers.Authorization, undefined, "the catalog rides the cookie session, not a bearer");
  const backend = context.document.getElementById("backend");
  const model = context.document.getElementById("model");
  assert.deepEqual(optionValues(backend), ["", "backend-a", "backend-b"]);
  assert.match(context.document.getElementById("catalog-note").textContent, /Latest successful catalog fetch: 2026-12-05T00:00:00Z/);
  assert.match(context.document.getElementById("catalog-note").textContent, /Freshness is unknown for 1 backend/);
  assert.match(context.document.getElementById("catalog-note").textContent, /Discovery is not readiness/);
  backend.value = "backend-a";
  backend.listeners.find((l) => l.type === "change").fn();
  assert.deepEqual(optionValues(model), ["", "repo/model-a", "repo/model-b"]);
  assert.match(context.document.getElementById("model-count").textContent, /2 model\(s\)/);
  backend.value = "backend-b";
  backend.listeners.find((l) => l.type === "change").fn();
  assert.deepEqual(optionValues(model), ["", "other/model"]);
  assert.equal(context.document.getElementById("start").disabled, true, "start stays disabled until a model is chosen");
  model.value = "other/model";
  model.listeners.find((l) => l.type === "change").fn();
  assert.equal(context.document.getElementById("start").disabled, false);
});

test("catalog discovery failure disables the form and reports the error", async () => {
  const { context, requests, ready } = createUI(false, undefined, { catalogFailure: true });
  await ready;
  assert.equal(context.document.getElementById("backend").disabled, true);
  assert.equal(context.document.getElementById("model").disabled, true);
  assert.equal(context.document.getElementById("start").disabled, true);
  assert.match(context.document.getElementById("catalog-note").textContent, /Catalog unavailable/);
  assert.match(context.document.getElementById("message").textContent, /Catalog discovery failed/);
  context.document.getElementById("consent").checked = true;
  const submit = context.document.getElementById("run-form").listeners.find((l) => l.type === "submit").fn;
  await submit({ preventDefault() {} });
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined, "no job is sent while discovery is unavailable");
  assert.equal(requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs"), undefined);
});

test("manual refresh re-fetches the cached catalog without starting anything", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const backend = context.document.getElementById("backend");
  const model = context.document.getElementById("model");
  backend.value = "backend-a";
  backend.listeners.find((l) => l.type === "change").fn();
  model.value = "repo/model-b";
  model.listeners.find((l) => l.type === "change").fn();
  const refresh = context.document.getElementById("refresh-catalog").listeners.find((l) => l.type === "click").fn;
  await refresh();
  assert.equal(requests.filter((r) => r.url === "/benchmark/v1/catalog").length, 2);
  assert.equal(backend.value, "backend-a", "refresh preserves the selected backend when still present");
  assert.equal(model.value, "repo/model-b", "refresh preserves the selected model when still present");
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined);
  assert.equal(requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs"), undefined);
  assert.equal(sessionCalls(requests).length, 1, "refresh never re-fetches the admin session");
  assert.match(context.document.getElementById("message").textContent, /Cached catalog refreshed/);
});

test("mode selector is explicit and defaulted to standard", () => {
  const html = readFileSync(join(__dirname, "index.html"), "utf8");
  assert.match(html, /<select id="workload-mode">/);
  assert.match(html, /<option value="standard" selected>Standard<\/option>/);
  assert.match(html, /<option value="retrieval">Retrieval<\/option>/);
  assert.match(html, /<option value="generation">Generation<\/option>/);
  assert.match(html, /<option value="stress">Stress \(16 requests\)<\/option>/);
  assert.match(html, /<option value="cache-sequence">Cache sequence \(3 requests\)<\/option>/);
  assert.match(html, /id="stress-acknowledgement"/);
  assert.match(html, /<div id="retrieval-controls"[^>]*hidden/);
  assert.match(html, /id="prompt-target-tokens" type="number" min="256" max="32768"/);
  assert.match(html, /id="needle-position" type="number" min="0" max="1"/);
  assert.match(html, /id="seed" type="number" min="0" max="999999999"/);
  assert.match(html, /href="\/admin\/auth\/login\?next=benchmark"/);
  assert.doesNotMatch(html, /id="token"/);
  assert.doesNotMatch(html, /type="password"/);
});

test("retrieval controls are hidden by default and shown in retrieval mode", async () => {
  const { context, ready } = createUI();
  await ready;
  assert.equal(context.document.getElementById("retrieval-controls").hidden, true);
  const select = context.document.getElementById("workload-mode");
  select.value = "retrieval";
  const change = select.listeners.find((l) => l.type === "change")?.fn;
  assert.ok(change, "workload-mode change handler registered");
  change();
  assert.equal(context.document.getElementById("retrieval-controls").hidden, false);
});

test("standard mode is the default and is sent in the job request without retrieval fields", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("backend").value = "backend-a";
  document.getElementById("model").value = "repo/model-a";
  document.getElementById("repetitions").value = "1";
  document.getElementById("max-output").value = "64";
  document.getElementById("temperature").value = "0";
  document.getElementById("top-p").value = "1";
  document.getElementById("time-budget").value = "300";
  document.getElementById("token-budget").value = "4096";
  document.getElementById("cache-state").value = "unknown";
  const form = document.getElementById("run-form");
  const submit = form.listeners.find((l) => l.type === "submit")?.fn;
  assert.ok(submit, "run-form submit handler registered");
  await submit({ preventDefault() {} });
  const jobRequest = requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs");
  assert.ok(jobRequest, "job request sent through the admin BFF");
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined, "no direct mutation route");
  assert.equal(jobRequest.options.headers.Authorization, undefined);
  assert.equal(jobRequest.options.headers["X-Llama-Catalog-CSRF"], "csrf-token");
  assert.equal(jobRequest.options.credentials, "same-origin");
  const body = JSON.parse(jobRequest.options.body);
  assert.equal(body.workload_mode, "standard");
  assert.equal(body.prompt_target_tokens, undefined);
  assert.equal(body.needle_position, undefined);
  assert.equal(body.corpus_style, undefined);
  assert.equal(body.seed, undefined);
});

test("retrieval mode sends explicit bounded controls", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("workload-mode").value = "retrieval";
  document.getElementById("backend").value = "backend-a";
  document.getElementById("model").value = "repo/model-a";
  document.getElementById("repetitions").value = "1";
  document.getElementById("max-output").value = "64";
  document.getElementById("temperature").value = "0";
  document.getElementById("top-p").value = "1";
  document.getElementById("time-budget").value = "300";
  document.getElementById("token-budget").value = "4096";
  document.getElementById("cache-state").value = "unknown";
  document.getElementById("prompt-target-tokens").value = "8192";
  document.getElementById("needle-position").value = "0.75";
  document.getElementById("corpus-style").value = "technical";
  document.getElementById("seed").value = "42";
  const form = document.getElementById("run-form");
  const submit = form.listeners.find((l) => l.type === "submit")?.fn;
  assert.ok(submit, "run-form submit handler registered");
  await submit({ preventDefault() {} });
  const jobRequest = requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs");
  assert.ok(jobRequest, "job request sent through the admin BFF");
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined);
  assert.equal(jobRequest.options.headers.Authorization, undefined);
  assert.equal(jobRequest.options.headers["X-Llama-Catalog-CSRF"], "csrf-token");
  const body = JSON.parse(jobRequest.options.body);
  assert.equal(body.workload_mode, "retrieval");
  assert.equal(body.prompt_target_tokens, 8192);
  assert.equal(body.needle_position, 0.75);
  assert.equal(body.corpus_style, "technical");
  assert.equal(body.seed, 42);
});

test("tool choice is included only for standard mode when explicitly selected", () => {
  const { context, document } = createUI();
  document.getElementById("tool-choice").value = "required";
  const standard = context.buildRunPayloadForTest("backend-a", "repo/model-a", "standard");
  const generation = context.buildRunPayloadForTest("backend-a", "repo/model-a", "generation");
  assert.equal(standard.tool_choice, "required");
  assert.equal(generation.tool_choice, undefined);
});

test("saved run labels tool_choice as request intent", () => {
  const { context, content } = createUI();
  context.record = {
    run_id: "tool-choice", status: "completed",
    requested: { backend: "local", model: "fake", repetitions: 1, tool_choice: "required" },
    workloads: [], limitations: [],
  };
  vm.runInContext("displayRun(record)", context);
  assert.ok(text(content).some((value) => value.includes("request intent")));
});

test("retrieval mode rejects out-of-bounds controls without sending a job", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("workload-mode").value = "retrieval";
  document.getElementById("backend").value = "backend-a";
  document.getElementById("model").value = "repo/model-a";
  document.getElementById("repetitions").value = "1";
  document.getElementById("max-output").value = "64";
  document.getElementById("temperature").value = "0";
  document.getElementById("top-p").value = "1";
  document.getElementById("time-budget").value = "300";
  document.getElementById("token-budget").value = "4096";
  document.getElementById("cache-state").value = "unknown";
  document.getElementById("prompt-target-tokens").value = "128";
  document.getElementById("needle-position").value = "0.5";
  document.getElementById("corpus-style").value = "repetitive";
  document.getElementById("seed").value = "1";
  const form = document.getElementById("run-form");
  const submit = form.listeners.find((l) => l.type === "submit")?.fn;
  assert.ok(submit, "run-form submit handler registered");
  await submit({ preventDefault() {} });
  assert.equal(requests.find((r) => r.url === "/benchmark/v1/jobs"), undefined);
  assert.equal(requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs"), undefined);
  assert.match(document.getElementById("message").textContent, /256 and 32768/);
});

test("generation mode submits without retrieval settings or stress acknowledgement", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("workload-mode").value = "generation";
  document.getElementById("backend").value = "backend-a";
  document.getElementById("model").value = "repo/model-a";
  document.getElementById("repetitions").value = "1";
  document.getElementById("max-output").value = "64";
  document.getElementById("temperature").value = "0";
  document.getElementById("top-p").value = "1";
  document.getElementById("time-budget").value = "300";
  document.getElementById("token-budget").value = "4096";
  document.getElementById("cache-state").value = "unknown";
  const select = document.getElementById("workload-mode");
  select.listeners.find((l) => l.type === "change").fn();
  await document.getElementById("run-form").listeners.find((l) => l.type === "submit").fn({ preventDefault() {} });
  const jobRequest = requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs");
  assert.ok(jobRequest);
  const body = JSON.parse(jobRequest.options.body);
  assert.equal(body.workload_mode, "generation");
  assert.equal(body.repetitions, 1);
  assert.equal(body.allow_stress_workload, false);
  assert.equal(body.prompt_target_tokens, undefined);
});

test("streaming is an explicit opt-in in the UI request", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("backend").value = "backend-a";
  document.getElementById("model").value = "repo/model-a";
  document.getElementById("streaming").checked = true;
  const submit = document.getElementById("run-form").listeners.find((l) => l.type === "submit").fn;
  await submit({ preventDefault() {} });
  const request = requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs");
  assert.ok(request);
  assert.equal(JSON.parse(request.options.body).streaming, true);
});

test("stress mode pins 16 repetitions and requires a separate acknowledgement", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("workload-mode").value = "stress";
  document.getElementById("backend").value = "backend-a";
  document.getElementById("model").value = "repo/model-a";
  document.getElementById("workload-mode").listeners.find((l) => l.type === "change").fn();
  assert.equal(document.getElementById("stress-controls").hidden, false);
  assert.equal(document.getElementById("repetitions").value, "16");
  assert.equal(document.getElementById("repetitions").disabled, true);
  const submit = document.getElementById("run-form").listeners.find((l) => l.type === "submit").fn;
  await submit({ preventDefault() {} });
  assert.equal(requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs"), undefined);
  assert.match(document.getElementById("message").textContent, /separate 16-request acknowledgement/);
  document.getElementById("stress-acknowledgement").checked = true;
  await submit({ preventDefault() {} });
  const jobRequest = requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs");
  assert.ok(jobRequest);
  const body = JSON.parse(jobRequest.options.body);
  assert.equal(body.workload_mode, "stress");
  assert.equal(body.repetitions, 16);
  assert.equal(body.allow_stress_workload, true);
});

test("cache-sequence mode pins three serial requests", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("workload-mode").value = "cache-sequence";
  document.getElementById("backend").value = "backend-a";
  document.getElementById("model").value = "repo/model-a";
  document.getElementById("workload-mode").listeners.find((l) => l.type === "change").fn();
  assert.equal(document.getElementById("repetitions").value, "3");
  assert.equal(document.getElementById("repetitions").disabled, true);
  await document.getElementById("run-form").listeners.find((l) => l.type === "submit").fn({ preventDefault() {} });
  const jobRequest = requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs");
  assert.ok(jobRequest);
  const body = JSON.parse(jobRequest.options.body);
  assert.equal(body.workload_mode, "cache-sequence");
  assert.equal(body.repetitions, 3);
  assert.equal(body.allow_stress_workload, false);
  assert.equal(body.prompt_target_tokens, undefined);
});

test("vision mode pins one request and a 32-token output limit", async () => {
  const { context, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("workload-mode").value = "vision";
  document.getElementById("workload-mode").listeners.find((l) => l.type === "change").fn();
  assert.equal(document.getElementById("vision-controls").hidden, false);
  assert.equal(document.getElementById("retrieval-controls").hidden, true);
  assert.equal(document.getElementById("stress-controls").hidden, true);
  assert.equal(document.getElementById("repetitions").value, "1");
  assert.equal(document.getElementById("repetitions").disabled, true);
  assert.equal(document.getElementById("max-output").value, "32");
  assert.equal(document.getElementById("max-output").disabled, true);
  assert.equal(document.getElementById("streaming").disabled, true);
  assert.equal(document.getElementById("streaming").checked, false, "vision mode pins streaming off");
});

test("vision mode requires an explicit acknowledgement that capability is unknown", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("workload-mode").value = "vision";
  document.getElementById("backend").value = "backend-a";
  document.getElementById("model").value = "repo/model-a";
  document.getElementById("workload-mode").listeners.find((l) => l.type === "change").fn();
  const submit = document.getElementById("run-form").listeners.find((l) => l.type === "submit").fn;
  await submit({ preventDefault() {} });
  assert.equal(requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs"), undefined);
  assert.match(document.getElementById("message").textContent, /vision capability is unknown/);
  document.getElementById("vision-acknowledgement").checked = true;
  await submit({ preventDefault() {} });
  const jobRequest = requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs");
  assert.ok(jobRequest);
  const body = JSON.parse(jobRequest.options.body);
  assert.equal(body.workload_mode, "vision");
  assert.equal(body.repetitions, 1, "vision mode submits exactly one request");
  assert.equal(body.max_output_tokens, 32, "vision mode caps output tokens");
  assert.equal(body.streaming, false, "vision mode never streams");
  assert.equal(body.allow_stress_workload, false);
  assert.equal(body.prompt_target_tokens, undefined, "vision mode carries no retrieval settings");
  assert.equal(body.allow_unknown_vision_capability, true);
});

test("vision capability acknowledgement is inert outside vision mode", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("max-output").value = "90";
  document.getElementById("workload-mode").value = "vision";
  document.getElementById("workload-mode").listeners.find((l) => l.type === "change").fn();
  document.getElementById("vision-acknowledgement").checked = true;
  document.getElementById("workload-mode").value = "standard";
  document.getElementById("backend").value = "backend-a";
  document.getElementById("model").value = "repo/model-a";
  document.getElementById("workload-mode").listeners.find((l) => l.type === "change").fn();
  assert.equal(document.getElementById("max-output").value, "90", "the operator's pre-vision setting is restored");
  assert.equal(document.getElementById("max-output").disabled, false);
  assert.equal(document.getElementById("streaming").disabled, false);
  await document.getElementById("run-form").listeners.find((l) => l.type === "submit").fn({ preventDefault() {} });
  const jobRequest = requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs");
  assert.ok(jobRequest);
  const body = JSON.parse(jobRequest.options.body);
  assert.equal(body.workload_mode, "standard");
  assert.equal(body.allow_unknown_vision_capability, false, "the acknowledgement is not carried outside vision mode");
});

test("leaving vision mode restores the operator's pre-vision output cap and streaming opt-in", async () => {
  const { context, requests, ready } = createUI();
  await ready;
  const document = context.document;
  document.getElementById("consent").checked = true;
  document.getElementById("max-output").value = "90";
  document.getElementById("streaming").checked = true;
  const changeMode = document.getElementById("workload-mode").listeners.find((l) => l.type === "change").fn;
  const setMode = (mode) => {
    document.getElementById("workload-mode").value = mode;
    changeMode();
  };
  setMode("vision");
  assert.equal(document.getElementById("max-output").value, "32");
  assert.equal(document.getElementById("streaming").checked, false);
  document.getElementById("backend").value = "backend-a";
  document.getElementById("model").value = "repo/model-a";
  setMode("standard");
  assert.equal(document.getElementById("max-output").value, "90", "the operator's pre-vision output cap is restored");
  assert.equal(document.getElementById("max-output").disabled, false);
  assert.equal(document.getElementById("streaming").checked, true, "the pre-vision streaming opt-in is restored");
  assert.equal(document.getElementById("streaming").disabled, false);
  await document.getElementById("run-form").listeners.find((l) => l.type === "submit").fn({ preventDefault() {} });
  const jobRequest = requests.find((r) => r.url === "/admin/api/v1/benchmark/jobs");
  assert.ok(jobRequest);
  const body = JSON.parse(jobRequest.options.body);
  assert.equal(body.workload_mode, "standard");
  assert.equal(body.max_output_tokens, 90, "the restored custom cap reaches the job request");
  assert.equal(body.streaming, true, "the restored streaming opt-in reaches the job request");
});

test("saved run displays measured and unknown sample evidence distinctly", () => {
  const { context, content } = createUI();
  context.record = {
    run_id: "fixture", status: "partial",
    requested: { backend: "local", model: "fake", repetitions: 2 },
    workloads: [{ name: "workload", samples: [
      { iteration: 1, status: "completed", correctness: "passed", duration_ms: 0,
        requests: [{ diagnostic_state: "request_id_unavailable" }] },
      { iteration: 2, status: "canceled", correctness: "not_evaluated", requests: [] },
    ] }],
    limitations: [],
  };
  vm.runInContext("displayRun(record)", context);
  const output = text(content);
  assert.ok(output.includes("0.00"));
  assert.ok(output.includes("request_id_unavailable"));
  assert.ok(output.filter((value) => value === "unknown").length >= 3);
  assert.ok(output.includes("not recorded"));
});

test("saved run displays requested/effective selections and skip reason", () => {
  const { context, content } = createUI();
  context.record = {
    run_id: "fixture", status: "completed",
    requested: { backend: "local", model: "fake", repetitions: 1, workload_mode: "standard" },
    requested_workloads: [
      { name: "reasoning_control_low" },
      { name: "reasoning_control_high" },
    ],
    effective_workloads: [{ name: "reasoning_control_high" }],
    workloads: [
      { name: "reasoning_control_low", samples: [], skipped: { reason: "operator_excluded" } },
      { name: "reasoning_control_high", samples: [{ iteration: 1, status: "completed", correctness: "passed", requests: [] }] },
    ],
    limitations: [],
  };
  vm.runInContext("displayRun(record)", context);
  const output = text(content);
  assert.ok(output.includes("Requested workloads: reasoning_control_low, reasoning_control_high"));
  assert.ok(output.includes("Effective workloads: reasoning_control_high"));
  assert.ok(output.includes("skipped: operator_excluded"));
});

test("saved run renders bounded vision media metrics with unreported capability markers", () => {
  const { context, content } = createUI();
  context.record = {
    run_id: "fixture", status: "completed",
    requested: { backend: "local", model: "fake", repetitions: 1, workload_mode: "vision" },
    workloads: [{
      name: "vision_probe",
      samples: [{ iteration: 1, status: "completed", correctness: "passed", requests: [] }],
       input_media: { encoding: "png", width: 64, height: 64, encoded_bytes: 1024 },
    }],
    limitations: [],
  };
  vm.runInContext("displayRun(record)", context);
  const output = text(content);
  assert.ok(output.includes("Input media evidence"));
  const header = output.indexOf("Image tokens");
  assert.ok(header >= 0, "the media table declares the unreported capability columns");
  // The fixture row follows the table headers in fixed column order.
  const row = output.indexOf("vision_probe", header);
  assert.ok(row >= 0);
  assert.equal(output[row + 1], "png");
  assert.equal(output[row + 2], "64");
  assert.equal(output[row + 3], "64");
  assert.equal(output[row + 4], "1024");
  assert.equal(output[row + 5], "not reported");
  assert.equal(output[row + 6], "not reported");
  assert.ok(output.some((value) => value.includes("not reported by the benchmark client")));
});

test("saved run falls back to unknown for a missing media field instead of zero", () => {
  const { context, content } = createUI();
  context.record = {
    run_id: "fixture", status: "completed",
    requested: { backend: "local", model: "fake", repetitions: 1, workload_mode: "vision" },
    workloads: [{
      name: "vision_probe",
      samples: [{ iteration: 1, status: "completed", correctness: "passed", requests: [] }],
       input_media: { encoding: "", width: 64, height: 64, encoded_bytes: 1024 },
    }],
    limitations: [],
  };
  vm.runInContext("displayRun(record)", context);
  const output = text(content);
  const row = output.indexOf("vision_probe", output.indexOf("Image tokens"));
  assert.ok(row >= 0);
  assert.equal(output[row], "vision_probe");
  assert.equal(output[row + 1], "unknown", "an empty encoding renders unknown, not a blank or zero");
  assert.equal(output[row + 5], "not reported");
  assert.equal(output[row + 6], "not reported");
});

test("saved run without vision media evidence omits the media section", () => {
  const { context, content } = createUI();
  context.record = {
    run_id: "fixture", status: "completed",
    requested: { backend: "local", model: "fake", repetitions: 1, workload_mode: "standard" },
    workloads: [{ name: "reasoning_control_high", samples: [{ iteration: 1, status: "completed", correctness: "passed", requests: [] }] }],
    limitations: [],
  };
  vm.runInContext("displayRun(record)", context);
  const output = text(content);
  assert.ok(!output.includes("Input media evidence"));
  assert.ok(!output.includes("Image tokens"));
  assert.ok(!output.includes("not reported"));
});

test("CSV export posts explicitly selected run IDs with view-session CSRF", async () => {
  const run = { run_id: "bench-0123456789abcdef0123456789abcdef", started_at: "t", backend: "b", model: "m", status: "completed" };
  const { context, requests, ready } = createUI(false, undefined, { runsFixture: { runs: [run], truncated: false } });
  await ready;
  const exportRow = context.document.getElementById("runs").children[0];
  const checkbox = exportRow.children[4].children[0];
  checkbox.checked = true;
  checkbox.listeners.find((listener) => listener.type === "change").fn();
  const button = context.document.getElementById("export-selected");
  assert.equal(button.disabled, false);
  await button.listeners.find((listener) => listener.type === "click").fn();
  const request = requests.find((entry) => entry.url === "/benchmark/v1/runs/export");
  assert.ok(request);
  assert.equal(request.options.method, "POST");
  assert.equal(request.options.headers["X-Llama-Catalog-CSRF"], "csrf-token");
  assert.deepEqual(JSON.parse(request.options.body), { run_ids: [run.run_id] });
  assert.equal(context.document.body.children.at(-1).download, "benchmark-runs-v1.csv");
});

test("saved canceled run can omit workload evidence", () => {
  const { context, content } = createUI();
  context.record = {
    run_id: "fixture", status: "canceled",
    requested: { backend: "local", model: "fake", repetitions: 1 },
    workloads: null, limitations: [],
  };
  vm.runInContext("displayRun(record)", context);
  assert.ok(text(content).includes("No workload evidence was recorded."));
});

test("comparison distinguishes missing measurements and confounders", () => {
  const { context, content } = createUI();
  const coverage = { recorded: false, samples_recorded: 0, samples_expected: 1 };
  const correctness = { passed: 0, failed: 0, not_evaluated: 0 };
  const failures = {
    failed_samples: 0, canceled_samples: 0, incomplete_transport: 0, unknown_transport: 0,
    incomplete_generation: 0, unknown_generation: 0, truncated_generation: 0,
  };
  context.report = {
    baseline_run_id: "baseline", candidate_run_id: "candidate",
    interpretation: "descriptive only", confounders: ["cache state unverified"],
    context: { per_round_acceptance_state: "unsupported" },
    workloads: [{
      name: "workload",
      coverage: { baseline: coverage, candidate: coverage },
      correctness: { baseline: correctness, candidate: correctness },
      failures: { baseline: failures, candidate: failures },
      metrics: [{
        name: "end_to_end_ms", baseline: { mean: 0, sample_count: 1 },
        candidate: { sample_count: 0 }, attribution: "benchmark client",
      }],
    }],
  };
  vm.runInContext("displayComparison(report)", context);
  const output = text(content);
  assert.ok(output.some((value) => value.includes("workload missing")));
  assert.ok(output.includes("0.00 (1)"));
  assert.ok(output.includes("unknown (0)"));
  assert.ok(output.includes("cache state unverified"));
  assert.ok(output.includes("unsupported"));
});

test("run detail renders cached tokens and prefill/decode evidence with unknowns", async () => {
  const { context, content, ready } = createUI();
  await ready;
  context.record = {
    run_id: "fixture", status: "completed",
    requested: { backend: "local", model: "fake", repetitions: 1, workload_mode: "retrieval" },
    workloads: [{
      name: "retrieval",
      samples: [
        { iteration: 1, status: "completed", correctness: "passed", duration_ms: 12.5,
          requests: [{ proxy_observation: { cached_tokens: 512, prompt_n: 4000, predicted_n: 32, prompt_ms: 250, predicted_ms: 400 } }] },
        { iteration: 2, status: "completed", correctness: "passed", duration_ms: 12.5,
          requests: [{ proxy_observation: { cached_tokens: 0 } }] },
        { iteration: 3, status: "canceled", correctness: "not_evaluated", duration_ms: 12.5, requests: [] },
      ],
    }],
    limitations: [],
  };
  vm.runInContext("displayRun(record)", context);
  const output = text(content);
  assert.ok(output.includes("Requested mode: retrieval"));
  assert.ok(output.includes("512"));
  assert.ok(output.includes("16000.00"));
  assert.ok(output.includes("80.00"));
  assert.ok(output.filter((value) => value === "unknown").length >= 6);
});

test("run detail labels absent proxy observation evidence as unknown", async () => {
  const { context, content, ready } = createUI();
  await ready;
  context.record = {
    run_id: "fixture", status: "partial",
    requested: { backend: "local", model: "fake", repetitions: 1 },
    workloads: [{
      name: "workload",
      samples: [{ iteration: 1, status: "completed", correctness: "passed", duration_ms: 5, requests: [{ diagnostic_state: "request_id_unavailable" }] }],
    }],
    limitations: [],
  };
  vm.runInContext("displayRun(record)", context);
  const output = text(content);
  assert.ok(output.includes("Requested mode: unknown"));
  assert.ok(output.includes("unknown"));
});

const wait = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const runningJob = { id: "job-0123456789abcdef0123456789abcdef", state: "running" };
const completedJob = { id: "job-0123456789abcdef0123456789abcdef", state: "completed", run_id: "run-9" };
const jobsCurrent = (requests) => requests.filter((r) => r.url.endsWith("/jobs/current"));

test("notices auto-clear after the transient timeout", async () => {
  const { context, ready } = createUI();
  await ready;
  context.setNoticeTimeoutForTest(20);
  const refresh = context.document.getElementById("refresh-catalog").listeners.find((l) => l.type === "click").fn;
  await refresh();
  const bar = context.document.getElementById("message-bar");
  assert.equal(bar.hidden, false, "the notice bar is visible while a notice is shown");
  assert.match(context.document.getElementById("message").textContent, /Cached catalog refreshed/);
  await wait(60);
  assert.equal(context.document.getElementById("message").textContent, "", "the notice auto-clears");
  assert.equal(bar.hidden, true, "the notice bar hides after auto-clear");
});

test("a notice can be dismissed explicitly before it times out", async () => {
  const { context, ready } = createUI();
  await ready;
  const refresh = context.document.getElementById("refresh-catalog").listeners.find((l) => l.type === "click").fn;
  await refresh();
  const bar = context.document.getElementById("message-bar");
  const dismiss = context.document.getElementById("message-dismiss").listeners.find((l) => l.type === "click").fn;
  assert.ok(dismiss, "the dismiss control has a click handler");
  dismiss();
  assert.equal(context.document.getElementById("message").textContent, "");
  assert.equal(bar.hidden, true);
  await wait(40);
  assert.equal(bar.hidden, true, "dismissing cancels the pending auto-clear timer");
});

test("an active job refreshes persisted reports automatically at a terminal state", async () => {
  const { context, requests, ready } = createUI(false, undefined, {
    jobScript: ["none", runningJob, completedJob],
    runsFixture: { runs: [{ run_id: "run-9", started_at: "t", backend: "b", model: "m", status: "completed" }], truncated: false },
  });
  await ready;
  context.setPollIntervalForTest(10);
  fillRunForm(context);
  await submitRunForm(context);
  assert.equal(context.document.getElementById("job-state").textContent, "RUNNING");
  await wait(80);
  assert.equal(context.document.getElementById("job-state").textContent, "COMPLETED", "polling observes the terminal state");
  const runs = context.document.getElementById("runs");
  assert.equal(runs.children.length, 1, "the persisted report list refreshed without a manual click");
  assert.equal(runs.children[0].children[1].textContent, "b / m");
  assert.ok(jobsCurrent(requests).length >= 2);
  assert.equal(requests.filter((r) => r.url === "/benchmark/v1/runs").length >= 2, true, "the run history was re-read");
});

test("a transient read failure while active retries at the poll cadence and recovers", async () => {
  const { context, requests, ready } = createUI(false, undefined, {
    jobScript: ["none", runningJob, "network", 503, completedJob],
    runsFixture: { runs: [{ run_id: "run-9", started_at: "t", backend: "b", model: "m", status: "completed" }], truncated: false },
  });
  await ready;
  context.setPollIntervalForTest(10);
  fillRunForm(context);
  await submitRunForm(context);
  await wait(150);
  assert.equal(context.document.getElementById("job-state").textContent, "COMPLETED", "transient failures do not end polling");
  assert.doesNotMatch(context.document.getElementById("message").textContent, /polling stopped/);
  const current = context.document.getElementById("runs");
  assert.equal(current.children.length, 1, "the terminal refresh still happens after transient failures");
  assert.equal(requests.filter((r) => r.url.startsWith("/admin/api/v1/benchmark")).length, 1, "no write is retried on the read path");
});

test("persistent transient failures stop polling with a bounded-retry notice", async () => {
  const { context, requests, ready } = createUI(false, undefined, {
    jobScript: ["none", runningJob, 503, 503, 503, 503, 503, 503],
  });
  await ready;
  context.setPollIntervalForTest(10);
  fillRunForm(context);
  await submitRunForm(context);
  await wait(150);
  assert.match(context.document.getElementById("message").textContent, /polling stopped/);
  // 1 page-load read + 1 submit read + 6 poll reads, then the budget is exhausted.
  assert.equal(jobsCurrent(requests).length, 8, "polling stops after MAX_TRANSIENT_FAILURES consecutive failures");
  await wait(50);
  assert.equal(jobsCurrent(requests).length, 8, "no further reads after the budget is exhausted");
});

test("an accepted start whose first status read fails keeps polling without retrying the write", async () => {
  const { context, requests, ready } = createUI(false, undefined, {
    jobScript: ["none", "network", runningJob, completedJob],
    runsFixture: { runs: [{ run_id: "run-9", started_at: "t", backend: "b", model: "m", status: "completed" }], truncated: false },
  });
  await ready;
  context.setPollIntervalForTest(10);
  fillRunForm(context);
  await submitRunForm(context);
  // The post-start read failed transiently; the bounded policy must re-enter
  // polling instead of surfacing a hard error or re-posting the start.
  await wait(120);
  assert.equal(context.document.getElementById("job-state").textContent, "COMPLETED", "polling resumed and observed the terminal state");
  assert.doesNotMatch(context.document.getElementById("message").textContent, /polling stopped/);
  assert.equal(requests.filter((r) => r.url === "/admin/api/v1/benchmark/jobs").length, 1, "the accepted start is never re-posted");
  const runs = context.document.getElementById("runs");
  assert.equal(runs.children.length, 1, "the terminal history refresh still happens after the failed first read");
});

test("persistent terminal-history failures stop after the bounded retry budget", async () => {
  const { context, requests, ready } = createUI(false, undefined, {
    // The page-load history read succeeds; every later history read fails 503.
    // The job stays terminal so each poll iteration re-reads history.
    jobScript: ["none", runningJob, completedJob, completedJob, completedJob, completedJob, completedJob, completedJob],
    runsFailureAfter: 1,
  });
  await ready;
  context.setPollIntervalForTest(10);
  fillRunForm(context);
  await submitRunForm(context);
  await wait(150);
  assert.match(context.document.getElementById("message").textContent, /polling stopped/, "persistent history failures surface the bounded-retry notice");
  const historyReads = requests.filter((r) => r.url === "/benchmark/v1/runs").length;
  // 1 page-load read + 6 failed terminal reads (budget of 5, stop on the 6th).
  assert.equal(historyReads, 7, "the history read is bounded, not retried forever");
  assert.equal(requests.filter((r) => r.url === "/admin/api/v1/benchmark/jobs").length, 1, "no write is retried on the history path");
  await wait(60);
  assert.equal(requests.filter((r) => r.url === "/benchmark/v1/runs").length, 7, "no history read after the budget is exhausted");
});

test("overlapping poll schedules keep a single pending timer", async () => {
  const { context, ready } = createUI(false, undefined, { jobScript: ["none", runningJob] });
  await ready;
  context.setPollIntervalForTest(50);
  fillRunForm(context);
  await submitRunForm(context);
  const pending = context.pendingPollTimerForTest();
  assert.ok(pending, "a poll timer is pending after the active read");
  // Manual and automatic reads can overlap; duplicate schedules for the same
  // generation must be dropped rather than stacked.
  context.scheduleJobPollForTest();
  context.scheduleJobPollForTest();
  assert.equal(context.pendingPollTimerForTest(), pending, "duplicate schedules do not replace or stack timers");
});

test("a confirmed sign-out stops background job polling", async () => {
  const { context, requests, ready } = createUI(false, undefined, {
    jobScript: ["none", runningJob, runningJob, runningJob, runningJob, runningJob],
  });
  await ready;
  context.setPollIntervalForTest(10);
  fillRunForm(context);
  await submitRunForm(context);
  await wait(60);
  const beforeSignOut = jobsCurrent(requests).length;
  assert.ok(beforeSignOut >= 2, "polling is active before sign-out");
  const submit = context.document.getElementById("signout-form").listeners.find((l) => l.type === "submit").fn;
  await submit({ preventDefault() {} });
  await wait(80);
  assert.equal(jobsCurrent(requests).length, beforeSignOut, "no poll read fires after sign-out");
  assert.equal(context.document.getElementById("job-state").textContent, "No active job");
});

test("anonymous state performs no background job polling reads", async () => {
  const { context, requests, ready } = createUI(true, undefined, { sessionFailure: 401 });
  await ready;
  await wait(50);
  assert.equal(jobsCurrent(requests).length, 0, "no job status read happens while signed out");
  assert.equal(requests.filter((r) => r.url === "/benchmark/v1/runs").length, 1, "only the single public summary read happens");
});
